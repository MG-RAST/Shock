package cache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// spaceFixture gives every id a cached copy (data file in the cache dir,
// symlink in the data dir) and a CacheMap entry last used age ago.
type spaceFixture struct {
	t    *testing.T
	ages map[string]time.Duration
}

func newSpaceFixture(t *testing.T, ages map[string]time.Duration) *spaceFixture {
	t.Helper()
	root := t.TempDir()
	prevData, prevCache, prevGuard, prevUsage := conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard, diskUsage
	CacheMapLock.Lock()
	prevMap := CacheMap
	CacheMap = map[string]*Item{}
	CacheMapLock.Unlock()
	t.Cleanup(func() {
		conf.PATH_DATA, conf.PATH_CACHE, EvictionGuard, diskUsage = prevData, prevCache, prevGuard, prevUsage
		CacheMapLock.Lock()
		CacheMap = prevMap
		CacheMapLock.Unlock()
	})
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")
	f := &spaceFixture{t: t, ages: ages}
	for id, age := range ages {
		for _, p := range []string{f.cacheFile(id), f.dataLink(id)} {
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(f.cacheFile(id), []byte("0123456789"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.cacheFile(id), f.dataLink(id)); err != nil {
			t.Fatal(err)
		}
		item := &Item{UUID: id, Size: 10, CreatedOn: time.Now().Add(-age)}
		if id != "bb0000-created" { // no access time: the creation time counts
			item.Access = time.Now().Add(-age)
		}
		CacheMap[id] = item
	}
	return f
}

func (f *spaceFixture) cacheFile(id string) string {
	dir, _ := CachePath(id)
	return filepath.Join(dir, id+".data")
}

func (f *spaceFixture) dataLink(id string) string {
	dir, _ := nodeDir(conf.PATH_DATA, id)
	return filepath.Join(dir, id+".data")
}

func (f *spaceFixture) cached(id string) bool {
	_, err := os.Lstat(f.cacheFile(id))
	return err == nil
}

// files counts the cached copies still on disk.
func (f *spaceFixture) files() int {
	n := 0
	for id := range f.ages {
		if f.cached(id) {
			n++
		}
	}
	return n
}

func TestEvictForSpace(t *testing.T) {
	h := time.Hour
	f := newSpaceFixture(t, map[string]time.Duration{
		// not evictable: the guard says so (all older than the evictable ones)
		"bb0000-orphan":     10 * h,
		"bb0000-referenced": 9 * h,
		"bb0000-pinned":     8 * h,
		"bb0000-locked":     7 * h,
		"bb0000-transit":    6 * h,
		// evictable, oldest first
		"bb0000-old1":    5 * h,
		"bb0000-created": 4 * h, // no access time, created 4h ago
		"bb0000-old3":    3 * h,
		"bb0000-old4":    2 * h,
		"bb0000-old5":    90 * time.Minute,
		// used within SpaceMinAge
		"bb0000-fresh": 10 * time.Minute,
	})
	// 11 cached copies: 40 + 5*11 = 95%; below the low watermark (90%) with 9
	diskUsage = func(string) (int, error) { return 40 + 5*f.files(), nil }

	var asked []string
	released := map[string]int{}
	EvictionGuard = func(id string) (Decision, func()) {
		asked = append(asked, id)
		switch id {
		case "bb0000-orphan", "bb0000-referenced", "bb0000-pinned":
			return GuardDrop, nil
		case "bb0000-locked", "bb0000-transit":
			return GuardSkip, nil
		}
		return GuardEvict, func() { released[id]++ }
	}
	// a TTL far away: eviction for space ignores it
	cr := &CacheCleanup{ttl: 1000 * h, high: 95, low: 90}

	// below the high watermark nothing happens
	cr.high = 96
	cr.evictForSpace()
	assert.Empty(t, asked, "below the high watermark")
	assert.Equal(t, 11, f.files())

	cr.high = 95
	cr.evictForSpace()
	assert.Equal(t, []string{
		"bb0000-orphan", "bb0000-referenced", "bb0000-pinned", "bb0000-locked", "bb0000-transit",
		"bb0000-old1", "bb0000-created",
	}, asked, "least recently used first, stopping below the low watermark")
	assert.Equal(t, map[string]int{"bb0000-old1": 1, "bb0000-created": 1}, released, "reservations released")
	for _, id := range []string{"bb0000-old1", "bb0000-created"} {
		assert.False(t, f.cached(id), id)
		_, err := os.Lstat(f.dataLink(id))
		assert.True(t, os.IsNotExist(err), id+": data link removed")
		assert.NotContains(t, CacheMap, id)
	}
	for _, id := range []string{"bb0000-old3", "bb0000-old4", "bb0000-old5", "bb0000-fresh", "bb0000-locked", "bb0000-transit"} {
		assert.True(t, f.cached(id), id)
		assert.Contains(t, CacheMap, id, id)
	}
	// dropped entries are forgotten, their files kept
	for _, id := range []string{"bb0000-orphan", "bb0000-referenced", "bb0000-pinned"} {
		assert.True(t, f.cached(id), id)
		assert.NotContains(t, CacheMap, id, id)
	}
	assert.Equal(t, 85, 40+5*f.files())
}

// Each entry is tried once per pass, also when usage stays above the low
// watermark; copies used within SpaceMinAge are never tried.
func TestEvictForSpaceOneAttemptPerPass(t *testing.T) {
	f := newSpaceFixture(t, map[string]time.Duration{
		"bb0000-busy1": 3 * time.Hour,
		"bb0000-busy2": 2 * time.Hour,
		"bb0000-fresh": 59 * time.Minute,
	})
	diskUsage = func(string) (int, error) { return 99, nil }
	asked := map[string]int{}
	EvictionGuard = func(id string) (Decision, func()) {
		asked[id]++
		return GuardSkip, nil
	}
	cr := &CacheCleanup{ttl: time.Hour, high: 95, low: 90}
	cr.evictForSpace()
	assert.Equal(t, map[string]int{"bb0000-busy1": 1, "bb0000-busy2": 1}, asked)
	assert.Equal(t, 3, f.files())

	// a read while the guard checked the node keeps the copy
	asked = map[string]int{}
	var released int
	EvictionGuard = func(id string) (Decision, func()) {
		asked[id]++
		Touch(id)
		return GuardEvict, func() { released++ }
	}
	cr.evictForSpace()
	assert.Equal(t, 2, released)
	assert.Equal(t, 3, f.files(), "touched copies kept")
}

// A failing usage measurement or a missing guard disables the pass.
func TestEvictForSpaceDisabled(t *testing.T) {
	f := newSpaceFixture(t, map[string]time.Duration{"bb0000-old": 3 * time.Hour})
	asked := 0
	EvictionGuard = func(id string) (Decision, func()) {
		asked++
		return GuardEvict, func() {}
	}
	diskUsage = func(string) (int, error) { return 0, errors.New("statfs failed") }
	cr := &CacheCleanup{ttl: time.Hour, high: 95, low: 90}
	cr.evictForSpace()
	diskUsage = func(string) (int, error) { return 100, nil }
	(&CacheCleanup{ttl: time.Hour, high: 0, low: 90}).evictForSpace()
	assert.Equal(t, 0, asked)
	EvictionGuard = nil
	cr.evictForSpace()
	assert.Equal(t, 1, f.files())
}

func TestInitCacheReaperWatermarks(t *testing.T) {
	newSpaceFixture(t, nil)
	prevTTL, prevHigh, prevLow, prevWait, prevReaper := conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT, CacheReaper
	t.Cleanup(func() {
		conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT, CacheReaper = prevTTL, prevHigh, prevLow, prevWait, prevReaper
	})
	conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT = "24H", 95, 90, 60

	diskUsage = func(string) (int, error) { return 50, nil }
	InitCacheReaper()
	if assert.NotNil(t, CacheReaper) {
		assert.Equal(t, 95, CacheReaper.high)
		assert.Equal(t, 90, CacheReaper.low)
		assert.Equal(t, time.Hour, CacheReaper.interval)
	}

	// usage not available on the platform: eviction for space disabled
	diskUsage = func(string) (int, error) { return 0, errDiskUsageUnsupported }
	InitCacheReaper()
	if assert.NotNil(t, CacheReaper) {
		assert.Equal(t, 0, CacheReaper.high)
	}
}

// statfs failing at startup (e.g. cache_path not created yet) leaves the
// eviction for space on: the next pass measures again and evicts.
func TestInitCacheReaperUsageErrorKeepsSpacePass(t *testing.T) {
	f := newSpaceFixture(t, map[string]time.Duration{"bb0000-old": 3 * time.Hour})
	prevTTL, prevHigh, prevLow, prevWait, prevReaper := conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT, CacheReaper
	t.Cleanup(func() {
		conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT, CacheReaper = prevTTL, prevHigh, prevLow, prevWait, prevReaper
	})
	conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.EXPIRE_WAIT = "24H", 95, 90, 60
	EvictionGuard = func(id string) (Decision, func()) { return GuardEvict, func() {} }

	diskUsage = func(string) (int, error) { return 0, os.ErrNotExist }
	InitCacheReaper()
	if !assert.NotNil(t, CacheReaper) {
		return
	}
	assert.Equal(t, 95, CacheReaper.high, "space pass not disabled")
	CacheReaper.evictForSpace() // still failing: nothing evicted
	assert.Equal(t, 1, f.files())

	usage := 99
	diskUsage = func(string) (int, error) { u := usage; usage = 80; return u, nil }
	CacheReaper.evictForSpace()
	assert.Equal(t, 0, f.files(), "evicted once usage is measurable")
}

func TestReaperInterval(t *testing.T) {
	assert.Equal(t, time.Hour, reaperInterval(24*time.Hour, 60), "capped at EXPIRE_WAIT")
	assert.Equal(t, 6*time.Hour, reaperInterval(24*time.Hour, 0), "TTL/4 without EXPIRE_WAIT")
	assert.Equal(t, 15*time.Minute, reaperInterval(time.Hour, 60), "TTL/4 below EXPIRE_WAIT")
	assert.Equal(t, time.Minute, reaperInterval(2*time.Minute, 60), "at least a minute")
}

func TestUsagePercent(t *testing.T) {
	assert.Equal(t, 0, usagePercent(0, 0, 0))
	assert.Equal(t, 0, usagePercent(1000, 1000, 1000))
	assert.Equal(t, 50, usagePercent(1000, 500, 500))
	// df rounds up: 1 of 1000 blocks used is 1%
	assert.Equal(t, 1, usagePercent(1000, 999, 999))
	// reserved blocks: used 900 + available 50 → ceil(94.7)
	assert.Equal(t, 95, usagePercent(1000, 100, 50))
	// no blocks available to unprivileged users: full
	assert.Equal(t, 100, usagePercent(1000, 50, 0))
	assert.Equal(t, 0, usagePercent(1000, 1001, 1000), "bfree above blocks is clamped: nothing used, no underflow")
}
