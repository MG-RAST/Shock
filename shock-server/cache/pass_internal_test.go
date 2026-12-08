package cache

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// passFixture is a spaceFixture whose error log is recorded, with the pass
// state reset and References restored afterwards.
func passFixture(t *testing.T, ages map[string]time.Duration) (f *spaceFixture, logs *[]string) {
	t.Helper()
	f = newSpaceFixture(t, ages)
	prevErrorf, prevRefs, prevRetry := errorf, References, snapshotRetry
	logs = &[]string{}
	errorf = func(format string, a ...interface{}) { *logs = append(*logs, fmt.Sprintf(format, a...)) }
	idleSnapshot, idleLogged = time.Time{}, false
	t.Cleanup(func() {
		errorf, References, snapshotRetry = prevErrorf, prevRefs, prevRetry
		idleSnapshot, idleLogged = time.Time{}, false
		BeginPass()
	})
	BeginPass()
	return
}

// failingGuard fails the check of the ids in costs (charging the cost to the
// pass, as the node package's guard does) and evicts every other id.
func failingGuard(asked *[]string, costs map[string]time.Duration) func(string) (Decision, func()) {
	return func(id string) (Decision, func()) {
		*asked = append(*asked, id)
		if c, ok := costs[id]; ok {
			RefFailed(c, errors.New("i/o timeout"))
			return GuardSkip, nil
		}
		return GuardEvict, func() {}
	}
}

// The failed guard calls of a pass end its evictions once they took
// refFailBudget in total; fast failures and successes in between do not
// reset the sum; the stop is logged once and BeginPass starts again.
func TestRefFailBudgetStopsExpiredLoop(t *testing.T) {
	h := time.Hour
	f, logs := passFixture(t, map[string]time.Duration{
		"cc0000-fail1": 9 * h, "cc0000-ok1": 8 * h, "cc0000-fast": 7 * h,
		"cc0000-fail2": 6 * h, "cc0000-fail3": 5 * h, "cc0000-ok2": 4 * h, "cc0000-ok3": 3 * h,
	})
	var asked []string
	EvictionGuard = failingGuard(&asked, map[string]time.Duration{
		"cc0000-fail1": 50 * time.Second, "cc0000-fast": 0, "cc0000-fail2": 50 * time.Second, "cc0000-fail3": 20 * time.Second,
	})
	// the expired loop has no order: run it entry by entry, oldest first
	cr := &CacheCleanup{ttl: time.Hour}
	for _, id := range []string{"cc0000-fail1", "cc0000-ok1", "cc0000-fast", "cc0000-fail2"} {
		assert.False(t, Stopped(), id)
		only(t, id, cr.cleanExpiredCache)
	}
	assert.False(t, Stopped(), "100 s of failures")
	only(t, "cc0000-fail3", cr.cleanExpiredCache)
	assert.True(t, Stopped(), "120 s of failures")
	assert.Equal(t, []string{"cc0000-fail1", "cc0000-ok1", "cc0000-fast", "cc0000-fail2", "cc0000-fail3"}, asked)
	if assert.Len(t, *logs, 1) {
		assert.Contains(t, (*logs)[0], "4 failed node lookups or reference checks took 2m0s in this pass (budget 2m0s; last: i/o timeout)")
	}
	// the rest of the pass tries nothing
	cr.cleanExpiredCache()
	assert.Len(t, asked, 5, "nothing tried after the stop")
	assert.False(t, f.cached("cc0000-ok1"))
	for _, id := range []string{"cc0000-ok2", "cc0000-ok3", "cc0000-fail1"} {
		assert.True(t, f.cached(id), id)
	}
	assert.Len(t, *logs, 1, "the stop is logged once")

	BeginPass()
	assert.False(t, Stopped())
	assert.Equal(t, "", stopReason())
	EvictionGuard = failingGuard(&asked, map[string]time.Duration{"cc0000-fail1": 50 * time.Second})
	cr.cleanExpiredCache()
	assert.False(t, f.cached("cc0000-ok2") || f.cached("cc0000-ok3"), "the next pass evicts again")
}

