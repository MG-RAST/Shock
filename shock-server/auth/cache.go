package auth

import (
	"crypto/sha256"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/user"
	"strings"
	"sync"
	"time"
	"unicode"
)

// cacheMaxEntries limits the number of cached logins. When the cache is full,
// expired entries are dropped first, then the oldest ones.
const cacheMaxEntries = 10000

// cacheSweepInterval is how often an insert also drops all expired entries.
const cacheSweepInterval = time.Minute

// cache holds successful logins only, keyed on the sha256 of the
// Authorization header with its whitespace normalised (see cacheKey), so an
// entry's size does not depend on the header's size.
type cache struct {
	sync.RWMutex
	m         map[string]cacheValue
	lastSweep time.Time
}

type cacheValue struct {
	expires time.Time
	added   time.Time
	user    *user.User
}

// cacheKey returns the map key for header: the sha256 of header with
// leading and trailing whitespace removed and the whitespace between scheme
// and credential reduced to one space, so spellings of one credential that
// differ only there share an entry. The credential itself is used as sent.
func cacheKey(header string) string {
	header = strings.TrimSpace(header)
	if i := strings.IndexFunc(header, unicode.IsSpace); i >= 0 {
		header = header[:i] + " " + strings.TrimLeftFunc(header[i:], unicode.IsSpace)
	}
	sum := sha256.Sum256([]byte(header))
	return string(sum[:])
}

func (c *cache) lookup(header string) *user.User {
	v, ok := c.get(header)
	if ok {
		if time.Now().Before(v.expires) {
			return v.user
		} else {
			c.delete(header)
		}
	}
	return nil
}

func (c *cache) get(header string) (v cacheValue, ok bool) {
	c.RLock()
	defer c.RUnlock()
	v, ok = c.m[cacheKey(header)]
	return
}

// delete removes the entry for header if it has expired (a concurrent add
// may have replaced it with a fresh one).
func (c *cache) delete(header string) {
	k := cacheKey(header)
	c.Lock()
	defer c.Unlock()
	if v, ok := c.m[k]; ok && !time.Now().Before(v.expires) {
		delete(c.m, k)
	}
	return
}

// add caches u for header until the cache timeout or, if earlier and not
// zero, credentialExpiry (so an expired token is never served from cache).
func (c *cache) add(header string, u *user.User, credentialExpiry time.Time) {
	now := time.Now()
	expires := now.Add(time.Duration(conf.AUTH_CACHE_TIMEOUT) * time.Minute)
	if !credentialExpiry.IsZero() && credentialExpiry.Before(expires) {
		expires = credentialExpiry
	}
	k := cacheKey(header)
	c.Lock()
	defer c.Unlock()
	if _, ok := c.m[k]; !ok {
		if len(c.m) >= cacheMaxEntries || now.Sub(c.lastSweep) >= cacheSweepInterval {
			oldestKey, found := c.sweep(now)
			// add keeps len(c.m) <= cacheMaxEntries, so one drop is enough
			if len(c.m) >= cacheMaxEntries && found {
				delete(c.m, oldestKey)
			}
		}
	}
	c.m[k] = cacheValue{
		expires: expires,
		added:   now,
		user:    u,
	}
	return
}

// sweep drops all entries expired at now and returns the key of the
// remaining entry added first (found is false if none remains), in one pass
// over the map. The caller holds the write lock.
func (c *cache) sweep(now time.Time) (oldestKey string, found bool) {
	var oldest time.Time
	for k, v := range c.m {
		if !now.Before(v.expires) {
			delete(c.m, k)
			continue
		}
		if !found || v.added.Before(oldest) {
			oldestKey, oldest, found = k, v.added, true
		}
	}
	c.lastSweep = now
	return
}
