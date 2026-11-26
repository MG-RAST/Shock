package cache

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// the failed calls of a pass end it once they took refFailBudget in total; only the time of the
// failed call counts (not the successful lookup before a failed check, not successful calls), and
// successes in between do not reset the sum
func TestRefFailBudgetStopsPass(t *testing.T) {
	e := setup(t)
	ids := e.cached(5, 5, 5, 5, 5, 5)
	s3 := []string{"anls3_mgrast"}
	timeout, fast := errors.New("i/o timeout"), errors.New("decode error")
	// failed time: 50 s, evicted, 50 s (a fast failure), kept, 100 s, 120 s: stop
	e.nodes[ids[0]] = fakeNode{found: true, locations: s3, refErr: timeout, cost: 50 * time.Second}
	e.nodes[ids[1]] = fakeNode{found: true, locations: s3, cost: 50 * time.Second}
	e.nodes[ids[2]] = fakeNode{found: true, locations: s3, refErr: fast}
	e.nodes[ids[3]] = fakeNode{found: true, locations: s3, referenced: true, cost: 50 * time.Second}
	e.nodes[ids[4]] = fakeNode{found: true, locations: s3, refErr: timeout, cost: 50 * time.Second}
	e.nodes[ids[5]] = fakeNode{err: timeout, cost: 20 * time.Second}

	for i, id := range ids {
		evicted, reason, err := remove(id, MinEvictAge)
		switch i {
		case 1:
			if !evicted || err != nil {
				t.Fatalf("%s: evicted %v, %s, %v", id, evicted, reason, err)
			}
		case 3:
			if evicted || reason != skipReferenced || err != nil {
				t.Fatalf("%s: evicted %v, %s, %v", id, evicted, reason, err)
			}
		default:
			if evicted || reason != skipError || err == nil {
				t.Fatalf("%s: evicted %v, reason %q, err %v; want the copy kept as an error", id, evicted, reason, err)
			}
		}
		if Stopped() != (i == 5) {
			t.Fatalf("after %s (check %d): stopped %v", id, i+1, Stopped())
		}
	}
	for i, id := range ids {
		e.want(filepath.Join(e.cacheDir(id), id+".data"), i != 1)
	}
	if len(e.errs) != 1 || !strings.Contains(e.errs[0], "4 failed node lookups or reference checks took 2m0s") || !strings.Contains(e.errs[0], "budget 2m0s") || !strings.Contains(e.errs[0], "i/o timeout") {
		t.Errorf("logged %q, want the stop once", e.errs)
	}
	// the next pass starts again
	BeginPass()
	if Stopped() || stopReason() != "" {
		t.Error("BeginPass did not reset the pass")
	}
}

// failures that cost (almost) nothing, e.g. tied to one node, never stop the pass; one call that
// runs into a timeout as long as the budget does at once
func TestFastFailuresDoNotStopPass(t *testing.T) {
	e := setup(t)
	ages := make([]float64, 30)
	for i := range ages {
		ages[i] = 5
	}
	ids := e.cached(ages...)
	for i, id := range ids {
		if i%2 == 0 {
			e.nodes[id] = fakeNode{err: errors.New("bad node"), cost: time.Second}
		} else {
			e.nodes[id] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, refErr: errors.New("not a node id"), cost: time.Second}
		}
	}
	for _, id := range ids[:29] {
		if evicted, reason, err := remove(id, MinEvictAge); evicted || reason != skipError || err == nil {
			t.Fatalf("%s: evicted %v, %s, %v", id, evicted, reason, err)
		}
	}
	if Stopped() || len(e.errs) != 0 {
		t.Fatalf("29 fast failures (29 s): stopped %v, logged %q", Stopped(), e.errs)
	}
	e.nodes[ids[29]] = fakeNode{err: errors.New("read tcp: i/o timeout"), cost: refFailBudget}
	remove(ids[29], MinEvictAge)
	if !Stopped() || len(e.errs) != 1 {
		t.Errorf("a timeout of the whole budget: stopped %v, logged %q", Stopped(), e.errs)
	}
}