// only runs fn with every CacheMap entry but id set aside, then puts them back.
func only(t *testing.T, id string, fn func()) {
	t.Helper()
	rest := map[string]*Item{}
	CacheMapLock.Lock()
	for k, v := range CacheMap {
		if k != id {
			rest[k] = v
			delete(CacheMap, k)
		}
	}
	CacheMapLock.Unlock()
	fn()
	CacheMapLock.Lock()
	for k, v := range rest {
		CacheMap[k] = v
	}
	CacheMapLock.Unlock()
}

// evictForSpace stops when the failed checks used up the budget; later in
// that pass it evicts nothing and says why if the disk is at or above the
// high watermark; a new pass evicts again.
func TestEvictForSpaceStopsOnFailedChecks(t *testing.T) {
	h := time.Hour
	f, logs := passFixture(t, map[string]time.Duration{
		"dd0000-a": 9 * h, "dd0000-b": 8 * h, "dd0000-c": 7 * h, "dd0000-d": 6 * h, "dd0000-e": 5 * h,
	})
	diskUsage = func(string) (int, error) { return 100, nil }
	var asked []string
	fail := 45 * time.Second
	EvictionGuard = failingGuard(&asked, map[string]time.Duration{"dd0000-a": fail, "dd0000-b": fail, "dd0000-c": fail})
	cr := &CacheCleanup{ttl: 1000 * h, high: 90, low: 10}
	cr.evictForSpace()
	assert.True(t, Stopped())
	assert.Equal(t, []string{"dd0000-a", "dd0000-b", "dd0000-c"}, asked, "nothing tried after the stop")
	assert.Equal(t, 5, f.files())
	if assert.Len(t, *logs, 1) {
		assert.Contains(t, (*logs)[0], "took 2m15s")
	}

	cr.evictForSpace()
	assert.Len(t, asked, 3)
	if assert.Len(t, *logs, 2) {
		assert.Contains(t, (*logs)[1], "at 100% (high watermark 90%), but eviction for space is skipped in this pass")
		assert.Contains(t, (*logs)[1], "took 2m15s")
	}
	cr.high = 101 // below the high watermark there is nothing to skip
	cr.evictForSpace()
	assert.Len(t, *logs, 2)

	// a new pass: one failure (45 s) does not stop it, the others are evicted
	cr.high = 90
	EvictionGuard = failingGuard(&asked, map[string]time.Duration{"dd0000-a": fail})
	BeginPass()
	cr.evictForSpace()
	assert.False(t, Stopped())
	assert.Equal(t, 1, f.files(), "a new pass evicts again")
	assert.True(t, f.cached("dd0000-a"))
}

// A pass reads the references only if it has work (an expired entry, or the
// cache filesystem at or above the high watermark), before the first guard
// call, with the ids of the CacheMap, and ends them afterwards. If reading
// fails, the pass evicts nothing, neither expired copies nor for space, calls
// no guard and logs once.
func TestPassReadsReferencesOnlyWithWork(t *testing.T) {
	h := time.Hour
	f, logs := passFixture(t, map[string]time.Duration{"ee0000-a": 2 * h, "ee0000-b": 3 * h})
	usage := 50
	diskUsage = func(string) (int, error) { return usage, nil }
	var events []string
	EvictionGuard = func(id string) (Decision, func()) {
		events = append(events, "guard "+id)
		return GuardSkip, nil
	}
	var readErr error
	References = func(ids []string) (func(), error) {
		events = append(events, fmt.Sprintf("references %d", len(ids)))
		if readErr != nil {
			return nil, readErr
		}
		return func() { events = append(events, "end") }, nil
	}
	cr := &CacheCleanup{ttl: 10 * h, high: 90, low: 80}

	cr.pass() // nothing expired, 50%
	assert.Empty(t, events, "no work, no references read")

	usage = 95 // eviction for space has work
	cr.pass()
	assert.Equal(t, "references 2", events[0])
	assert.Equal(t, "end", events[len(events)-1])
	assert.Len(t, events, 4, "references, both guards, end")

	usage, cr.ttl = 50, time.Hour // both expired
	events = nil
	snapshotRetry = 0 // the pass above evicted nothing
	cr.pass()
	assert.Equal(t, "references 2", events[0])
	assert.Equal(t, "end", events[len(events)-1])

	usage = 100
	readErr = errors.New("operation exceeded time limit")
	events = nil
	cr.pass()
	assert.Equal(t, []string{"references 2"}, events, "no guard call, nothing to end")
	assert.Equal(t, 2, f.files())
	if assert.Len(t, *logs, 1) {
		assert.Contains(t, (*logs)[0], "operation exceeded time limit")
		assert.Contains(t, (*logs)[0], "no cached copy is evicted in this pass")
	}

	// without a guard there is no pass at all
	EvictionGuard = nil
	events = nil
	cr.pass()
	assert.Empty(t, events)
	assert.False(t, strings.Contains(strings.Join(*logs, "\n"), "guard"))
}

