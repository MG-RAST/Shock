package auth

import (
	"net/netip"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/service"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// Dropping a key keeps logins with keys that are being checked out of the
// cache, but not those of other users.
func TestDropKeyDuringLogin(t *testing.T) {
	old := conf.AUTH_CACHE_TIMEOUT
	conf.AUTH_CACHE_TIMEOUT = 60
	defer func() { conf.AUTH_CACHE_TIMEOUT = old }()
	c := cache{m: map[string]cacheValue{}}
	c.add("old", &user.User{APIKey: "k"}, time.Time{})
	c.add("stays", &user.User{APIKey: "k2"}, time.Time{})
	began := c.currentGeneration()
	c.dropKey("k")
	c.addAt(began, "key", &user.User{APIKey: "k"}, time.Time{})
	c.addAt(began, "token", &user.User{}, time.Time{})
	assert.Nil(t, c.lookup("old"))
	assert.Nil(t, c.lookup("key"))
	assert.NotNil(t, c.lookup("stays"))
	assert.NotNil(t, c.lookup("token"))
	c.clear()
	c.addAt(began, "token", &user.User{}, time.Time{})
	assert.Nil(t, c.lookup("token"))
}

// With api_keys off a key is refused before a remote token server gets it,
// and trusted_proxies counts without a service tokens file.
func TestInitializeWithoutAPIKeys(t *testing.T) {
	oldOAuth, oldKeys, oldProxies, oldFile, oldMethods := conf.AUTH_OAUTH, conf.AUTH_API_KEYS, conf.AUTH_TRUSTED_PROXIES, conf.AUTH_SERVICE_TOKENS_FILE, authMethods
	defer func() {
		conf.AUTH_OAUTH, conf.AUTH_API_KEYS, conf.AUTH_TRUSTED_PROXIES, conf.AUTH_SERVICE_TOKENS_FILE, authMethods = oldOAuth, oldKeys, oldProxies, oldFile, oldMethods
		service.SetTrustedProxies("")
	}()
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	conf.AUTH_OAUTH = map[string]string{"oauth": "http://127.0.0.1:1/"}
	conf.AUTH_API_KEYS, conf.AUTH_TRUSTED_PROXIES, conf.AUTH_SERVICE_TOKENS_FILE = false, "10.0.0.1", ""
	assert.NoError(t, Initialize())
	assert.True(t, service.TrustedProxy(netip.MustParseAddr("10.0.0.1")))
	_, err := Authenticate("OAuth shockkey_abc")
	assert.ErrorIs(t, err, ErrInvalidCredentials) // asking the server gives ErrUnavailable
}
