package integration_test

import (
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// rdelInsertRecord writes the record doc (node_id, location csn-s3, due at
// at, plus the fields of extra) into RemoteDeletes.
func rdelInsertRecord(t *testing.T, e *csnEnv, id string, at time.Time, extra bson.M) {
	t.Helper()
	doc := bson.M{"node_id": id, "location": "csn-s3", "queued": at, "tries": 0, "next_try": at}
	for k, v := range extra {
		doc[k] = v
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("RemoteDeletes").InsertOne(ctx, doc)
	csnNoError(t, err)
	e.ids = append(e.ids, id)
}

// On real MongoDB: Delete stores the bucket and URL of the location in the
// record. The worker deletes the object of a record whose bucket and URL
// match the location; a record with another bucket, or without the fields,
// is dropped without running the script.
func TestRdelRecordAddressAgainstMongo(t *testing.T) {
	e, runs, _ := rdelSetup(t)
	lc := conf.LocationsMap["csn-s3"]
	lc.Bucket, lc.URL = "rdel-bucket", "http://127.0.0.1:9"

	id := e.insert("", true)
	n, err := node.Load(id)
	csnNoError(t, err)
	deleted, err := n.Delete()
	csnNoError(t, err)
	assert.True(t, deleted)
	var rec bson.M
	ctx, cancel := db.Ctx()
	err = db.Collection("RemoteDeletes").FindOne(ctx, bson.M{"node_id": id, "location": "csn-s3"}).Decode(&rec)
	cancel()
	csnNoError(t, err)
	assert.Equal(t, "rdel-bucket", rec["bucket"])
	assert.Equal(t, "http://127.0.0.1:9", rec["url"])

	now := time.Now()
	bare, moved := csnUUID(t), csnUUID(t)
	rdelInsertRecord(t, e, bare, now.Add(-time.Minute), nil)
	rdelInsertRecord(t, e, moved, now.Add(-time.Minute), bson.M{"bucket": "old-bucket", "url": "http://127.0.0.1:9"})

	done, err := node.RunRemoteDeletes(now.Add(time.Second))
	csnNoError(t, err)
	assert.Equal(t, 3, done)
	assert.Equal(t, []string{"--bucket=rdel-bucket --region= --objectname=" + id + ".data --s3endpoint=http://127.0.0.1:9"}, runs(), "only the matching record deleted")
	for _, r := range []string{id, bare, moved} {
		assert.Empty(t, rdelRecords(t, r), "record removed")
	}
}
