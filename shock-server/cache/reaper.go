package cache

import (
	"regexp"
	"strconv"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

var (
	CacheReaper *CacheCleanup
	// TTLRegex matches a cache TTL: a number with unit M, H or D, or a plain
	// number of hours (the format of cache_ttl in older configurations).
	TTLRegex = regexp.MustCompile(`^(\d+)(M|H|D)?$`)

	// EvictionGuard decides what the reaper does with the expired cache entry
	// of node id; the node package installs it (node.InitReaper). With GuardEvict
	// the node is reserved for the eviction until release is called; with
	// GuardSkip and GuardDrop release is nil. Without a guard the reaper evicts nothing.
	EvictionGuard func(id string) (d Decision, release func())
)

// Decision is the answer of the EvictionGuard.
type Decision int

const (
	// GuardSkip keeps the entry for the next pass (node busy, transient error).
	GuardSkip Decision = iota
	// GuardDrop removes the entry from the CacheMap and deletes nothing: the node
	// is gone (orphan), its copy is not evictable or not a cached copy.
	GuardDrop
	// GuardEvict evicts the copy (cache.Evict); the node is reserved.
	GuardEvict
)

// CacheCleanup handles periodic cleanup of expired cache items
type CacheCleanup struct {
	ttl time.Duration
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

	CacheReaper = &CacheCleanup{
		ttl: ttl,
	}

	logger.Infof("(InitCacheReaper) CacheReaper initialized with TTL: %s", ttl)
}

// Handle runs the cache cleanup loop
func (cr *CacheCleanup) Handle() {
	// Run cleanup every TTL/4 interval
	waitDuration := cr.ttl / 4
	if waitDuration < time.Minute {
		waitDuration = time.Minute
	}

	for {
		time.Sleep(waitDuration)
		cr.cleanExpiredCache()
	}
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
		if !cr.expired(uuid, now) {
			continue
		}
		d, release := EvictionGuard(uuid)
		switch d {
		case GuardDrop:
			logger.Debug(2, "(CacheReaper) dropping %s from the cache map (orphan or not evictable)", uuid)
			Forget(uuid)
		case GuardEvict:
			// a read may have touched the entry while the guard checked the node
			if cr.expired(uuid, time.Now()) {
				evicted, err := Evict(uuid)
				if err != nil {
					logger.Errorf("(CacheReaper) Failed to evict expired item %s: %s", uuid, err.Error())
				} else if evicted {
					removed++
				}
			}
			release()
		default:
			logger.Debug(2, "(CacheReaper) keeping expired item %s for now (node busy)", uuid)
		}
	}

	if removed > 0 {
		logger.Infof("(CacheReaper) Cleaned up %d expired cache items", removed)
	}
}

// ParseTTL parses a TTL string like "24H", "7D", "30M" into a time.Duration;
// a plain number ("1") means hours.
func ParseTTL(ttlStr string) time.Duration {
	matches := TTLRegex.FindStringSubmatch(ttlStr)
	if matches == nil {
		return 0
	}

	value, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0
	}

	switch matches[2] {
	case "M":
		return time.Duration(value) * time.Minute
	case "H", "":
		return time.Duration(value) * time.Hour
	case "D":
		return time.Duration(value) * 24 * time.Hour
	default:
		return 0
	}
}
