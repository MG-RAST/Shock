package integration_test

import (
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
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The remote deletes of [Cache] delete_remote (node.Delete queueing,
// node.RunRemoteDeletes) run in this process against the MongoDB of the
// integration setup, with a stand-in boto-s3-delete.py on PATH. The server
// under test runs without delete_remote, so it neither writes nor reads the
// collection RemoteDeletes; the collection is dropped afterwards if the test
// created it, otherwise only the test's records are removed.

// rdelRecord is a record of RemoteDeletes as stored.
type rdelRecord struct {
	NodeId    string    `bson:"node_id"`
	Location  string    `bson:"location"`
	Queued    time.Time `bson:"queued"`
	Tries     int       `bson:"tries"`
	LastError string    `bson:"last_error"`
	NextTry   time.Time `bson:"next_try"`
}

// rdelSetup is csnSetup with delete_remote on, the indexes of RemoteDeletes
// created, and a stand-in boto-s3-delete.py that appends its arguments to a
// file and exits with the status in that directory's file "exit" (0 at
// first). It returns the function that lists the script runs, and the file
// for the exit status.
func rdelSetup(t *testing.T) (*csnEnv, func() []string, string) {
	t.Helper()
	e := csnSetup(t)
	prevOn := conf.DELETE_REMOTE
	conf.DELETE_REMOTE = true
	ctx, cancel := db.Ctx()
	names, err := db.Database().ListCollectionNames(ctx, bson.M{"name": "RemoteDeletes"})
	cancel()
	csnNoError(t, err)
	existed := len(names) > 0
	t.Cleanup(func() {
		conf.DELETE_REMOTE = prevOn
		ctx, cancel := db.Ctx()
		defer cancel()
		if !existed {
			db.Collection("RemoteDeletes").Drop(ctx)
			return
		}
		db.Collection("RemoteDeletes").DeleteMany(ctx, bson.M{"node_id": bson.M{"$in": e.ids}})
	})
	csnNoError(t, node.EnsureRemoteDeleteIndexes())

	dir := t.TempDir()
	runs, exit := filepath.Join(dir, "runs"), filepath.Join(dir, "exit")
	csnNoError(t, os.WriteFile(exit, []byte("0"), 0600))
	script := "#!/bin/sh\necho \"$@\" >> " + runs + "\nexit $(cat " + exit + ")\n"
	csnNoError(t, os.WriteFile(filepath.Join(dir, "boto-s3-delete.py"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return e, func() []string {
		b, err := os.ReadFile(runs)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}, exit
}

// rdelRecords returns the records of id.
func rdelRecords(t *testing.T, id string) (recs []rdelRecord) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	cur, err := db.Collection("RemoteDeletes").Find(ctx, bson.M{"node_id": id})
	csnNoError(t, err)
	csnNoError(t, cur.All(ctx, &recs))
	return recs
}

// rdelQueue writes a record for id at location csn-s3 (no bucket, no URL),
// due at at.
func rdelQueue(t *testing.T, e *csnEnv, id string, at time.Time) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("RemoteDeletes").InsertOne(ctx, bson.M{"node_id": id, "location": "csn-s3", "bucket": "", "url": "", "queued": at, "tries": 0, "next_try": at})
	csnNoError(t, err)
	e.ids = append(e.ids, id)
}

// rdelProfile turns on the profiler and returns a function that lists the
// find commands on RemoteDeletes recorded since.
func rdelProfile(t *testing.T) func() []bson.M {
	t.Helper()
	csnProfile(t) // turns it on and restores it
	since := time.Now().Add(-2 * time.Second)
	return func() []bson.M {
		ctx, cancel := db.Ctx()
		defer cancel()
		cur, err := db.Database().Collection("system.profile").Find(ctx, bson.M{
			"ns": db.Database().Name() + ".RemoteDeletes", "command.find": "RemoteDeletes", "ts": bson.M{"$gte": since}})
		csnNoError(t, err)
		var cmds []bson.M
		csnNoError(t, cur.All(ctx, &cmds))
		return cmds
	}
}

// Delete of a node stored at an S3 location writes one record (unique per
// node and location, the index next_try_1 for the worker); the worker's
// pass deletes the object through the script and removes the record. Its
// queries are bounded: the due records with a hint on next_try_1, a limit
// and maxTimeMS, sorted on next_try without a sort stage in the plan (the
// profiled command explained), the reference check with a hint on
// file.path_1, limit 1 and maxTimeMS.
func TestRdelQueueAndPassAgainstMongo(t *testing.T) {
	e, runs, _ := rdelSetup(t)
	id := e.insert("", true)
	n, err := node.Load(id)
	csnNoError(t, err)
	deleted, err := n.Delete()
	csnNoError(t, err)
	assert.True(t, deleted)
	_, err = node.Load(id)
	assert.True(t, db.IsNotFound(err), "node gone: %v", err)
	recs := rdelRecords(t, id)
	if assert.Len(t, recs, 1) {
		assert.Equal(t, "csn-s3", recs[0].Location)
		assert.Zero(t, recs[0].Tries)
		assert.False(t, recs[0].NextTry.IsZero())
	}

	ctx, cancel := db.Ctx()
	specs, err := db.Collection("RemoteDeletes").Indexes().ListSpecifications(ctx)
	cancel()
	csnNoError(t, err)
	found := map[string]bool{}
	for _, s := range specs {
		found[s.Name] = true
		if s.Name == "node_id_1_location_1" {
			assert.True(t, s.Unique != nil && *s.Unique, "unique")
		}
	}
	assert.True(t, found["node_id_1_location_1"] && found["next_try_1"], "indexes %v", found)
	ctx, cancel = db.Ctx()
	_, err = db.Collection("RemoteDeletes").InsertOne(ctx, bson.M{"node_id": id, "location": "csn-s3", "next_try": time.Now()})
	cancel()
	assert.True(t, mongo.IsDuplicateKeyError(err), "one record per node and location: %v", err)

	profiled := rdelProfile(t)
	nodesProfiled := csnProfile(t)
	done, err := node.RunRemoteDeletes(time.Now())
	csnNoError(t, err)
	assert.Equal(t, 1, done)
	assert.Empty(t, rdelRecords(t, id), "record removed")
	assert.Equal(t, []string{"--bucket= --region= --objectname=" + id + ".data --s3endpoint="}, runs())

	cmd := csnCommand(t, profiled(), "due", func(f map[string]any) bool { return f["next_try"] != nil })
	ms := csnInt(cmd["maxTimeMS"])
	assert.True(t, ms > 50000 && ms <= 60000, "maxTimeMS %d", ms)
	assert.Equal(t, int64(1), csnInt(csnDoc(cmd["hint"])["next_try"]), "hint %v", cmd["hint"])
	assert.Equal(t, int64(100), csnInt(cmd["limit"]))
	assert.Equal(t, int64(1), csnInt(csnDoc(cmd["sort"])["next_try"]), "sort %v", cmd["sort"])
	// the due command as the code sent it, without the session fields
	explained := bson.D{{Key: "find", Value: cmd["find"]}}
	for k, v := range cmd {
		if k != "find" && k != "lsid" && !strings.HasPrefix(k, "$") {
			explained = append(explained, bson.E{Key: k, Value: v})
		}
	}
	cmd = csnCommand(t, nodesProfiled(), "references", func(f map[string]any) bool {
		re, _ := csnPathOp(f, "$regex").(string)
		return strings.Contains(re, id)
	})
	ms = csnInt(cmd["maxTimeMS"])
	assert.True(t, ms > 250000 && ms <= 300000, "maxTimeMS %d", ms)
	assert.Equal(t, int64(1), csnInt(csnDoc(cmd["hint"])["file.path"]), "hint %v", cmd["hint"])
	assert.Equal(t, int64(1), csnInt(cmd["limit"]))

	var res bson.M
	ctx, cancel = db.Ctx()
	defer cancel()
	csnNoError(t, db.Database().RunCommand(ctx, bson.D{
		{Key: "explain", Value: explained},
		{Key: "verbosity", Value: "queryPlanner"},
	}).Decode(&res))
	plan, err := bson.MarshalExtJSON(res["queryPlanner"], false, false)
	csnNoError(t, err)
	assert.Contains(t, string(plan), `"indexName":"next_try_1"`)
	assert.False(t, strings.Contains(string(plan), `"stage":"SORT"`), "no sort stage: %s", plan)
}

// On real MongoDB: a record whose node exists or whose data file another
// node refers to is dropped without running the script; a failed delete
// keeps the record with tries, last_error and a later next_try, and is not
// tried before it; a record not due yet is left alone.
func TestRdelRecordsAgainstMongo(t *testing.T) {
	e, runs, exit := rdelSetup(t)
	now := time.Now()

	exists := e.insert("", true)
	rdelQueue(t, e, exists, now.Add(-time.Minute))
	gone := csnUUID(t)
	e.insert(filepath.Join(conf.PATH_DATA, csnRel(gone)), false) // a copy node of gone
	rdelQueue(t, e, gone, now.Add(-time.Minute))
	done, err := node.RunRemoteDeletes(now)
	csnNoError(t, err)
	assert.Equal(t, 2, done)
	assert.Empty(t, rdelRecords(t, exists))
	assert.Empty(t, rdelRecords(t, gone))
	assert.Empty(t, runs(), "no object deleted")

	failing, later := csnUUID(t), csnUUID(t)
	rdelQueue(t, e, failing, now.Add(-time.Minute))
	rdelQueue(t, e, later, now.Add(time.Hour))
	csnNoError(t, os.WriteFile(exit, []byte("1"), 0600))
	done, err = node.RunRemoteDeletes(now)
	assert.Error(t, err)
	assert.Zero(t, done)
	recs := rdelRecords(t, failing)
	if assert.Len(t, recs, 1) {
		assert.Equal(t, 1, recs[0].Tries)
		assert.Contains(t, recs[0].LastError, "exit status 1")
		assert.True(t, recs[0].NextTry.After(now.Add(4*time.Minute)), "next try %s", recs[0].NextTry)
	}
	assert.Len(t, runs(), 1)
	done, err = node.RunRemoteDeletes(now)
	csnNoError(t, err)
	assert.Zero(t, done)
	assert.Len(t, runs(), 1, "not due: not tried again")
	if recs := rdelRecords(t, later); assert.Len(t, recs, 1) {
		assert.Zero(t, recs[0].Tries)
	}

	csnNoError(t, os.WriteFile(exit, []byte("0"), 0600))
	done, err = node.RunRemoteDeletes(now.Add(2 * time.Hour))
	csnNoError(t, err)
	assert.Equal(t, 2, done)
	assert.Empty(t, rdelRecords(t, failing))
	assert.Empty(t, rdelRecords(t, later))
}
