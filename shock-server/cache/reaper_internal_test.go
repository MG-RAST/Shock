package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

func TestReaperFollowsGuardDecisions(t *testing.T) {
	root := t.TempDir()
	prevData, prevCache, prevGuard := conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard
	t.Cleanup(func() { conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard = prevData, prevCache, prevGuard })
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")

	ids := map[string]string{
		"old":     "aa0000-old",
		"fresh":   "aa0000-fresh",
		"busy":    "aa0000-busy",
		"dropped": "aa0000-dropped",
		"touched": "aa0000-touched",
	}
	// every node has a cached copy: data file in cache, symlink in data
	cacheFile := func(id string) string {
		dir, _ := CachePath(id)
		return filepath.Join(dir, id+".data")
	}
	dataLink := func(id string) string {
		dir, _ := nodeDir(conf.PATH_DATA, id)
		return filepath.Join(dir, id+".data")
	}
	CacheMap = map[string]*Item{}
	for name, id := range ids {
		for _, f := range []string{cacheFile(id), dataLink(id)} {
			if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(cacheFile(id), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(cacheFile(id), dataLink(id)); err != nil {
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
	assert.Len(t, CacheMap, 5)

	asked := map[string]bool{}
	released := map[string]bool{}
	EvictionGuard = func(id string) (Decision, func()) {
		asked[id] = true
		switch id {
		case ids["busy"]:
			return GuardSkip, nil
		case ids["dropped"]:
			return GuardDrop, nil
		case ids["touched"]:
			Touch(id) // a read while the guard checked the node
		}
		return GuardEvict, func() { released[id] = true }
	}
	cr.cleanExpiredCache()

	assert.False(t, asked[ids["fresh"]], "fresh item not considered")
	for _, name := range []string{"old", "busy", "dropped", "touched"} {
		assert.True(t, asked[ids[name]], name)
	}
	assert.True(t, released[ids["old"]] && released[ids["touched"]], "reservations released")

	exists := func(p string) bool {
		_, err := os.Lstat(p)
		return err == nil
	}
	assert.False(t, exists(cacheFile(ids["old"])), "old: cached file evicted")
	assert.False(t, exists(dataLink(ids["old"])), "old: data link evicted")
	assert.NotContains(t, CacheMap, ids["old"])

	// dropped: forgotten, nothing deleted (e.g. an orphan)
	assert.NotContains(t, CacheMap, ids["dropped"])
	assert.True(t, exists(cacheFile(ids["dropped"])) && exists(dataLink(ids["dropped"])), "dropped: disk untouched")

	for _, name := range []string{"fresh", "busy", "touched"} {
		assert.True(t, exists(cacheFile(ids[name])) && exists(dataLink(ids[name])), name)
		assert.Contains(t, CacheMap, ids[name], name)
	}
}
