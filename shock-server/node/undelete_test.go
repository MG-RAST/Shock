package node

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

// undelT is the setup of an undelete test: remote deletes and node archives
// on (naRdelEnv) and s3DownloadArchive copying the archive from the bucket
// stand-in.
type undelT struct {
	r *rdelT
	e *naT
}

func undelEnv(t *testing.T) *undelT {
	t.Helper()
	r, e, _ := naRdelEnv(t)
	prev := s3DownloadArchive
	t.Cleanup(func() { s3DownloadArchive = prev })
	s3DownloadArchive = func(name string, path string, lc *conf.LocationConfig, _ time.Duration) (string, error) {
		body, ok := e.b.object(name)
		if !ok {
			return "", errors.New("exit status 1: NoSuchKey")
		}
		return fmt.Sprintf("%x", md5.Sum(body)), os.WriteFile(path, body, 0600)
	}
	return &undelT{r, e}
}

// undelDeleted stores node id with an attribute at "s3", uploads its archive
// and deletes it.
func (u *undelT) undelDeleted(t *testing.T, id string) {
	t.Helper()
	u.r.rdelStored(t, id)
	n := s3pLoad(t, u.r.gs, id)
	n.Attributes = map[string]interface{}{"project": "kept"}
	mustOK(t, n.Save())
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
	if _, ok := u.e.b.object(archiveObjectName(id)); !assert.True(t, ok, "archive uploaded") {
		t.FailNow()
	}
	deleted, err := deleteNode(t, id)
	mustOK(t, err)
	if !assert.True(t, deleted) || !assert.False(t, u.r.ds.has(id), "node gone") {
		t.FailNow()
	}
}

// A node deleted with a delay comes back from its archive with its
// attributes and its location; the pending delete is dropped and its
// objects stay when the delay is over.
func TestUndeleteDuringDelay(t *testing.T) {
	u := undelEnv(t)
	rdelDelay(t, 24*time.Hour)
	id := uid("undel-delay")
	u.undelDeleted(t, id)
	rec, ok := u.r.m.get(id, "s3")
	if !assert.True(t, ok, "delete queued") {
		t.FailNow()
	}
	_, err := os.Stat(filepath.Join(getPath(id), id+".bson"))
	assert.True(t, os.IsNotExist(err), "local node document gone")

	n, err := Undelete(id, "")
	mustOK(t, err)
	assert.Equal(t, id, n.Id)
	assert.Equal(t, map[string]interface{}{"project": "kept"}, n.Attributes)
	assert.True(t, n.storedAt("s3"), "the node knows where its data file is")
	assert.True(t, u.r.ds.has(id), "node stored")
	assert.Zero(t, u.r.m.count(), "pending delete dropped")
	assert.FileExists(t, filepath.Join(getPath(id), id+".bson"))
	assert.FileExists(t, filepath.Join(n.IndexPath(), "record.idx"), "index file back")
	assert.True(t, lockFree(id))
	na2TempEmpty(t)

	done, err := RunRemoteDeletes(rec.NextTry.Add(time.Hour))
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.True(t, u.r.hasObject(id), "data file object kept")
	assert.Empty(t, u.r.deleted())

	// the node is a node again: it can be deleted again
	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
}

// Without a pending delete (delete_remote off, or the record is gone) the
// location is named.
func TestUndeleteFromNamedLocation(t *testing.T) {
	u := undelEnv(t)
	id := uid("undel-named")
	u.undelDeleted(t, id)
	mustOK(t, u.r.m.remove(id, "s3"))

	_, err := Undelete(id, "")
	assert.ErrorIs(t, err, ErrUndeleteNoSource)
	assert.False(t, u.r.ds.has(id))
	_, err = Undelete(id, "nosuch")
	assert.ErrorIs(t, err, ErrUndeleteNoSource)

	n, err := Undelete(id, "s3")
	mustOK(t, err)
	assert.Equal(t, map[string]interface{}{"project": "kept"}, n.Attributes)
	assert.True(t, u.r.ds.has(id))
}

