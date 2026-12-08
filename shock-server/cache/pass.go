package cache

import (
	"fmt"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/logger"
)

// References reads, once per reaper pass and before the first EvictionGuard
// call of the pass, which nodes refer to the data files of ids (the CacheMap
// at the start of the pass); the node package installs it (node.InitReaper).
// end discards what was read and is called when the pass is over. With an
// error nothing is evicted in that pass. Without References the guard alone
// decides.
var References func(ids []string) (end func(), err error)

// refFailBudget is how much time the failed database calls of the
// EvictionGuard (node lookups and reference checks, see RefFailed) may take in
// one reaper pass, in total, before the pass stops evicting: the guard holds
// the node lock during these calls, so the time lost to failures is limited,
// not their number. A query timeout costs its whole duration, a failure tied
// to one node (e.g. a decode error) costs about nothing and does not stop the
// pass. Successes do not reset the sum.
const refFailBudget = 2 * time.Minute

// errorf logs the end of the evictions of a pass, the eviction for space it
// skips because of that and a pass without a usage measurement; infof logs
// the passes skipped for snapshotRetry. Replaced in tests.
var (
	errorf = logger.Errorf
	infof  = logger.Infof
)

// snapshotRetry is how long, below the high watermark, no reference snapshot
// is taken after a pass that took one and evicted nothing; shortened in tests.
var snapshotRetry = time.Hour

// idleSnapshot is the end of the last pass if it took a reference snapshot
// and evicted nothing (zero otherwise); idleLogged is whether a pass skipped
// because of it was logged. Only the reaper goroutine uses them.
var (
	idleSnapshot time.Time
	idleLogged   bool
)

// pass is the state of the current reaper pass (cleanExpiredCache, then
// evictForSpace); BeginPass resets it.
var pass struct {
	sync.Mutex
	failures int           // failed guard calls in this pass
	failed   time.Duration // the time they took, in total
	evicted  int           // copies evicted in this pass
	stopped  bool          // no more evictions in this pass
	why      string        // why they were stopped
}

// BeginPass starts a reaper pass: evictions are allowed again and the time of
// failed guard calls starts at zero.
func BeginPass() {
	pass.Lock()
	defer pass.Unlock()
	pass.failures, pass.failed, pass.evicted, pass.stopped, pass.why = 0, 0, 0, false, ""
}

// Stopped reports whether the evictions of the current pass were ended (see
// RefFailed); cleanExpiredCache and evictForSpace stop when it is true.
func Stopped() bool {
	pass.Lock()
	defer pass.Unlock()
	return pass.stopped
}

// stopReason is why the evictions of the current pass were stopped ("" if
// they were not).
func stopReason() string {
	pass.Lock()
	defer pass.Unlock()
	return pass.why
}

// RefFailed records a failed database call of the EvictionGuard (a node
// lookup or a reference check) that took took, measured on the monotonic
// clock (time.Since). Once the failed calls of the pass took refFailBudget in
// total, the pass stops evicting (logged once).
func RefFailed(took time.Duration, err error) {
	pass.Lock()
	defer pass.Unlock()
	pass.failures++
	pass.failed += took
	if pass.failed >= refFailBudget && !pass.stopped {
		pass.stopped = true
		pass.why = fmt.Sprintf("%d failed node lookups or reference checks took %s in this pass (budget %s; last: %s)", pass.failures, pass.failed, refFailBudget, err.Error())
		errorf("(CacheReaper) %s; no more cached copies are evicted in this pass", pass.why)
	}
}

// noteEvicted counts a copy evicted in the current pass.
func noteEvicted() {
	pass.Lock()
	defer pass.Unlock()
	pass.evicted++
}

// evictedInPass is the number of copies evicted in the current pass.
func evictedInPass() int {
	pass.Lock()
	defer pass.Unlock()
	return pass.evicted
}

// IDs returns the ids in the CacheMap, in no particular order.
func IDs() []string {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	ids := make([]string, 0, len(CacheMap))
	for id := range CacheMap {
		ids = append(ids, id)
	}
	return ids
}
