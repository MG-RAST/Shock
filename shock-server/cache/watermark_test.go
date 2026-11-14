package cache

import (
	"errors"
	"fmt"
	"io/ioutil"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// wmID returns the i-th test node id
func wmID(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i) }

// fullDisk makes diskUsage report base + per percent for every listed id whose cache node dir exists
func (e *env) fullDisk(base, per int, ids []string) *int {
	calls := 0
	diskUsage = func(path string) (int, error) {
		calls++
		if path != conf.PATH_CACHE {
			e.t.Errorf("usage of %s measured", path)
		}
		pct := base
		for _, id := range ids {
			if e.exists(e.cacheDir(id)) {
				pct += per
			}
		}
		return pct, nil
	}
	e.t.Cleanup(func() { diskUsage = DiskUsage })
	return &calls
}

// countLookups counts LookupNode calls per id
func countLookups() map[string]int {
	n := map[string]int{}
	inner := LookupNode
	LookupNode = func(id string) (NodeInfo, error) {
		n[id]++
		return inner(id)
	}
	return n
}

// cached adds S3-backed cache copies, ages[i] hours since the last access of ids[i]
func (e *env) cached(ages ...float64) (ids []string) {
	for i, h := range ages {
		id := wmID(i + 1)
		e.nodes[id] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
		e.s3Copy(id)
		CacheMap[id] = &Item{UUID: id, Size: int64(100 + i), Access: time.Now().Add(-time.Duration(h * float64(time.Hour)))}
		ids = append(ids, id)
	}
	return
}

func TestEvictForSpaceBelowHigh(t *testing.T) {
	e := setup(t)
	ids := e.cached(5, 4)
	calls := e.fullDisk(74, 10, ids) // 94%
	lookups := countLookups()
	EvictForSpace(95, 90)
	if *calls != 1 || len(lookups) != 0 {
		t.Errorf("usage measured %d times, lookups %v", *calls, lookups)
	}
	for _, id := range ids {
		e.want(e.cacheDir(id), true)
	}
}

// oldest first, the cache_ttl does not apply, stop as soon as usage is below low
func TestEvictForSpaceLRUStopsBelowLow(t *testing.T) {
	e := setup(t)
	conf.CACHE_TTL = 24            // none of them is expired
	ids := e.cached(3, 6, 2, 5, 4) // LRU: ids[1], ids[3], ids[4], ids[0], ids[2]
	calls := e.fullDisk(50, 10, ids)
	lookups := countLookups()
	EvictForSpace(95, 80) // 100% -> 90 -> 80 -> 70
	for i, gone := range []bool{false, true, false, true, true} {
		e.want(e.cacheDir(ids[i]), !gone)
		e.want(filepath.Join(e.dataDir(ids[i]), ids[i]+".data"), !gone)
		e.want(filepath.Join(e.dataDir(ids[i]), ids[i]+".bson"), true)
		if inMap(ids[i]) == gone {
			t.Errorf("%s in the CacheMap: %v", ids[i], !gone)
		}
	}
	if *calls != 4 {
		t.Errorf("usage measured %d times, want 4 (before and after each eviction)", *calls)
	}
	if lookups[ids[0]] != 0 || lookups[ids[2]] != 0 {
		t.Errorf("entries after reaching low were looked at: %v", lookups)
	}
}

// cache copies used within MinEvictAge stay even on a full disk; they are not even looked up
func TestEvictForSpaceMinAge(t *testing.T) {
	e := setup(t)
	ids := e.cached(2, 0.5, 0.9)
	e.fullDisk(70, 10, ids)
	lookups := countLookups()
	EvictForSpace(95, 90)
	e.want(e.cacheDir(ids[0]), false)
	e.want(e.cacheDir(ids[1]), true)
	e.want(e.cacheDir(ids[2]), true)
	if lookups[ids[1]]+lookups[ids[2]] != 0 {
		t.Errorf("recent entries looked up: %v", lookups)
	}
	if !inMap(ids[1]) || !inMap(ids[2]) {
		t.Error("recent entries dropped from the CacheMap")
	}
	// a recent entry that becomes older than the floor is evicted by the next pass
	CacheMap[ids[1]].Access = time.Now().Add(-61 * time.Minute)
	EvictForSpace(90, 80) // 90% used now
	e.want(e.cacheDir(ids[1]), false)
	e.want(e.cacheDir(ids[2]), true)
}

