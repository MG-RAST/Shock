package integration_test

import (
	"archive/zip"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Node archives ([Cache] auto_upload_node_dir). The server under test has no
// auto_upload (no reachable S3): its saves mark nothing and it uploads
// nothing, but it answers the admin call PUT /node?archive_all and removes a
// node's record when the node is deleted. The marking on save, the upload
// pass and the delete queueing run in this process against the MongoDB of
// the integration setup, with stand-in boto3 scripts on PATH.

// naRecord is a record of NodeArchives as stored.
type naRecord struct {
	Id         string     `bson:"id"`
	Location   string     `bson:"location"`
	Sha256     string     `bson:"sha256"`
	Size       int64      `bson:"size"`
	ETag       string     `bson:"etag"`
	UploadedAt *time.Time `bson:"uploaded_at"`
	DirtySince *time.Time `bson:"dirty_since"`
	Saves      int64      `bson:"saves"`
	Tries      int        `bson:"tries"`
	LastError  string     `bson:"last_error"`
	NextTry    *time.Time `bson:"next_try"`
}

// naGet returns the record of id, nil if there is none.
func naGet(t *testing.T, id string) *naRecord {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	var recs []naRecord
	cur, err := db.Collection("NodeArchives").Find(ctx, bson.M{"id": id})
	csnNoError(t, err)
	csnNoError(t, cur.All(ctx, &recs))
	if len(recs) == 0 {
		return nil
	}
	assert.Len(t, recs, 1, "one record per node")
	return &recs[0]
}

// naKeepCollection drops NodeArchives when the test ends if it did not exist
// before; otherwise it removes the records of ids.
func naKeepCollection(t *testing.T, ids *[]string) {
	t.Helper()
	ctx, cancel := db.Ctx()
	names, err := db.Database().ListCollectionNames(ctx, bson.M{"name": "NodeArchives"})
	cancel()
	csnNoError(t, err)
	existed := len(names) > 0
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		if !existed {
			db.Collection("NodeArchives").Drop(ctx)
			return
		}
		db.Collection("NodeArchives").DeleteMany(ctx, bson.M{"id": bson.M{"$in": *ids}})
	})
}

// PUT /node?archive_all is for admins only (401 without auth and for other
// users), marks every node (the response counts them) without changing an
// existing mark's time, and is the only PUT /node (501 otherwise). The
// server's own saves mark nothing (auto_upload off); deleting a node removes
// its record.
func TestNaArchiveAllAdminCall(t *testing.T) {
	ids := []string{}
	naKeepCollection(t, &ids)
	id := createNodeWithFile(t, user1Auth, "na.txt", []byte("node archive test\n"))
	cleanupNode(t, user1Auth, id)
	ids = append(ids, id)
	assert.Nil(t, naGet(t, id), "auto_upload off: the save marked nothing")

	for name, auth := range map[string]string{"anonymous": "", "user": user1Auth} {
		resp := doRequest(t, "PUT", "/node?archive_all", auth, nil, "")
		sr := parseStandardResponse(t, resp)
		assert.Equal(t, http.StatusUnauthorized, sr.Status, name)
	}
	assert.Nil(t, naGet(t, id), "refused calls mark nothing")

	resp := doRequest(t, "PUT", "/node", adminAuth, nil, "")
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
	resp.Body.Close()

	ctx, cancel := db.Ctx()
	count, err := db.Collection("Nodes").CountDocuments(ctx, bson.M{})
	cancel()
	csnNoError(t, err)
	before := time.Now().Add(-time.Second)
	resp = doRequest(t, "PUT", "/node?archive_all", adminAuth, nil, "")
	sr := parseStandardResponse(t, resp)
	if !assert.Equal(t, http.StatusOK, sr.Status, "%v", sr.Error) {
		return
	}
	var data struct {
		Marked int `json:"marked"`
	}
	csnNoError(t, json.Unmarshal(sr.Data, &data))
	assert.Equal(t, int(count), data.Marked, "every node marked")
	r := naGet(t, id)
	if assert.NotNil(t, r, "marked") && assert.NotNil(t, r.DirtySince) {
		assert.False(t, r.DirtySince.Before(before))
		assert.Equal(t, int64(1), r.Saves)
	}
	first := *r.DirtySince

	resp = doRequest(t, "PUT", "/node?archive_all", adminAuth, nil, "")
	sr = parseStandardResponse(t, resp)
	assert.Equal(t, http.StatusOK, sr.Status)
	r = naGet(t, id)
	assert.True(t, r.DirtySince.Equal(first), "mark keeps its time")
	assert.Equal(t, int64(2), r.Saves)

	deleteNode(t, user1Auth, id)
	assert.Nil(t, naGet(t, id), "record removed with the node")
}

