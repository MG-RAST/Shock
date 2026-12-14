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

// TestFileLockerGetAndAddWhileErrorSet encodes the results of Get and Add, as
// a node response does with file.locked, while Error records errors on the
// same lock. Run with -race: the results must not share state with the
// locker.
func TestFileLockerGetAndAddWhileErrorSet(t *testing.T) {
	f := locker.NewFileLocker()
	added := f.Add("lk-file-get")
	got := f.Get("lk-file-get")
	lkWhileChanging(func(i int) {
		f.Error("lk-file-get", fmt.Errorf("assembly %d failed", i))
	}, func() {
		_, err := json.Marshal([]*locker.LockInfo{added, got, f.Get("lk-file-get")})
		assert.NoError(t, err)
	})

	// a copy holds the state at the time of the call
	assert.Empty(t, added.Error)
	assert.Empty(t, got.Error)
	assert.Equal(t, "assembly 499 failed", f.Get("lk-file-get").Error)
	assert.Nil(t, f.Get("lk-file-missing"))
}

// TestIndexLockerGetAndAddWhileErrorSet encodes the results of Get and Add,
// as a node response does with indexes.<name>.locked, while Error records
// errors on the same lock. Run with -race: the results must not share state
// with the locker.
func TestIndexLockerGetAndAddWhileErrorSet(t *testing.T) {
	l := locker.NewIndexLocker()
	added := l.Add("lk-node-get", "record")
	got := l.Get("lk-node-get", "record")
	lkWhileChanging(func(i int) {
		l.Error("lk-node-get", "record", fmt.Errorf("indexing %d failed", i))
	}, func() {
		_, err := json.Marshal([]*locker.LockInfo{added, got, l.Get("lk-node-get", "record")})
		assert.NoError(t, err)
	})

	assert.Empty(t, added.Error)
	assert.Empty(t, got.Error)
	assert.Equal(t, "indexing 499 failed", l.Get("lk-node-get", "record").Error)
	assert.Nil(t, l.Get("lk-node-get", "chunkrecord"))
}

// TestNodeLockerGetLockedWhileLocksChange encodes the result of GetLocked,
// as GET /locked/node does, while node locks are taken and released. Run
// with -race: the result must not share state with the locker.
func TestNodeLockerGetLockedWhileLocksChange(t *testing.T) {
	l := locker.NewNodeLocker()
	mustLock := func(id string) {
		if err := l.LockNode(id); err != nil {
			t.Error(err)
		}
	}
	mustLock("lk-node-held")
	locked := l.GetLocked()
	lkWhileChanging(func(i int) {
		id := fmt.Sprintf("lk-node-%d", i%8)
		mustLock(id)
		l.UnlockNode(id)
		if i%2 == 0 {
			l.UnlockNode("lk-node-held")
			mustLock("lk-node-held")
		}
	}, func() {
		_, err := json.Marshal([][]*locker.NodeLock{locked, l.GetLocked()})
		assert.NoError(t, err)
	})

	// copies keep the exported fields
	if assert.Len(t, locked, 1) {
		assert.Equal(t, "lk-node-held", locked[0].Id)
		assert.True(t, locked[0].IsLocked)
	}
	locked = l.GetLocked()
	if assert.Len(t, locked, 1) {
		assert.Equal(t, "lk-node-held", locked[0].Id)
	}
	l.UnlockNode("lk-node-held")
	assert.Empty(t, l.GetLocked())
}
