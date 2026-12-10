package node

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The recovery sweep of auto_upload_release. The upload queue lives in
// memory: nodes in it are lost at a restart, nodes are dropped when it is
// full, and a release refused until its retries ran out is not tried again.
// With auto_upload_release a node is marked (upload_pending, the time it was
// queued) in the save that records its data file, and the mark is cleared by
// the attempt that releases the file or ends for good (finishUpload). The
// sweep queues the nodes still marked again: once in the background at
// startup, for every node marked before the server started (whatever was in
// the queue then is gone), then every sweepInterval for the nodes marked more
// than sweepMinAge ago (not those still in the queue or retried now).
//
// The query reads the sparse index upload_pending_1, which holds only the
// marked nodes (ensureUploadPendingIndex creates it in the background, so a
// first build on a large collection does not hold up the start). It reads
// sweepBatch nodes at a time in upload_pending order (id and mark only), each
// batch with the time limit sweepMaxTime, and queues them only while the
// queue holds fewer than sweepQueueLow entries, so a sweep feeds the queue as
// it drains instead of filling it.
var (
	sweepInterval = time.Hour
	sweepMinAge   = time.Hour
	sweepBatch    = 100
	sweepQueueLow = 100
	sweepPoll     = 5 * time.Second
)

// sweepMaxTime bounds the query of one batch of the sweep (maxTimeMS).
const sweepMaxTime = time.Minute

// uploadPendingHint selects the index upload_pending_1 (and is the sort).
var uploadPendingHint = bson.D{{Key: "upload_pending", Value: 1}}

// pendingUpload is the part of a node the sweep reads.
type pendingUpload struct {
	Id            string    `bson:"id"`
	UploadPending time.Time `bson:"upload_pending"`
}

// pendingUploadsFilter selects the nodes marked in [from, cutoff).
func pendingUploadsFilter(from, cutoff time.Time) db.M {
	return db.M{"upload_pending": db.M{"$gte": from, "$lt": cutoff}}
}

// pendingUploadsCmd reads the first limit nodes of pendingUploadsFilter in
// upload_pending order from upload_pending_1 (hinted; the index gives the
// bounds and the order, so the server sorts nothing).
func pendingUploadsCmd(from, cutoff time.Time, limit int) bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: pendingUploadsFilter(from, cutoff)},
		{Key: "sort", Value: uploadPendingHint},
		{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "upload_pending", Value: 1}, {Key: "_id", Value: 0}}},
		{Key: "hint", Value: uploadPendingHint},
		{Key: "limit", Value: limit},
		{Key: "singleBatch", Value: true},
	}
}

// findPendingUploads returns the first limit nodes marked in [from, cutoff),
// oldest mark first.
func findPendingUploads(from, cutoff time.Time, limit int) (batch []pendingUpload, err error) {
	if !onMongo() {
		nodes := Nodes{}
		if _, err = dbFind(pendingUploadsFilter(from, cutoff), &nodes, "upload_pending", nil); err != nil {
			return nil, err
		}
		// in a stable order, as an index scan returns them
		sort.Slice(nodes, func(i, j int) bool {
			a, b := nodes[i].UploadPending, nodes[j].UploadPending
			return a.Before(*b) || (a.Equal(*b) && nodes[i].Id < nodes[j].Id)
		})
		for _, n := range nodes {
			if len(batch) == limit {
				break
			}
			batch = append(batch, pendingUpload{n.Id, *n.UploadPending})
		}
		return batch, nil
	}
	err = queryNodes(sweepMaxTime, pendingUploadsCmd(from, cutoff, limit), func(ctx context.Context, cur *mongo.Cursor) error {
		for cur.Next(ctx) {
			var p pendingUpload
			if err := cur.Decode(&p); err != nil {
				return err
			}
			batch = append(batch, p)
		}
		return cur.Err()
	})
	return batch, err
}

// ensureUploadPendingIndex creates the sparse index upload_pending_1 (nothing
// if it exists); replaced in tests.
var ensureUploadPendingIndex = func() error {
	if !onMongo() {
		return nil
	}
	c, err := nodesCollection()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: uploadPendingHint, Options: options.Index().SetSparse(true)})
	return err
}

// errNoUploadQueue is returned by SweepUploads without an upload queue.
var errNoUploadQueue = errors.New("no upload queue")

// waitQueueRoom waits until the upload queue holds fewer than sweepQueueLow
// entries; false if there is no queue.
func waitQueueRoom() bool {
	for {
		q := UploadQueue
		if q == nil {
			return false
		}
		if len(q) < sweepQueueLow {
			return true
		}
		time.Sleep(sweepPoll)
	}
}

// SweepUploads queues the nodes marked for the auto-upload before cutoff
// (see above), oldest mark first, and returns how many it queued. It creates
// the index first. It stops at the first error (index not created, query
// failed or timed out, no queue, queue full); the
// nodes not queued keep their mark for the next sweep. Nodes that share the
// mark (to the millisecond) of the last node of a batch are read again by
// the next batch and skipped; only if more than sweepBatch nodes share one
// millisecond are the ones beyond the batch left to the next sweep.
func SweepUploads(cutoff time.Time) (queued int, err error) {
	if err = ensureUploadPendingIndex(); err != nil {
		return 0, fmt.Errorf("cannot create the index upload_pending_1: %w", err)
	}
	from := time.Time{}
	seen := map[string]bool{} // queued, marked at from
	for {
		batch, err := findPendingUploads(from, cutoff, sweepBatch)
		if err != nil {
			return queued, err
		}
		fresh := 0
		for _, p := range batch {
			if seen[p.Id] {
				continue
			}
			fresh++
			if !waitQueueRoom() {
				return queued, errNoUploadQueue
			}
			if !QueueUpload(p.Id) {
				return queued, fmt.Errorf("upload queue full at node %s", p.Id)
			}
			queued++
			if !p.UploadPending.Equal(from) {
				from, seen = p.UploadPending, map[string]bool{}
			}
			seen[p.Id] = true
		}
		if len(batch) < sweepBatch {
			return queued, nil
		}
		if fresh == 0 {
			from, seen = from.Add(time.Millisecond), map[string]bool{}
		}
	}
}

// runUploadSweep is one sweep of the nodes marked before cutoff.
func runUploadSweep(cutoff time.Time) {
	queued, err := SweepUploads(cutoff)
	if err != nil {
		logger.Errorf("(UploadSweep) sweep stopped after queueing %d nodes: %s", queued, err.Error())
		return
	}
	if queued > 0 {
		logger.Infof("(UploadSweep) queued %d nodes whose upload or release was not finished", queued)
	}
}

// startUploadSweep runs the sweeps in the background (see above).
func startUploadSweep() {
	start := time.Now()
	go func() {
		cutoff := start
		for {
			runUploadSweep(cutoff)
			time.Sleep(sweepInterval)
			cutoff = time.Now().Add(-sweepMinAge)
		}
	}()
}
