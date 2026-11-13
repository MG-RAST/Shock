package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// notFoundStore is a memStore whose Load reports missing nodes like the
// MongoDB store does.
type notFoundStore struct{ *memStore }

func (s notFoundStore) Load(id string) (*Node, error) {
	s.mu.Lock()
	_, ok := s.nodes[id]
	s.mu.Unlock()
	if !ok {
		return nil, db.ErrNotFound
	}
	return s.memStore.Load(id)
}

// useLogger sets up console logging for code that logs (cache.Remove).
func useLogger() {
	if logger.Log == nil {
		conf.LOG_OUTPUT = "console"
		logger.Initialize()
	}
}

func useEvictionConf(t *testing.T) {
	t.Helper()
	useLogger()
	prevLoc, prevTransit := conf.LocationsMap, conf.TransitMap
	t.Cleanup(func() { conf.LocationsMap, conf.TransitMap = prevLoc, prevTransit })
	conf.LocationsMap = map[string]*conf.LocationConfig{
		"s3":    {ID: "s3", Type: "S3", Persistent: true},
		"local": {ID: "local", Type: "S3", Persistent: false},
	}
	conf.TransitMap = map[string]struct{}{}
}

// lockFree reports whether the node lock of id can be taken right away.
func lockFree(id string) bool {
	done := make(chan struct{})
	go func() {
		if locker.NodeLockMgr.LockNode(id) == nil {
			locker.NodeLockMgr.UnlockNode(id)
		}
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func TestCacheEvictionGuard(t *testing.T) {
	useEvictionConf(t)
	ms, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-0000000evict")
	store = notFoundStore{ms}
	ms.nodes["a1b2c3-persistent"] = &Node{Id: "a1b2c3-persistent", Locations: []Location{{ID: "local"}, {ID: "s3"}}}
	ms.nodes["a1b2c3-volatile"] = &Node{Id: "a1b2c3-volatile", Locations: []Location{{ID: "local"}, {ID: "unknown"}}}
	ms.nodes["a1b2c3-busy"] = &Node{Id: "a1b2c3-busy", Locations: []Location{{ID: "s3"}}}

	evict, release := cacheEvictionGuard("a1b2c3-persistent")
	if assert.True(t, evict) {
		_, inTransit := conf.TransitMap["a1b2c3-persistent"]
		assert.True(t, inTransit, "node is in transit during the eviction")
		assert.False(t, lockFree("a1b2c3-persistent"), "node lock held during the eviction")
		release()
		_, inTransit = conf.TransitMap["a1b2c3-persistent"]
		assert.False(t, inTransit)
		assert.True(t, lockFree("a1b2c3-persistent"))
	}

	evict, _ = cacheEvictionGuard("a1b2c3-volatile")
	assert.False(t, evict, "no persistent location: keep the only copy")
	assert.True(t, lockFree("a1b2c3-volatile"))
	assert.Empty(t, conf.TransitMap)

	evict, release = cacheEvictionGuard("a1b2c3-orphan")
	assert.True(t, evict, "node gone from the database")
	if evict {
		release()
	}

	conf.TransitMap["a1b2c3-busy"] = struct{}{} // FMOpen is downloading it
	evict, _ = cacheEvictionGuard("a1b2c3-busy")
	assert.False(t, evict)
	assert.True(t, lockFree("a1b2c3-busy"))
}

func TestRemoveCachedCopy(t *testing.T) {
	useLogger()
	root := t.TempDir()
	prevCache := conf.PATH_CACHE
	t.Cleanup(func() { conf.PATH_CACHE = prevCache })
	conf.PATH_CACHE = filepath.Join(root, "cache")

	mk := func(id string) (n *Node, cacheFile string) {
		n = &Node{Id: id}
		if err := n.Mkdir(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		cacheFile = filepath.Join(conf.PATH_CACHE, id[0:2], id[2:4], id[4:6], id, id+".data")
		if err := os.MkdirAll(filepath.Dir(cacheFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cacheFile, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}

	// no copy node: the cache dir goes
	n, cacheFile := mk("c0ffee-0000-4000-8000-000000000001")
	n.removeCachedCopy("")
	_, err := os.Stat(filepath.Dir(cacheFile))
	assert.True(t, os.IsNotExist(err))

	// the copy node took over the symlink into the cache dir: keep it
	n, cacheFile = mk("c0ffee-0000-4000-8000-000000000002")
	takeover := filepath.Join(root, "copy.data")
	if err := os.Symlink(cacheFile, takeover); err != nil {
		t.Fatal(err)
	}
	n.removeCachedCopy(takeover)
	_, err = os.Stat(takeover)
	assert.NoError(t, err, "copy node data still readable")

	// the copy node got a real copy of the file: the cache dir goes
	n, cacheFile = mk("c0ffee-0000-4000-8000-000000000003")
	realCopy := filepath.Join(root, "real.data")
	if err := os.WriteFile(realCopy, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	n.removeCachedCopy(realCopy)
	_, err = os.Stat(filepath.Dir(cacheFile))
	assert.True(t, os.IsNotExist(err))
}
