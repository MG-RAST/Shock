package auth

import (
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// A cached login must not outlive the credential's own expiry.
func TestCacheCappedByCredentialExpiry(t *testing.T) {
	old := conf.AUTH_CACHE_TIMEOUT
	conf.AUTH_CACHE_TIMEOUT = 60
	t.Cleanup(func() { conf.AUTH_CACHE_TIMEOUT = old })

	c := cache{m: make(map[string]cacheValue)}
	u := &user.User{Username: "alice@bvbrc"}

	c.add("expired", u, time.Now().Add(-time.Second))
	if c.lookup("expired") != nil {
		t.Error("entry whose credential already expired was served from cache")
	}
	soon := time.Now().Add(time.Minute)
	c.add("soon", u, soon)
	if v, _ := c.get("soon"); !v.expires.Equal(soon) {
		t.Errorf("expires = %v, want credential expiry %v", v.expires, soon)
	}
	c.add("none", u, time.Time{})
	if v, _ := c.get("none"); v.expires.Before(time.Now().Add(59 * time.Minute)) {
		t.Errorf("no credential expiry: expires = %v, want ~60 min", v.expires)
	}
	c.add("late", u, time.Now().Add(48*time.Hour))
	if v, _ := c.get("late"); v.expires.After(time.Now().Add(61 * time.Minute)) {
		t.Errorf("late credential expiry: expires = %v, want cache timeout", v.expires)
	}
}
