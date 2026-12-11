package node

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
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
// startup (once cache.Initialize has run), for every node marked before the
// server started (whatever was in the queue then is gone), then every
// sweepInterval for the nodes marked more than sweepMinAge ago and not
// queued, processed or waiting for a retry now (uploadBusy).
//
// The query reads the sparse index upload_pending_1, which holds only the
// marked nodes (startUploadPendingIndex creates it in the background with its
// own time limit, so a first build on a large collection does not hold up the
// start; a sweep before it exists is skipped). It reads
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

// uploadPendingIndexName is the name MongoDB gives the index on
// upload_pending.
const uploadPendingIndexName = "upload_pending_1"

// hasUploadPendingIndex reports whether listIndexes shows the index
// upload_pending_1; replaced in tests.
var hasUploadPendingIndex = func() (bool, error) {
	if !onMongo() {
		return true, nil
	}
	c, err := nodesCollection()
	if err != nil {
		return false, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	specs, err := c.Indexes().ListSpecifications(ctx)
	if err != nil {
		return false, err
	}
	for _, s := range specs {
		if s.Name == uploadPendingIndexName {
			return true, nil
		}
	}
	return false, nil
}

// createUploadPendingIndex creates the sparse index upload_pending_1 with
// ctx (nothing if it exists); replaced in tests.
var createUploadPendingIndex = func(ctx context.Context) error {
	c, err := nodesCollection()
	if err != nil {
		return err
	}
	_, err = c.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: uploadPendingHint, Options: options.Index().SetSparse(true)})
	return err
}

// uploadPendingIndexTimeout bounds the build of upload_pending_1. It has its
// own context, not db.Ctx(): the first build on a large collection reads
// every node and may take much longer than a database call.
var uploadPendingIndexTimeout = 24 * time.Hour

// indexBuild tells whether a build of upload_pending_1 started by
// startUploadPendingIndex is running.
var indexBuild struct {
	sync.Mutex
	running bool
}

// startUploadPendingIndex builds upload_pending_1 in the background unless
// a build started here is running.
func startUploadPendingIndex() {
	indexBuild.Lock()
	defer indexBuild.Unlock()
	if indexBuild.running {
		return
	}
	indexBuild.running = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), uploadPendingIndexTimeout)
		defer cancel()
		logger.Infof("(UploadSweep) building the index %s in the background", uploadPendingIndexName)
		err := createUploadPendingIndex(ctx)
		indexBuild.Lock()
		indexBuild.running = false
		indexBuild.Unlock()
		if err != nil {
			logger.Errorf("(UploadSweep) cannot create the index %s (the next sweep tries again): %s", uploadPendingIndexName, err.Error())
			return
		}
		logger.Infof("(UploadSweep) index %s created", uploadPendingIndexName)
	}()
}

// uploadPendingIndexBuilding reports whether a build started by
// startUploadPendingIndex is running.
func uploadPendingIndexBuilding() bool {
	indexBuild.Lock()
	defer indexBuild.Unlock()
	return indexBuild.running
}

// ErrNoUploadPendingIndex is returned by SweepUploads while the index
// upload_pending_1 does not exist or is being built.
var ErrNoUploadPendingIndex = errors.New("the index " + uploadPendingIndexName + " does not exist yet (built in the background), sweep skipped")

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
// (see above), oldest mark first, and returns how many it queued. Nodes
// still queued, being processed or waiting for a release retry (uploadBusy)
// are skipped. While listIndexes does not show the index upload_pending_1,
// or a build of it started here is running, it reads nothing (no query
// without the index) and returns ErrNoUploadPendingIndex; it starts the
// build in the background if the index does not exist. It stops at the
// first error (query failed or timed out, no queue, queue full); the
// nodes not queued keep their mark for the next sweep. Nodes that share the
// mark (to the millisecond) of the last node of a batch are read again by
// the next batch and skipped; only if more than sweepBatch nodes share one
// millisecond are the ones beyond the batch left to the next sweep.
func SweepUploads(cutoff time.Time) (queued int, err error) {
	exists, err := hasUploadPendingIndex()
	if err != nil {
		return 0, fmt.Errorf("cannot list the indexes: %w", err)
	}
	if !exists {
		startUploadPendingIndex()
	}
	if !exists || uploadPendingIndexBuilding() {
		return 0, ErrNoUploadPendingIndex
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
			if !uploadBusy(p.Id) {
				if !waitQueueRoom() {
					return queued, errNoUploadQueue
				}
				if !QueueUpload(p.Id) {
					return queued, fmt.Errorf("upload queue full at node %s", p.Id)
				}
				queued++
			}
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
	if errors.Is(err, ErrNoUploadPendingIndex) {
		logger.Infof("(UploadSweep) %s", err.Error())
		return
	}
	if err != nil {
		logger.Errorf("(UploadSweep) sweep stopped after queueing %d nodes: %s", queued, err.Error())
		return
	}
	if queued > 0 {
		logger.Infof("(UploadSweep) queued %d nodes whose upload or release was not finished", queued)
	}
}

// cacheInitialized is closed once cache.Initialize has run
// (cache.Initialized); replaced in tests.
var cacheInitialized = cache.Initialized

// startUploadSweep runs the sweeps in the background (see above). The first
// waits until cache.Initialize has run: a release before that registers its
// copy with cache.Add in the CacheMap that Initialize then replaces.
func startUploadSweep() {
	start := time.Now()
	go func() {
		<-cacheInitialized()
		cutoff := start
		for {
			runUploadSweep(cutoff)
			time.Sleep(sweepInterval)
			cutoff = time.Now().Add(-sweepMinAge)
		}
	}()
}
