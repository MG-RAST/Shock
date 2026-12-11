package integration_test

import (
	"errors"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
)

// s3dSweep runs node.SweepUploads until the index upload_pending_1 exists:
// while it does not, the sweep starts building it in the background and
// returns node.ErrNoUploadPendingIndex (at most 30 s).
func s3dSweep(t *testing.T, cutoff time.Time) (int, error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		n, err := node.SweepUploads(cutoff)
		if !errors.Is(err, node.ErrNoUploadPendingIndex) || time.Now().After(deadline) {
			return n, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Without the index upload_pending_1 (as listIndexes shows) the sweep reads
// no node, as the profiler records: it returns node.ErrNoUploadPendingIndex
// and builds the sparse index in the background. Once it exists, the next
// sweep queues the marked node.
func TestS3dSweepIndexBuiltInBackground(t *testing.T) {
	if logger.Log == nil {
		logger.Initialize()
	}
	drop := func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		db.Collection("Nodes").Indexes().DropOne(ctx, "upload_pending_1")
	}
	if s3dIndex(t) != nil {
		drop() // built again below
	} else {
		t.Cleanup(drop)
	}
	prevQueue := node.UploadQueue
	t.Cleanup(func() { node.UploadQueue = prevQueue })
	node.UploadQueue = make(chan string, 10)

	base := time.Date(2001, 2, 1, 0, 0, 0, 0, time.UTC)
	cutoff := base.Add(24 * time.Hour)
	at := base.Add(time.Second)
	id := s3dInsert(t, &at)
	profiled := csnProfile(t)

	queued, err := node.SweepUploads(cutoff)
	assert.ErrorIs(t, err, node.ErrNoUploadPendingIndex)
	assert.Equal(t, 0, queued)
	assert.Equal(t, 0, len(node.UploadQueue))
	for _, e := range profiled() {
		f := csnDoc(csnDoc(e["command"])["filter"])
		assert.Nil(t, f["upload_pending"], "no query without the index: %v", e["command"])
	}

	queued, err = s3dSweep(t, cutoff)
	csnNoError(t, err)
	assert.Equal(t, 1, queued)
	if assert.Equal(t, 1, len(node.UploadQueue)) {
		assert.Equal(t, id, <-node.UploadQueue)
	}
	if idx := s3dIndex(t); assert.NotNil(t, idx, "index built") {
		assert.True(t, idx.sparse)
	}
}
