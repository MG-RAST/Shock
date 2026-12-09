package cache

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

var (
	CacheReaper *CacheCleanup
	// TTLRegex matches a cache TTL: a number with unit M, H or D, or a plain
	// number of hours (the format of cache_ttl in older configurations).
	TTLRegex = conf.TTLRegex

	// EvictionGuard decides what the reaper does with the expired cache entry
	// of node id; the node package installs it (node.InitReaper). With GuardEvict
	// the node is reserved for the eviction until release is called; with
	// GuardSkip and GuardDrop release is nil. Without a guard the reaper evicts nothing.
	EvictionGuard func(id string) (d Decision, release func())

	// diskUsage returns the usage of the filesystem holding path in percent
	// (see usagePercent); replaced in tests.
	diskUsage = DiskUsage
)

// SpaceMinAge is the minimum time since the last access (or, without one,
// since the copy was written) before a cached copy may be evicted for space.
// Copies used within it stay even above the high watermark, so that a cache
// filesystem kept full by other data does not evict and download the same
// copies over and over.
const SpaceMinAge = time.Hour

// Decision is the answer of the EvictionGuard.
type Decision int

const (
	// GuardSkip keeps the entry for the next pass (node busy, transient error,
	// or not evictable for now).
	GuardSkip Decision = iota
	// GuardDrop removes the entry from the CacheMap and deletes nothing: the node
	// is gone (orphan) or its cache dir is pinned.
	GuardDrop
	// GuardEvict evicts the copy (cache.Evict); the node is reserved.
	GuardEvict
)

// CacheCleanup handles periodic cleanup of expired cache items and, when the
// cache filesystem is at or above the high watermark (percent), evicts least
// recently used copies until usage is below the low watermark. high <= 0
// disables the eviction for space.
type CacheCleanup struct {
	ttl       time.Duration
	high, low int
	interval  time.Duration
}

// InitCacheReaper initializes the cache reaper if TTL is configured
func InitCacheReaper() {
	if conf.PATH_CACHE == "" {
		logger.Info("(InitCacheReaper) Cache path not configured, reaper disabled")
		return
	}

	if conf.CACHE_TTL == "" {
		logger.Info("(InitCacheReaper) Cache TTL not configured, reaper disabled")
		return
	}

	ttl := ParseTTL(conf.CACHE_TTL)
	if ttl == 0 {
		logger.Errorf("(InitCacheReaper) Invalid CACHE_TTL format: %s (expected format: 24H, 7D, 30M or hours, e.g. 1)", conf.CACHE_TTL)
		return
	}

	cr := &CacheCleanup{
		ttl:      ttl,
		high:     conf.CACHE_HIGH_WATERMARK,
		low:      conf.CACHE_LOW_WATERMARK,
		interval: reaperInterval(ttl, conf.EXPIRE_WAIT),
	}
	// Usage is measured again on every pass; only a platform without statfs
	// disables the eviction for space. Other errors (e.g. cache_path not
	// created yet at the first start) are logged here and on each pass.
	if pct, err := diskUsage(conf.PATH_CACHE); errors.Is(err, errDiskUsageUnsupported) {
		logger.Infof("(InitCacheReaper) eviction for space disabled: %s", err.Error())
		cr.high = 0
	} else if err != nil {
		logger.Errorf("(InitCacheReaper) cannot measure the usage of %s now, retrying on every reaper pass: %s", conf.PATH_CACHE, err.Error())
	} else {
		logger.Infof("(InitCacheReaper) cache filesystem of %s at %d%% (high watermark %d%%, low %d%%)", conf.PATH_CACHE, pct, cr.high, cr.low)
	}
	CacheReaper = cr

	logger.Infof("(InitCacheReaper) CacheReaper initialized with TTL: %s, interval: %s", ttl, cr.interval)
}

// reaperInterval returns the time between two reaper passes: TTL/4, but at
// most expireWait minutes (when positive) so that the space check runs at
// least that often, and at least a minute.
func reaperInterval(ttl time.Duration, expireWait int) time.Duration {
	wait := ttl / 4
	if max := time.Duration(expireWait) * time.Minute; max > 0 && wait > max {
		wait = max
	}
	if wait < time.Minute {
		wait = time.Minute
	}
	return wait
}

// Handle runs the cache cleanup loop
func (cr *CacheCleanup) Handle() {
	for {
		time.Sleep(cr.interval)
		cr.pass()
	}
}

