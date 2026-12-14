package locker_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// lkWhileChanging calls read repeatedly while change(i) runs in another
// goroutine for i = 0 .. 499, and at least once after the first change.
func lkWhileChanging(change func(i int), read func()) {
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			change(i)
			if i == 0 {
				close(started)
			}
		}
	}()
	<-started
	for {
		read()
		select {
		case <-done:
			return
		default:
		}
	}
}

// TestFileLockerGetAllWhileLocksChange encodes the result of GetAll, as
// GET /locked/file does, while file locks are added, marked with an error and
// removed. Run with -race: the result must not share state with the locker.
func TestFileLockerGetAllWhileLocksChange(t *testing.T) {
	f := locker.NewFileLocker()
	f.Add("lk-file-kept")
	f.Error("lk-file-kept", errors.New("assembly failed"))
	lkWhileChanging(func(i int) {
		id := fmt.Sprintf("lk-file-%d", i%8)
		f.Add(id)
		f.Error(id, fmt.Errorf("assembly %d failed", i))
		f.Remove(id)
	}, func() {
		_, err := json.Marshal(f.GetAll())
		assert.NoError(t, err)
	})

	// the copy keeps the content of the locks
	all := f.GetAll()
	if assert.Contains(t, all, "lk-file-kept") {
		assert.Equal(t, f.Get("lk-file-kept").Error, all["lk-file-kept"].Error)
	}
}

// TestIndexLockerGetAllWhileLocksChange encodes the result of GetAll, as
// GET /locked/index does, while index locks are added, marked with an error
// and removed. Run with -race: the result must not share state with the locker.
func TestIndexLockerGetAllWhileLocksChange(t *testing.T) {
	l := locker.NewIndexLocker()
	l.Add("lk-node-kept", "record")
	l.Error("lk-node-kept", "record", errors.New("indexing failed"))
	lkWhileChanging(func(i int) {
		id := fmt.Sprintf("lk-node-%d", i%8)
		l.Add(id, "record")
		l.Add(id, "chunkrecord")
		l.Error(id, "record", fmt.Errorf("indexing %d failed", i))
		l.Remove(id, "record")
		l.Remove(id, "chunkrecord")
	}, func() {
		_, err := json.Marshal(l.GetAll())
		assert.NoError(t, err)
	})

	all := l.GetAll()
	if assert.Contains(t, all, "lk-node-kept") && assert.Contains(t, all["lk-node-kept"], "record") {
		assert.Equal(t, l.Get("lk-node-kept", "record").Error, all["lk-node-kept"]["record"].Error)
	}
}
