package auth

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// ahCacheTimeout sets the cache timeout to an hour for the test.
func ahCacheTimeout(t *testing.T) {
	old := conf.AUTH_CACHE_TIMEOUT
	conf.AUTH_CACHE_TIMEOUT = 60
	t.Cleanup(func() { conf.AUTH_CACHE_TIMEOUT = old })
}

// TestAhCacheKeyIsHash checks that entries are keyed on the sha256 of the
// header, not the header itself, so an entry's size does not grow with the
// header.
func TestAhCacheKeyIsHash(t *testing.T) {
	ahCacheTimeout(t)
	c := cache{m: make(map[string]cacheValue)}
	u := &user.User{Username: "ah"}
	header := "OAuth " + strings.Repeat("x", 100000)
	c.add(header, u, time.Time{})
	assert.Equal(t, 1, len(c.m))
	for k := range c.m {
		assert.Len(t, k, 32)
		assert.NotContains(t, k, "OAuth")
	}
	assert.Same(t, u, c.lookup(header))
	assert.Nil(t, c.lookup(header+"y"))
	assert.Nil(t, c.lookup("OAuth "+strings.Repeat("x", 99999)))
}

func TestAhCacheKeyExact(t *testing.T) {
	// a spelling that differs in whitespace is another key: the auth methods
	// do not all accept such spellings, so the cache must not either
	for _, h := range []string{"Basic  x", " Basic x", "Basic x ", "Basic\tx", "basic x"} {
		assert.NotEqual(t, cacheKey("Basic x"), cacheKey(h), h)
	}
	assert.Equal(t, cacheKey("Basic x"), cacheKey("Basic x"))
}

// TestAhCacheSweepReportsOldest checks that one sweep both drops the expired
// entries and reports the oldest remaining one, which a full cache drops to
// make room (no second scan of the map).
func TestAhCacheSweepReportsOldest(t *testing.T) {
	c := cache{m: make(map[string]cacheValue)}
	ahFill(&c, 5, time.Now().Add(-time.Hour))
	for _, h := range []string{"h0", "h3"} {
		v := c.m[cacheKey(h)]
		v.expires = time.Now().Add(-time.Second)
		c.m[cacheKey(h)] = v
	}
	k, found := c.sweep(time.Now())
	assert.True(t, found)
	assert.Equal(t, cacheKey("h1"), k, "oldest unexpired entry")
	assert.Equal(t, 3, len(c.m))

	ahFill(&c, 2, time.Now())
	for k, v := range c.m {
		v.expires = time.Now().Add(-time.Second)
		c.m[k] = v
	}
	_, found = c.sweep(time.Now())
	assert.False(t, found, "nothing remains")
	assert.Empty(t, c.m)
}

// ahFill fills c with n unexpired entries for headers "h0".."h<n-1>", added
// one second apart starting at base.
func ahFill(c *cache, n int, base time.Time) {
	for i := 0; i < n; i++ {
		c.m[cacheKey("h"+strconv.Itoa(i))] = cacheValue{
			expires: time.Now().Add(time.Hour),
			added:   base.Add(time.Duration(i) * time.Second),
			user:    &user.User{Username: "h" + strconv.Itoa(i)},
		}
	}
	c.lastSweep = time.Now()
}

// TestAhCacheCapDropsOldest checks that a full cache with no expired entries
// drops the entry added first to make room.
func TestAhCacheCapDropsOldest(t *testing.T) {
	ahCacheTimeout(t)
	c := cache{m: make(map[string]cacheValue)}
	ahFill(&c, cacheMaxEntries, time.Now().Add(-time.Hour))
	c.add("new", &user.User{Username: "new"}, time.Time{})
	assert.Equal(t, cacheMaxEntries, len(c.m))
	assert.Nil(t, c.lookup("h0"), "oldest entry is dropped")
	assert.NotNil(t, c.lookup("h1"))
	assert.NotNil(t, c.lookup("h"+strconv.Itoa(cacheMaxEntries-1)))
	assert.NotNil(t, c.lookup("new"))

	// replacing an existing entry does not drop another one
	c.add("h1", &user.User{Username: "h1"}, time.Time{})
	assert.Equal(t, cacheMaxEntries, len(c.m))
	assert.NotNil(t, c.lookup("h2"))
}

// TestAhCacheCapDropsExpiredFirst checks that a full cache drops expired
// entries before unexpired ones, however old.
func TestAhCacheCapDropsExpiredFirst(t *testing.T) {
	ahCacheTimeout(t)
	c := cache{m: make(map[string]cacheValue)}
	ahFill(&c, cacheMaxEntries, time.Now().Add(-time.Hour))
	for _, h := range []string{"h10", "h20", "h30"} {
		v := c.m[cacheKey(h)]
		v.expires = time.Now().Add(-time.Second)
		c.m[cacheKey(h)] = v
	}
	c.add("new", &user.User{Username: "new"}, time.Time{})
	assert.Equal(t, cacheMaxEntries-2, len(c.m))
	assert.NotNil(t, c.lookup("h0"), "unexpired oldest entry is kept")
	for _, h := range []string{"h10", "h20", "h30"} {
		_, ok := c.get(h)
		assert.False(t, ok, h)
	}
	assert.NotNil(t, c.lookup("new"))
}

// TestAhCacheSweepsExpired checks that an insert drops expired entries once
// the sweep interval has passed, even when the cache is not full.
func TestAhCacheSweepsExpired(t *testing.T) {
	ahCacheTimeout(t)
	c := cache{m: make(map[string]cacheValue)}
	u := &user.User{Username: "ah"}
	c.add("expired", u, time.Now().Add(-time.Second))
	c.add("live", u, time.Time{})
	_, ok := c.get("expired")
	assert.True(t, ok, "within the sweep interval the entry is still there")

	c.lastSweep = time.Now().Add(-cacheSweepInterval)
	c.add("other", u, time.Time{})
	_, ok = c.get("expired")
	assert.False(t, ok, "expired entry is swept")
	assert.Equal(t, 2, len(c.m))
}

// TestAhRejectedLoginNotCached checks that a rejected login is not cached:
// every request with the header is checked again, and nothing is stored.
// This pins behaviour that already held before the cache was bounded.
func TestAhRejectedLoginNotCached(t *testing.T) {
	calls := 0
	authstSetup(t, func(string) (*user.User, time.Time, error) {
		calls++
		return nil, time.Time{}, e.ErrCredentialsRejected
	})
	for i := 0; i < 3; i++ {
		u, err := Authenticate("Basic YWg6d3Jvbmc=")
		assert.Nil(t, u)
		assert.Equal(t, "invalid", authstClass(err))
	}
	assert.Equal(t, 3, calls)
	assert.Empty(t, authCache.m)
}