// every guard of Remove applies; each entry is looked at once; the pass ends with usage still high
func TestEvictForSpaceGuards(t *testing.T) {
	e := setup(t)
	ids := e.cached(9, 8, 7, 6, 5, 4, 3) // in LRU order
	locked, transit, referenced, orphan, pinned, notFetch, good := ids[0], ids[1], ids[2], ids[3], ids[4], ids[5], ids[6]
	LockNode = func(id string) (func(), bool) { return func() {}, id != locked }
	LockTransit = func(id string) (func(), bool) { return func() {}, id != transit }
	e.nodes[referenced] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, referenced: true}
	delete(e.nodes, orphan)
	e.nodes[notFetch] = fakeNode{found: true, locations: []string{"britain"}}
	if _, err := Pin(pinned, "/elsewhere/x.data"); err != nil {
		t.Fatal(err)
	}
	e.fullDisk(30, 10, ids) // 100%
	lookups := countLookups()
	EvictForSpace(95, 50)
	for _, id := range ids {
		e.want(filepath.Join(e.cacheDir(id), id+".data"), id != good)
		e.want(filepath.Join(e.dataDir(id), id+".data"), id != good)
		if lookups[id] > 1 {
			t.Errorf("%s looked up %d times", id, lookups[id])
		}
	}
	if lookups[locked] != 0 {
		t.Error("locked node looked up")
	}
	// kept for a later pass: locked, in transit, referenced; forgotten: orphan, pinned, not refetchable
	for id, want := range map[string]bool{locked: true, transit: true, referenced: true, orphan: false, pinned: false, notFetch: false, good: false} {
		if inMap(id) != want {
			t.Errorf("%s in the CacheMap: %v, want %v", id, inMap(id), want)
		}
	}
	// the next pass looks only at what is left in the CacheMap
	lookups2 := countLookups()
	EvictForSpace(85, 50) // 90% used now
	if lookups2[transit] != 1 || lookups2[referenced] != 1 {
		t.Errorf("second pass lookups %v", lookups2)
	}
	for id := range lookups2 {
		if id != transit && id != referenced {
			t.Errorf("second pass looked up %s", id)
		}
	}
}

// only real files: nothing is deleted and the pass ends
func TestEvictForSpaceRealFilesOnly(t *testing.T) {
	e := setup(t)
	id := wmID(1)
	e.nodes[id] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	d := e.dataDir(id)
	e.write(filepath.Join(d, id+".data"), "real")
	e.write(filepath.Join(d, id+".bson"), "bson")
	e.write(filepath.Join(e.cacheDir(id), "idx", "x.idx"), "real index in the cache dir")
	CacheMap[id] = &Item{UUID: id, Access: time.Now().Add(-5 * time.Hour)}
	diskUsage = func(string) (int, error) { return 99, nil }
	defer func() { diskUsage = DiskUsage }()
	done := make(chan bool)
	go func() { EvictForSpace(95, 90); done <- true }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("EvictForSpace did not return")
	}
	e.want(filepath.Join(d, id+".data"), true)
	e.want(filepath.Join(d, id+".bson"), true)
	e.want(filepath.Join(e.cacheDir(id), "idx", "x.idx"), true)
}

func TestEvictForSpaceCannotMeasure(t *testing.T) {
	e := setup(t)
	ids := e.cached(5)
	defer func() { diskUsage = DiskUsage }()
	for _, err := range []error{errDiskUsageUnsupported, errors.New("statfs: permission denied")} {
		diskUsage = func(string) (int, error) { return 100, err }
		lookups := countLookups()
		EvictForSpace(95, 90)
		if len(lookups) != 0 {
			t.Errorf("%v: lookups %v", err, lookups)
		}
		e.want(e.cacheDir(ids[0]), true)
	}
	conf.PATH_CACHE = ""
	diskUsage = func(string) (int, error) { t.Error("measured without cache_path"); return 100, nil }
	EvictForSpace(95, 90)
}

func TestUsagePercent(t *testing.T) {
	for _, c := range []struct {
		blocks, bfree, bavail uint64
		want                  int
		err                   bool
	}{
		{100, 100, 95, 0, false},
		{100, 50, 45, 53, false},   // 50/(50+45) = 52.6 -> 53, as df
		{1000, 100, 50, 95, false}, // 900/950 = 94.7 -> 95
		{100, 5, 0, 100, false},    // only reserved blocks left
		{100, 0, 0, 100, false},
		{0, 0, 0, 0, true},
		{100, 101, 0, 0, true},
	} {
		got, err := usagePercent(c.blocks, c.bfree, c.bavail)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("usagePercent(%d, %d, %d) = %d, %v", c.blocks, c.bfree, c.bavail, got, err)
		}
	}
}

func TestStatfsUsage(t *testing.T) {
	st := syscall.Statfs_t{Bsize: 4096, Blocks: 1000, Bfree: 100, Bavail: 50}
	if got, err := statfsUsage(&st); got != 95 || err != nil {
		t.Errorf("statfsUsage = %d, %v", got, err)
	}
	dir, err := ioutil.TempDir("", "diskusage")
	if err != nil {
		t.Fatal(err)
	}
	if pct, err := DiskUsage(dir); err != nil || pct < 0 || pct > 100 {
		t.Errorf("DiskUsage(%s) = %d, %v", dir, pct, err)
	}
	if _, err := DiskUsage(filepath.Join(dir, "missing")); err == nil {
		t.Error("DiskUsage of a missing path succeeded")
	}
}

func TestLRU(t *testing.T) {
	setup(t)
	now := time.Now()
	CacheMap[wmID(1)] = &Item{Access: now.Add(-1 * time.Hour)}
	CacheMap[wmID(2)] = &Item{CreatedOn: now.Add(-3 * time.Hour)} // never accessed: by creation time
	CacheMap[wmID(3)] = &Item{Access: now.Add(-2 * time.Hour), CreatedOn: now.Add(-9 * time.Hour)}
	CacheMap[wmID(5)] = &Item{Access: now.Add(-1 * time.Hour)} // tie: by id
	CacheMap[wmID(4)] = &Item{}                                // zero both: first
	got := fmt.Sprint(LRU())
	want := fmt.Sprint([]string{wmID(4), wmID(2), wmID(3), wmID(1), wmID(5)})
	if got != want {
		t.Errorf("LRU %s, want %s", got, want)
	}
}