// Nothing is stored when the node exists, its archive or its data file is
// gone, or the archive is not that of the node.
func TestUndeleteRefusals(t *testing.T) {
	u := undelEnv(t)
	rdelDelay(t, 24*time.Hour)

	// the node exists
	live := uid("undel-live")
	u.r.rdelStored(t, live)
	_, err := Undelete(live, "s3")
	assert.ErrorIs(t, err, ErrUndeleteExists)

	// not a node id
	_, err = Undelete("../../etc", "s3")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)

	// the archive is gone
	noArchive := uid("undel-noarchive")
	u.undelDeleted(t, noArchive)
	u.e.b.mu.Lock()
	delete(u.e.b.objects, archiveObjectName(noArchive))
	u.e.b.mu.Unlock()
	_, err = Undelete(noArchive, "")
	assert.ErrorIs(t, err, ErrUndeleteNoArchive)
	assert.False(t, u.r.ds.has(noArchive))

	// the data file object is gone
	noData := uid("undel-nodata")
	u.undelDeleted(t, noData)
	u.r.b.mu.Lock()
	delete(u.r.b.objects, noData)
	u.r.b.mu.Unlock()
	_, err = Undelete(noData, "")
	assert.ErrorIs(t, err, ErrUndeleteNoData)
	assert.False(t, u.r.ds.has(noData), "no node without its data file")
	_, serr := os.Stat(filepath.Join(getPath(noData), noData+".bson"))
	assert.True(t, os.IsNotExist(serr), "nothing unpacked")
	assert.Equal(t, 1, len(mustRecs(t, u, noData)), "pending delete kept")

	// the data file object has another size
	otherSize := uid("undel-size")
	u.undelDeleted(t, otherSize)
	u.r.b.mu.Lock()
	u.r.b.objects[otherSize] = "short"
	u.r.b.mu.Unlock()
	_, err = Undelete(otherSize, "")
	assert.ErrorContains(t, err, "bytes")
	assert.False(t, u.r.ds.has(otherSize))

	// the archive of another node under this node's name
	wrong, other := uid("undel-wrong"), uid("undel-other")
	u.undelDeleted(t, wrong)
	u.undelDeleted(t, other)
	body, _ := u.e.b.object(archiveObjectName(other))
	u.e.b.mu.Lock()
	u.e.b.objects[archiveObjectName(wrong)] = body
	u.e.b.mu.Unlock()
	_, err = Undelete(wrong, "")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.False(t, u.r.ds.has(wrong))

	// a document of another node inside the archive
	var buf bytes.Buffer
	zr, zerr := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	mustOK(t, zerr)
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		if f.Name != other+".bson" {
			continue
		}
		rc, oerr := f.Open()
		mustOK(t, oerr)
		w, cerr := zw.Create(wrong + ".bson")
		mustOK(t, cerr)
		b := new(bytes.Buffer)
		_, cerr = b.ReadFrom(rc)
		mustOK(t, cerr)
		rc.Close()
		_, cerr = w.Write(b.Bytes())
		mustOK(t, cerr)
	}
	mustOK(t, zw.Close())
	u.e.b.mu.Lock()
	u.e.b.objects[archiveObjectName(wrong)] = buf.Bytes()
	u.e.b.mu.Unlock()
	_, err = Undelete(wrong, "")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.ErrorContains(t, err, other)
	assert.False(t, u.r.ds.has(wrong))
	na2TempEmpty(t)
}

func mustRecs(t *testing.T, u *undelT, id string) []remoteDelete {
	t.Helper()
	recs, err := u.r.m.forNode(id)
	mustOK(t, err)
	return recs
}

// The request is for admins: without a user it is refused; on a server
// without authentication it is a POST that answers with the node.
func TestUndeleteRequest(t *testing.T) {
	u := undelEnv(t)
	useLogger()
	id := uid("undel-request")
	u.undelDeleted(t, id)
	router := chi.NewRouter()
	router.HandleFunc("/node/{nid}/undelete", UndeleteRequest)
	serve := func(method string, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	prev := conf.USE_AUTH
	t.Cleanup(func() { conf.USE_AUTH = prev })

	conf.USE_AUTH = true
	assert.Equal(t, http.StatusUnauthorized, serve("POST", "/node/"+id+"/undelete").Code)
	assert.False(t, u.r.ds.has(id))

	conf.USE_AUTH = false
	assert.Equal(t, http.StatusMethodNotAllowed, serve("GET", "/node/"+id+"/undelete").Code)
	assert.Equal(t, http.StatusNotFound, serve("POST", "/node/"+uid("undel-unknown")+"/undelete").Code)
	rec := serve("POST", "/node/"+id+"/undelete?location=s3")
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), id)
	assert.True(t, u.r.ds.has(id))
	assert.Equal(t, http.StatusConflict, serve("POST", "/node/"+id+"/undelete").Code)
}
