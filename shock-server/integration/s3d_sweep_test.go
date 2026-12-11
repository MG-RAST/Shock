package integration_test

import (
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The recovery sweep of auto_upload_release (node.SweepUploads) run in this
// process against the MongoDB of the integration setup. The server under
// test has no auto_upload_release (no reachable S3), so no node of other
// tests is marked; the nodes here are marked in 2001 and swept with a cutoff
// in 2001, and removed afterwards (the index too, if the test created it).

// s3dInsert writes a node marked at at (unmarked if at is nil) into the
// database and returns its id.
func s3dInsert(t *testing.T, at *time.Time) string {
	t.Helper()
	id := csnUUID(t)
	doc := bson.M{"id": id, "created_on": time.Now(), "file": bson.M{"path": "", "size": 4, "checksum": bson.M{"md5": "d41d8cd98f00b204e9800998ecf8427e"}}}
	if at != nil {
		doc["upload_pending"] = *at
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("Nodes").InsertOne(ctx, doc)
	csnNoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		db.Collection("Nodes").DeleteOne(ctx, bson.M{"id": id})
	})
	return id
}

// s3dIndex returns the specification of the index upload_pending_1 (nil if
// there is none).
func s3dIndex(t *testing.T) (spec *struct{ sparse bool }) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	specs, err := db.Collection("Nodes").Indexes().ListSpecifications(ctx)
	csnNoError(t, err)
	for _, s := range specs {
		if s.Name == "upload_pending_1" {
			return &struct{ sparse bool }{s.Sparse != nil && *s.Sparse}
		}
	}
	return nil
}

// The sweep builds the sparse index upload_pending_1, queues exactly the
// nodes marked before the cutoff, oldest mark first, with a find hinted on
// that index, a batch limit and maxTimeMS (as the profiler records it), and
// the plan takes bounds and order from the index (no SORT stage).
func TestS3dSweepAgainstMongo(t *testing.T) {
	if logger.Log == nil {
		logger.Initialize()
	}
	if s3dIndex(t) == nil {
		t.Cleanup(func() {
			ctx, cancel := db.Ctx()
			defer cancel()
			db.Collection("Nodes").Indexes().DropOne(ctx, "upload_pending_1")
		})
	}
	prevQueue := node.UploadQueue
	t.Cleanup(func() { node.UploadQueue = prevQueue })
	node.UploadQueue = make(chan string, 10)

	base := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := base.Add(24 * time.Hour)
	second, first, late := base.Add(2*time.Second), base.Add(time.Second), cutoff.Add(time.Second)
	b := s3dInsert(t, &second)
	a := s3dInsert(t, &first)
	s3dInsert(t, &late)
	s3dInsert(t, nil)
	profiled := csnProfile(t)

	queued, err := s3dSweep(t, cutoff) // the index is built in the background
	csnNoError(t, err)
	assert.Equal(t, 2, queued)
	var got []string
	for len(node.UploadQueue) > 0 {
		got = append(got, <-node.UploadQueue)
	}
	assert.Equal(t, []string{a, b}, got)

	if idx := s3dIndex(t); assert.NotNil(t, idx, "index created") {
		assert.True(t, idx.sparse, "sparse: holds the marked nodes only")
	}

	cmd := csnCommand(t, profiled(), "sweep", func(f map[string]any) bool { return f["upload_pending"] != nil })
	ms := csnInt(cmd["maxTimeMS"])
	assert.True(t, ms > 50000 && ms <= 60000, "maxTimeMS %d", ms)
	assert.Equal(t, int64(1), csnInt(csnDoc(cmd["hint"])["upload_pending"]), "hint %v", cmd["hint"])
	assert.Equal(t, int64(100), csnInt(cmd["limit"]))

	ctx, cancel := db.Ctx()
	defer cancel()
	var res bson.M
	csnNoError(t, db.Database().RunCommand(ctx, bson.D{
		{Key: "explain", Value: bson.D{
			{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: bson.M{"upload_pending": bson.M{"$gte": time.Time{}, "$lt": cutoff}}},
			{Key: "sort", Value: bson.D{{Key: "upload_pending", Value: 1}}},
			{Key: "hint", Value: bson.D{{Key: "upload_pending", Value: 1}}},
			{Key: "limit", Value: 100},
		}},
		{Key: "verbosity", Value: "queryPlanner"},
	}).Decode(&res))
	plan, err := bson.MarshalExtJSON(res["queryPlanner"], false, false)
	csnNoError(t, err)
	assert.Contains(t, string(plan), `"indexName":"upload_pending_1"`)
	assert.False(t, strings.Contains(string(plan), `"stage":"SORT"`), "no sort stage: %s", plan)
}