// pass is one reaper pass: the expired copies, then the eviction for space.
// Only if it has work (an expired entry, or the cache filesystem at or above
// the high watermark) are the references to the cached data files read, once
// (References, for the ids in the CacheMap now), before any node is locked;
// every EvictionGuard call of the pass uses them. If that fails the pass
// evicts nothing (one error line). The pass also stops evicting when its
// failed guard calls used up refFailBudget (see Stopped).
func (cr *CacheCleanup) pass() {
	BeginPass()
	if EvictionGuard == nil || !cr.hasWork(time.Now()) {
		return
	}
	if References != nil {
		end, err := References(IDs())
		if err != nil {
			errorf("(CacheReaper) cannot read which nodes refer to the cached data files (reference snapshot): %s; no cached copy is evicted in this pass", err.Error())
			return
		}
		defer end()
		defer func() {
			idleSnapshot, idleLogged = time.Time{}, false
			if evictedInPass() == 0 {
				idleSnapshot = time.Now()
			}
		}()
	}
	cr.cleanExpiredCache()
	cr.evictForSpace()
}

// hasWork reports whether a pass has anything to try: the cache filesystem at
// or above the high watermark, or an expired CacheMap entry. A failed
// measurement is logged here when the pass ends here (otherwise by
// evictForSpace, which then evicts nothing). Below the high watermark, expired
// entries are no work for snapshotRetry after a pass that read the references
// and evicted nothing: an entry the guard never lets go (no md5, no stored
// remote location) stays expired for good.
func (cr *CacheCleanup) hasWork(now time.Time) bool {
	var usageErr error
	if cr.high > 0 {
		pct, err := diskUsage(conf.PATH_CACHE)
		if err == nil && pct >= cr.high {
			return true
		}
		usageErr = err
	}
	work := false
	for _, uuid := range IDs() {
		if cr.expired(uuid, now) {
			work = true
			break
		}
	}
	if work && References != nil && !idleSnapshot.IsZero() && now.Sub(idleSnapshot) < snapshotRetry {
		if !idleLogged {
			idleLogged = true
			infof("(CacheReaper) the last pass read the references and evicted nothing: expired cached copies are not tried again before %s (or the high watermark)", idleSnapshot.Add(snapshotRetry).Format(time.RFC3339))
		}
		work = false
	}
	if !work && usageErr != nil {
		errorf("(CacheReaper) cannot measure the usage of %s: %s", conf.PATH_CACHE, usageErr.Error())
	}
	return work
}

// expired reports whether the CacheMap entry of uuid exists and has not been
// accessed (or, without an access time, created) within the TTL.
func (cr *CacheCleanup) expired(uuid string, now time.Time) bool {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	item, ok := CacheMap[uuid]
	if !ok {
		return false
	}
	itemTime := item.Access
	if itemTime.IsZero() {
		itemTime = item.CreatedOn
	}
	return now.Sub(itemTime) > cr.ttl
}

// cleanExpiredCache removes cache items older than TTL
func (cr *CacheCleanup) cleanExpiredCache() {
	if EvictionGuard == nil {
		return
	}

	now := time.Now()
	candidates := []string{}
	CacheMapLock.RLock()
	for uuid := range CacheMap {
		candidates = append(candidates, uuid)
	}
	CacheMapLock.RUnlock()

	removed := 0
	for _, uuid := range candidates {
		if Stopped() {
			break
		}
		if !cr.expired(uuid, now) {
			continue
		}
		d, release := EvictionGuard(uuid)
		switch d {
		case GuardDrop:
			logger.Debug(2, "(CacheReaper) dropping %s from the cache map (orphan or pinned)", uuid)
			Forget(uuid)
		case GuardEvict:
			// a read may have touched the entry while the guard checked the node
			if cr.expired(uuid, time.Now()) {
				evicted, err := Evict(uuid)
				if err != nil {
					logger.Errorf("(CacheReaper) Failed to evict expired item %s: %s", uuid, err.Error())
				} else if evicted {
					removed++
					noteEvicted()
				}
			}
			release()
		default:
			logger.Debug(2, "(CacheReaper) keeping expired item %s for now (node busy or not evictable now)", uuid)
		}
	}

	if removed > 0 {
		logger.Infof("(CacheReaper) Cleaned up %d expired cache items", removed)
	}
}