// EvictForSpace stops when the failed checks used up the budget; later in that pass it evicts
// nothing and says once per call why, if the disk is at or above the high watermark
func TestEvictForSpaceStopsOnFailedChecks(t *testing.T) {
	e := setup(t)
	ids := e.cached(9, 8, 7, 6, 5) // LRU order
	fail := fakeNode{found: true, locations: []string{"anls3_mgrast"}, refErr: errors.New("i/o timeout"), cost: 45 * time.Second}
	for _, id := range ids[:3] {
		e.nodes[id] = fail
	}
	calls := e.fullDisk(50, 10, ids) // 100%
	lookups := countLookups()
	EvictForSpace(90, 10)
	if !Stopped() {
		t.Fatal("pass not stopped")
	}
	for i, id := range ids {
		e.want(filepath.Join(e.cacheDir(id), id+".data"), true)
		if want := map[bool]int{true: 1, false: 0}[i < 3]; lookups[id] != want {
			t.Errorf("%s looked up %d times, want %d", id, lookups[id], want)
		}
		if !inMap(id) {
			t.Errorf("%s dropped from the CacheMap", id)
		}
	}
	if len(e.errs) != 1 {
		t.Fatalf("logged %q, want the stop", e.errs)
	}
	// the rest of the pass: the same call measures, evicts nothing and logs why
	*calls = 0
	EvictForSpace(90, 10)
	if *calls != 1 || len(lookups) != 3 {
		t.Errorf("stopped pass: %d usage measurements, lookups %v", *calls, lookups)
	}
	if len(e.errs) != 2 || !strings.Contains(e.errs[1], "100% used (high watermark 90%), but eviction for space is skipped in this pass") || !strings.Contains(e.errs[1], "took 2m15s") {
		t.Errorf("logged %q, want the skip with its reason", e.errs)
	}
	// below the high watermark there is nothing to skip
	*calls = 0
	EvictForSpace(101, 10)
	if *calls != 1 || len(e.errs) != 2 {
		t.Errorf("below high: %d measurements, logged %q", *calls, e.errs)
	}
	// a new pass: fail, referenced, fail, evictable, fail. The successes do not reset the sum, the
	// third failure (135 s) stops the pass; the evictable copy before it is evicted
	e.nodes[ids[1]] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, referenced: true}
	e.nodes[ids[3]] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.nodes[ids[4]] = fail
	for id := range lookups {
		delete(lookups, id)
	}
	BeginPass()
	EvictForSpace(90, 10)
	if !Stopped() {
		t.Error("not stopped after 135 s of failed checks in the pass")
	}
	for i, id := range ids {
		e.want(filepath.Join(e.cacheDir(id), id+".data"), i != 3)
		if lookups[id] != 1 {
			t.Errorf("%s looked up %d times, want 1", id, lookups[id])
		}
	}
}

// AtHighWatermark: at or above high, or usage not measurable; never without cache_path or where
// eviction for space is disabled
func TestAtHighWatermark(t *testing.T) {
	setup(t)
	defer func() { diskUsage = DiskUsage }()
	for _, c := range []struct {
		pct  int
		err  error
		want bool
	}{
		{94, nil, false},
		{95, nil, true},
		{100, nil, true},
		{0, errors.New("statfs: permission denied"), true},
		{100, errDiskUsageUnsupported, false},
	} {
		diskUsage = func(path string) (int, error) {
			if path != conf.PATH_CACHE {
				t.Errorf("usage of %s measured", path)
			}
			return c.pct, c.err
		}
		if got := AtHighWatermark(95); got != c.want {
			t.Errorf("%d%%, %v: %v", c.pct, c.err, got)
		}
	}
	conf.PATH_CACHE = ""
	diskUsage = func(string) (int, error) { t.Error("measured without cache_path"); return 100, nil }
	if AtHighWatermark(95) {
		t.Error("work without cache_path")
	}
}