// naUploadScript puts a stand-in boto-s3-upload.py on PATH: it appends its
// arguments to the returned runs file, copies the file to upload into dir
// under its object name, and prints "<size> <md5>" (exit status in the file
// dir/exit, 0 at first).
func naUploadScript(t *testing.T) (dir string, runs func() []string) {
	t.Helper()
	dir = t.TempDir()
	runsFile, exit := filepath.Join(dir, "runs"), filepath.Join(dir, "exit")
	csnNoError(t, os.WriteFile(exit, []byte("0"), 0600))
	script := `#!/bin/sh
echo "$@" >> ` + runsFile + `
for a in "$@"; do
  case "$a" in
    --filepath=*) f="${a#--filepath=}" ;;
    --objectname=*) o="${a#--objectname=}" ;;
  esac
done
s=$(cat ` + exit + `)
[ "$s" = 0 ] || { echo "Could not connect" >&2; exit "$s"; }
# with dir/hold present, wait until it is removed
while [ -f ` + dir + `/hold ]; do sleep 0.05; done
cp "$f" ` + dir + `/"$o"
echo "$(wc -c < "$f" | tr -d ' ') $(md5sum "$f" | cut -d' ' -f1)"
`
	bin := t.TempDir()
	csnNoError(t, os.WriteFile(filepath.Join(bin, "boto-s3-upload.py"), []byte(script), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir, func() []string {
		b, err := os.ReadFile(runsFile)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

// naSetDirty sets the mark of id to at.
func naSetDirty(t *testing.T, id string, at time.Time) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("NodeArchives").UpdateOne(ctx, bson.M{"id": id}, bson.M{"$set": bson.M{"dirty_since": at}})
	csnNoError(t, err)
}

// Against MongoDB, with archives on in this process: a save marks the node
// (dirty_since kept by a second save, saves counted); the indexes are id_1
// (unique) and dirty_since_1 (sparse); a pass uploads <id>.node.zip through
// the script (size and ETag confirmed) and records it, clearing the mark; an
// unchanged archive is not uploaded again; a failed upload keeps the mark
// and counts the try. Deleting the node with delete_remote queues the
// archive object, which the remote delete worker deletes through the script,
// and removes the record. The nodes here are marked in 2001 and the passes
// run with a cutoff in 2001, so no other node is taken.
func TestNaArchivePassAgainstMongo(t *testing.T) {
	e, deletes, _ := rdelSetup(t)
	ids := []string{}
	naKeepCollection(t, &ids)
	prevUp, prevDir, prevLoc, prevRel := conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION, conf.AUTO_UPLOAD_RELEASE
	t.Cleanup(func() {
		conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION, conf.AUTO_UPLOAD_RELEASE = prevUp, prevDir, prevLoc, prevRel
	})
	conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION, conf.AUTO_UPLOAD_RELEASE = true, true, "csn-s3", true
	csnNoError(t, node.EnsureNodeArchiveIndexes())
	objects, uploads := naUploadScript(t)

	ctx, cancel := db.Ctx()
	specs, err := db.Collection("NodeArchives").Indexes().ListSpecifications(ctx)
	cancel()
	csnNoError(t, err)
	found := map[string]bool{}
	for _, s := range specs {
		found[s.Name] = true
		switch s.Name {
		case "id_1":
			assert.True(t, s.Unique != nil && *s.Unique, "id_1 unique")
		case "dirty_since_1":
			assert.True(t, s.Sparse != nil && *s.Sparse, "dirty_since_1 sparse")
		}
	}
	assert.True(t, found["id_1"] && found["dirty_since_1"], "indexes %v", found)

	n := node.New("")
	id := n.Id
	e.ids = append(e.ids, id)
	ids = append(ids, id)
	csnNoError(t, n.Mkdir())
	csnNoError(t, n.Save())
	r := naGet(t, id)
	if !assert.NotNil(t, r, "marked by the save") || !assert.NotNil(t, r.DirtySince) {
		return
	}
	first := *r.DirtySince
	csnNoError(t, n.Save())
	r = naGet(t, id)
	assert.True(t, r.DirtySince.Equal(first), "second save keeps dirty_since")
	assert.Equal(t, int64(2), r.Saves)
	csnNoError(t, os.WriteFile(filepath.Join(n.IndexPath(), "record.idx"), []byte("record index"), 0600))

	base := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	pass := base.Add(time.Hour)
	naSetDirty(t, id, base)
	done, err := node.RunNodeArchives(pass)
	csnNoError(t, err)
	assert.Equal(t, 1, done)
	if !assert.Len(t, uploads(), 1) {
		return
	}
	assert.Contains(t, uploads()[0], "--objectname="+id+".node.zip ")
	body, err := os.ReadFile(filepath.Join(objects, id+".node.zip"))
	csnNoError(t, err)
	zr, err := zip.OpenReader(filepath.Join(objects, id+".node.zip"))
	csnNoError(t, err)
	names := []string{}
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	zr.Close()
	assert.Equal(t, []string{id + ".bson", "idx/record.idx"}, names)
	r = naGet(t, id)
	assert.Nil(t, r.DirtySince, "mark cleared")
	assert.Equal(t, "csn-s3", r.Location)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(body)), r.Sha256)
	assert.Equal(t, int64(len(body)), r.Size)
	assert.Equal(t, fmt.Sprintf("%x", md5.Sum(body)), r.ETag)
	assert.NotNil(t, r.UploadedAt)

	naSetDirty(t, id, base)
	done, err = node.RunNodeArchives(pass)
	csnNoError(t, err)
	assert.Equal(t, 1, done)
	assert.Len(t, uploads(), 1, "unchanged: not uploaded again")
	assert.Nil(t, naGet(t, id).DirtySince)

	// a save while the script runs: the upload is recorded, the node stays
	// marked
	hold := filepath.Join(objects, "hold")
	csnNoError(t, os.WriteFile(hold, nil, 0600))
	csnNoError(t, os.WriteFile(filepath.Join(n.IndexPath(), "record.idx"), []byte("record index, second"), 0600))
	naSetDirty(t, id, base)
	passDone := make(chan error, 1)
	go func() {
		_, err := node.RunNodeArchives(pass)
		passDone <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); len(uploads()) < 2 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if !assert.Len(t, uploads(), 2, "upload started") {
		os.Remove(hold)
		<-passDone
		return
	}
	n.Attributes = map[string]interface{}{"saved": "during the upload"}
	csnNoError(t, n.Save())
	csnNoError(t, os.Remove(hold))
	csnNoError(t, <-passDone)
	r = naGet(t, id)
	if assert.NotNil(t, r.DirtySince, "saved during the upload: still marked") {
		assert.True(t, r.DirtySince.Equal(base))
	}
	assert.NotEqual(t, fmt.Sprintf("%x", sha256.Sum256(body)), r.Sha256, "the new upload is recorded")

	csnNoError(t, os.WriteFile(filepath.Join(objects, "exit"), []byte("1"), 0600))
	csnNoError(t, os.WriteFile(filepath.Join(n.IndexPath(), "record.idx"), []byte("record index, rebuilt"), 0600))
	naSetDirty(t, id, base)
	_, err = node.RunNodeArchives(pass)
	assert.Error(t, err)
	assert.Len(t, uploads(), 3)
	r = naGet(t, id)
	assert.NotNil(t, r.DirtySince, "still marked")
	assert.Equal(t, 1, r.Tries)
	assert.Contains(t, r.LastError, "Could not connect")
	if assert.NotNil(t, r.NextTry) {
		assert.True(t, r.NextTry.Equal(pass.Add(5*time.Minute)), "next try %s", r.NextTry)
	}

	deleted, err := n.Delete()
	csnNoError(t, err)
	assert.True(t, deleted)
	assert.Nil(t, naGet(t, id), "record removed")
	ctx, cancel = db.Ctx()
	var queued []bson.M
	cur, err := db.Collection("RemoteDeletes").Find(ctx, bson.M{"node_id": id})
	csnNoError(t, err)
	csnNoError(t, cur.All(ctx, &queued))
	cancel()
	if assert.Len(t, queued, 1) {
		assert.Equal(t, "csn-s3", queued[0]["location"])
		assert.Equal(t, bson.A{id + ".node.zip"}, queued[0]["objects"])
	}
	done, err = node.RunRemoteDeletes(time.Now())
	csnNoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{"--bucket= --region= --objectname=" + id + ".node.zip --s3endpoint="}, deletes())
}
