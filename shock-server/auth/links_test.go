package auth

import (
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/oidc"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// TestRealmGuard: only the oidc method may log in a name of an oidc realm.
func TestRealmGuard(t *testing.T) {
	assert.NoError(t, oidc.Configure("google https://accounts.google.com c"))
	t.Cleanup(func() { oidc.Configure("") })
	name := ""
	m := realmGuard(func(string) (*user.User, time.Time, error) { return &user.User{Username: name}, time.Time{}, nil })
	for _, name = range []string{"1@google", "@google", "a@bvbrc@google"} {
		u, _, err := m("x")
		assert.Nil(t, u, name)
		assert.ErrorIs(t, err, e.ErrCredentialsRejected, name)
	}
	for _, name = range []string{"alice@bvbrc", "google", "a@google.com"} {
		u, _, err := m("x")
		assert.NoError(t, err, name)
		assert.NotNil(t, u, name)
	}
}

// TestForgetLogins: clearing also keeps out a login whose check began before.
func TestForgetLogins(t *testing.T) {
	old := conf.AUTH_CACHE_TIMEOUT
	conf.AUTH_CACHE_TIMEOUT = 60
	t.Cleanup(func() { conf.AUTH_CACHE_TIMEOUT = old })
	authCache = cache{m: map[string]cacheValue{}}
	authCache.add("a", &user.User{Username: "a"}, time.Time{})
	g := authCache.currentGeneration()
	ForgetLogins()
	assert.Nil(t, authCache.lookup("a"))
	authCache.addAt(g, "a", &user.User{Username: "a"}, time.Time{})
	assert.Nil(t, authCache.lookup("a"))
	authCache.add("a", &user.User{Username: "a"}, time.Time{})
	assert.NotNil(t, authCache.lookup("a"))
}

func TestLinkingRefusesOtherCredentials(t *testing.T) {
	for _, h := range []string{"", "Bearer shocksvc_x", "Basic YTpi", "OAuth sometoken"} {
		for _, f := range []func(string) (*user.User, error){MainLogin, LoginToLink} {
			u, err := f(h)
			assert.Nil(t, u, h)
			assert.ErrorIs(t, err, ErrInvalidCredentials, h)
		}
	}
}
