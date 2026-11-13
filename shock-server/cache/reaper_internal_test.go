package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

func TestReaperAsksGuardOnlyForExpiredItems(t *testing.T) {
	root := t.TempDir()
	prevData, prevCache, prevGuard := conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard
	t.Cleanup(func() { conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard = prevData, prevCache, prevGuard })
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")

	ids := map[string]string{
		"old":     "aa0000-old",
		"fresh":   "aa0000-fresh",
		"kept":    "aa0000-kept",
		"touched": "aa0000-touched",
	}
	CacheMap = map[string]*Item{}
	for name, id := range ids {
		dir, _ := CachePath(id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		access := time.Now().Add(-2 * time.Hour)
		if name == "fresh" {
			access = time.Now()
		}
		CacheMap[id] = &Item{UUID: id, Access: access}
	}
	cr := &CacheCleanup{ttl: time.Hour}

	// without a guard nothing is evicted
	EvictionGuard = nil
	cr.cleanExpiredCache()
	assert.Len(t, CacheMap, 4)

	asked := map[string]bool{}
	released := map[string]bool{}
	EvictionGuard = func(id string) (bool, func()) {
		asked[id] = true
		if id == ids["kept"] {
			return false, nil
		}
		if id == ids["touched"] {
			Touch(id) // a read while the guard waited for the node lock
		}
		return true, func() { released[id] = true }
	}
	cr.cleanExpiredCache()

	assert.False(t, asked[ids["fresh"]], "fresh item not considered")
	for _, name := range []string{"old", "kept", "touched"} {
		assert.True(t, asked[ids[name]], name)
	}
	assert.True(t, released[ids["old"]] && released[ids["touched"]], "reservations released")

	exists := func(id string) bool {
		dir, _ := CachePath(id)
		_, err := os.Stat(dir)
		return err == nil
	}
	assert.False(t, exists(ids["old"]))
	assert.NotContains(t, CacheMap, ids["old"])
	for _, name := range []string{"fresh", "kept", "touched"} {
		assert.True(t, exists(ids[name]), name)
		assert.Contains(t, CacheMap, ids[name], name)
	}
}