// lastUse returns the time of the last access of the CacheMap entry of uuid
// (the creation time without one) and whether the entry exists.
func lastUse(uuid string) (t time.Time, size int64, ok bool) {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	item, ok := CacheMap[uuid]
	if !ok {
		return
	}
	t = item.Access
	if t.IsZero() {
		t = item.CreatedOn
	}
	return t, item.Size, true
}

// evictForSpace evicts cached copies, least recently used first, while the
// cache filesystem is at or above the high watermark, until usage is below
// the low watermark. The TTL does not apply, every other rule of the
// EvictionGuard does, and copies used within SpaceMinAge are kept. Each
// CacheMap entry is tried at most once per pass; usage is measured again
// after every eviction.
func (cr *CacheCleanup) evictForSpace() {
	if cr.high <= 0 || EvictionGuard == nil {
		return
	}
	before, err := diskUsage(conf.PATH_CACHE)
	if err != nil {
		logger.Errorf("(CacheReaper) cannot measure the usage of %s: %s", conf.PATH_CACHE, err.Error())
		return
	}
	if before < cr.high {
		return
	}
	if why := stopReason(); why != "" {
		errorf("(CacheReaper) cache filesystem of %s at %d%% (high watermark %d%%), but eviction for space is skipped in this pass: %s", conf.PATH_CACHE, before, cr.high, why)
		return
	}

	type candidate struct {
		uuid string
		used time.Time
	}
	CacheMapLock.RLock()
	candidates := make([]candidate, 0, len(CacheMap))
	for uuid, item := range CacheMap {
		used := item.Access
		if used.IsZero() {
			used = item.CreatedOn
		}
		candidates = append(candidates, candidate{uuid, used})
	}
	CacheMapLock.RUnlock()
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].used.Before(candidates[j].used) })

	pct := before
	evicted, freed := 0, int64(0)
	skips := map[string]int{}
	for i, c := range candidates {
		if pct < cr.low {
			break
		}
		if Stopped() {
			skips["pass stopped"] += len(candidates) - i
			break
		}
		used, size, ok := lastUse(c.uuid)
		if !ok {
			skips["gone"]++
			continue
		}
		if time.Since(used) < SpaceMinAge {
			skips["recently used"]++
			continue
		}
		d, release := EvictionGuard(c.uuid)
		switch d {
		case GuardDrop:
			skips["orphan or pinned"]++
			Forget(c.uuid)
			continue
		case GuardEvict:
		default:
			skips["busy or not evictable now"]++
			continue
		}
		// a read may have touched the entry while the guard checked the node
		if used, _, ok = lastUse(c.uuid); ok && time.Since(used) < SpaceMinAge {
			skips["recently used"]++
			release()
			continue
		}
		done, eerr := Evict(c.uuid)
		release()
		if eerr != nil {
			logger.Errorf("(CacheReaper) Failed to evict %s for space: %s", c.uuid, eerr.Error())
			skips["error"]++
			continue
		}
		if !done {
			skips["not a cached copy"]++
			continue
		}
		evicted++
		noteEvicted()
		freed += size
		// pct keeps the last good measurement for the summary below
		cur, merr := diskUsage(conf.PATH_CACHE)
		if merr != nil {
			err = merr
			logger.Errorf("(CacheReaper) cannot measure the usage of %s: %s", conf.PATH_CACHE, err.Error())
			break
		}
		pct = cur
	}
	logger.Infof("(CacheReaper) cache filesystem at %d%% (high watermark %d%%): evicted %d cached copies (%d bytes), usage now %d%%, skipped %s", before, cr.high, evicted, freed, pct, formatSkips(skips))
	if err == nil && pct >= cr.low && !Stopped() {
		logger.Warningf("(CacheReaper) cache filesystem of %s still at %d%% (low watermark %d%%) with no evictable cached copy left", conf.PATH_CACHE, pct, cr.low)
	}
}

// formatSkips formats the skip counts by reason in a stable order.
func formatSkips(skips map[string]int) string {
	if len(skips) == 0 {
		return "none"
	}
	reasons := make([]string, 0, len(skips))
	for r := range skips {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	out := ""
	for i, r := range reasons {
		if i > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%s: %d", r, skips[r])
	}
	return out
}

// ParseTTL parses a TTL string like "24H", "7D", "30M" into a time.Duration;
// a plain number ("1") means hours (see conf.ParseTTL).
func ParseTTL(ttlStr string) time.Duration {
	return conf.ParseTTL(ttlStr)
}
