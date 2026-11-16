package cache

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

// MinEvictAge is the minimum age floor of eviction for space: cache copies accessed within this
// time are never evicted because the filesystem is full, only by the cache_ttl expiry.
const MinEvictAge = time.Hour

// diskUsage returns the usage of the filesystem holding path in percent; replaced in tests
var diskUsage = DiskUsage

// unsupportedOnce logs once that the space check cannot run on this platform
var unsupportedOnce sync.Once

// errDiskUsageUnsupported is returned by DiskUsage on platforms without statfs
var errDiskUsageUnsupported = errors.New("disk usage not supported on this platform")

// usagePercent is the df "Use%" of a filesystem: used blocks over the blocks an unprivileged user
// could use (used + available), rounded up. It reaches 100 when unprivileged writes fail.
func usagePercent(blocks, bfree, bavail uint64) (pct int, err error) {
	if bfree > blocks {
		return 0, errors.New("statfs: more free blocks than blocks")
	}
	used := blocks - bfree
	total := used + bavail
	if total == 0 {
		return 0, errors.New("statfs: filesystem reports no blocks")
	}
	return int((used*100 + total - 1) / total), nil
}

// EvictForSpace evicts cache copies, least recently used first, while the filesystem of cache_path
// is at or above high percent used, until it is below low. Every guard of the cache_ttl eviction
// applies (references, pins, locks, transit, orphans, refetchability); cache_ttl itself is replaced
// by MinEvictAge. Each CacheMap entry is tried at most once per call.
func EvictForSpace(high int, low int) {
	if conf.PATH_CACHE == "" {
		return
	}
	pct, err := diskUsage(conf.PATH_CACHE)
	if err == errDiskUsageUnsupported {
		unsupportedOnce.Do(func() {
			logger.Infof("(Cache-->EvictForSpace) %s; eviction for space is disabled", err.Error())
		})
		return
	}
	if err != nil {
		logger.Errorf("(Cache-->EvictForSpace) cannot measure the usage of %s, no eviction for space this pass: %s", conf.PATH_CACHE, err.Error())
		return
	}
	if pct < high {
		return
	}
	start := pct
	logger.Infof("(Cache-->EvictForSpace) %s is %d%% used (high watermark %d%%), evicting least recently used cache copies down to below %d%%", conf.PATH_CACHE, pct, high, low)

	candidates := LRU()
	sizes := map[string]int64{}
	uses := map[string]time.Time{}
	CacheMapLock.RLock()
	for _, id := range candidates {
		if entry, ok := CacheMap[id]; ok {
			sizes[id] = entry.Size
			uses[id] = lastUse(entry)
		}
	}
	CacheMapLock.RUnlock()

	evicted := 0
	var bytes int64
	skips := map[string]int{}
	for i, id := range candidates {
		if pct < low {
			break
		}
		if time.Since(uses[id]) < MinEvictAge {
			// candidates are sorted by last use: the rest are at least as recent
			skips[skipRecent] += len(candidates) - i
			break
		}
		ok, reason, rerr := remove(id, MinEvictAge)
		if rerr != nil {
			logger.Errorf("(Cache-->EvictForSpace) %s", rerr.Error())
		}
		if !ok {
			if reason == "" {
				reason = skipError
			}
			skips[reason]++
			continue
		}
		evicted++
		bytes += sizes[id]
		now, merr := diskUsage(conf.PATH_CACHE)
		if merr != nil { // pct keeps the last measured usage for the summary
			err = merr
			logger.Errorf("(Cache-->EvictForSpace) cannot measure the usage of %s, stopping: %s", conf.PATH_CACHE, err.Error())
			break
		}
		pct = now
	}

	var reasons []string
	for r, n := range skips {
		reasons = append(reasons, r+"="+strconv.Itoa(n))
	}
	sort.Strings(reasons)
	logger.Infof("(Cache-->EvictForSpace) %s: %d%% -> %d%% used, evicted %d cache copies (%d bytes), skipped: [%s]", conf.PATH_CACHE, start, pct, evicted, bytes, strings.Join(reasons, " "))
	if err == nil && pct >= low {
		logger.Errorf("(Cache-->EvictForSpace) WARNING: %s is still %d%% used (low watermark %d%%) and no cache copy is left to evict; the space is used by other files or by recently used cache copies", conf.PATH_CACHE, pct, low)
	}
}