// Below the high watermark, a pass that read the references and evicted
// nothing is not repeated for snapshotRetry (logged once); at or above the
// high watermark the references are always read, and a pass that evicted
// something is followed by a normal one.
func TestPassSkipsSnapshotAfterIdlePass(t *testing.T) {
	h := time.Hour
	f, _ := passFixture(t, map[string]time.Duration{"ff0000-a": 2 * h, "ff0000-b": 3 * h})
	usage := 50
	diskUsage = func(string) (int, error) { return usage, nil }
	prevInfof := infof
	var infos []string
	infof = func(format string, a ...interface{}) { infos = append(infos, fmt.Sprintf(format, a...)) }
	t.Cleanup(func() { infof = prevInfof })
	decision := GuardSkip
	EvictionGuard = func(id string) (Decision, func()) { return decision, func() {} }
	snapshots := 0
	References = func(ids []string) (func(), error) { snapshots++; return func() {}, nil }
	cr := &CacheCleanup{ttl: time.Hour, high: 90, low: 80}

	cr.pass() // both expired, the guard keeps them
	assert.Equal(t, 1, snapshots)
	assert.Empty(t, infos)
	cr.pass()
	cr.pass()
	assert.Equal(t, 1, snapshots, "no snapshot within snapshotRetry of an idle pass")
	if assert.Len(t, infos, 1, "logged once") {
		assert.Contains(t, infos[0], "evicted nothing")
	}

	usage = 95 // at or above the high watermark the snapshot is always taken
	cr.pass()
	cr.pass()
	assert.Equal(t, 3, snapshots)

	usage = 50
	cr.pass()
	assert.Equal(t, 3, snapshots)
	snapshotRetry = 0 // the time has passed
	cr.pass()
	assert.Equal(t, 4, snapshots)

	// a pass that evicts is not idle
	only(t, "ff0000-a", func() {
		decision = GuardEvict
		cr.pass()
		decision = GuardSkip
	})
	snapshotRetry = h
	assert.Equal(t, 5, snapshots)
	assert.False(t, f.cached("ff0000-a"))
	cr.pass()
	assert.Equal(t, 6, snapshots, "the pass after an eviction reads the references")
	cr.pass()
	assert.Equal(t, 6, snapshots)
	assert.True(t, f.cached("ff0000-b"))
}

// A failed usage measurement is logged on every pass, once, with or without
// an expired entry.
func TestPassLogsFailedUsageMeasurement(t *testing.T) {
	h := time.Hour
	_, logs := passFixture(t, map[string]time.Duration{"ab0000-a": 2 * h})
	diskUsage = func(string) (int, error) { return 0, errors.New("statfs failed") }
	EvictionGuard = func(id string) (Decision, func()) { return GuardSkip, nil }
	cr := &CacheCleanup{ttl: 10 * h, high: 90, low: 80}
	cr.pass()
	cr.pass()
	if assert.Len(t, *logs, 2, "nothing expired: one line per pass") {
		assert.Contains(t, (*logs)[1], "cannot measure the usage")
		assert.Contains(t, (*logs)[1], "statfs failed")
	}
	cr.high = 0 // eviction for space disabled: nothing is measured
	cr.pass()
	assert.Len(t, *logs, 2)
}
