package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/basic"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// authstSetup installs methods as the auth methods with an empty cache and
// restores the previous state when the test ends.
func authstSetup(t *testing.T, methods ...authMethod) {
	t.Helper()
	if logger.Log == nil {
		conf.LOG_OUTPUT = "console"
		logger.Initialize()
	}
	oldMethods, oldCache, oldDebug := authMethods, authCache.m, conf.DEBUG_AUTH
	t.Cleanup(func() { authMethods, authCache.m, conf.DEBUG_AUTH = oldMethods, oldCache, oldDebug })
	authCache.m = make(map[string]cacheValue)
	authRejected.reset()
	t.Cleanup(authRejected.reset)
	authMethods = methods
}

func authstFail(err error) authMethod {
	return func(string) (*user.User, time.Time, error) { return nil, time.Time{}, err }
}

func authstOK(name string) authMethod {
	return func(string) (*user.User, time.Time, error) {
		return &user.User{Username: name, Uuid: "uuid-" + name}, time.Time{}, nil
	}
}

var (
	authstNotMine     = errors.New("(x) not my header")
	authstDown        = fmt.Errorf("(x) token server: %w: connection refused", e.ErrAuthUnavailable)
	authstBadToken    = fmt.Errorf("(x) %s: %w", e.InvalidAuth, e.ErrInvalidCredentials)
	authstNilNil      = func(string) (*user.User, time.Time, error) { return nil, time.Time{}, nil }
	authstUnavailable = ErrUnavailable
)

// authstClass names the class of an Authenticate error.
func authstClass(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrInvalidCredentials):
		return "invalid"
	case err.Error() == e.InvalidAuth:
		return "unrecognised"
	}
	return "other: " + err.Error()
}

// TestAuthenticatePrecedence pins the order: success, rejection by the
// method owning the credential format, unavailable, invalid, unrecognised.
// A rejection by the owning method also ends the search.
func TestAuthenticatePrecedence(t *testing.T) {
	for _, c := range []struct {
		name    string
		methods []authMethod
		want    string
	}{
		{"success wins over outage and non-owner rejection",
			[]authMethod{authstFail(authstBadToken), authstFail(authstDown), authstOK("u")}, "ok"},
		{"owner rejection ends the search",
			[]authMethod{authstFail(e.ErrCredentialsRejected), authstFail(authstDown), authstOK("u")}, "invalid"},
		{"owner rejection wins over outage",
			[]authMethod{authstFail(authstDown), authstFail(e.ErrCredentialsRejected)}, "invalid"},
		{"owner rejection wins over outage (other order)",
			[]authMethod{authstFail(e.ErrCredentialsRejected), authstFail(authstDown), authstFail(authstNotMine)}, "invalid"},
		{"outage wins over non-owner rejection",
			[]authMethod{authstFail(authstBadToken), authstFail(authstDown)}, "unavailable"},
		{"outage wins over unrecognised", []authMethod{authstFail(authstNotMine), authstFail(authstDown)}, "unavailable"},
		{"unavailable sentinel itself", []authMethod{authstFail(authstUnavailable)}, "unavailable"},
		{"non-owner rejection", []authMethod{authstFail(authstNotMine), authstFail(authstBadToken)}, "invalid"},
		{"legacy invalid credentials string",
			[]authMethod{authstFail(errors.New(e.InvalidCredentials)), authstFail(authstNotMine)}, "invalid"},
		{"no method recognises the header", []authMethod{authstFail(authstNotMine), authstFail(errors.New(e.InvalidAuth))}, "unrecognised"},
		{"no methods", nil, "unrecognised"},
		{"nil user without error is a failure, not anonymous", []authMethod{authstNilNil}, "unavailable"},
		{"nil user without error, then success", []authMethod{authstNilNil, authstOK("u")}, "ok"},
	} {
		t.Run(c.name, func(t *testing.T) {
			authstSetup(t, c.methods...)
			u, err := Authenticate("Bearer something")
			assert.Equal(t, c.want, authstClass(err))
			if c.want == "ok" {
				if assert.NotNil(t, u) {
					assert.Equal(t, "u", u.Username)
				}
			} else {
				assert.Nil(t, u)
			}
			if c.want == "invalid" {
				// the message clients and old callers compare against
				assert.Equal(t, e.InvalidCredentials, err.Error())
			}
		})
	}
}

// TestAuthenticateFailureNotCached checks that an outage is not cached: the
// next request is checked again.
func TestAuthenticateFailureNotCached(t *testing.T) {
	down := true
	authstSetup(t, func(string) (*user.User, time.Time, error) {
		if down {
			return nil, time.Time{}, authstDown
		}
		return &user.User{Username: "u"}, time.Time{}, nil
	})
	_, err := Authenticate("Bearer tok")
	assert.Equal(t, "unavailable", authstClass(err))
	down = false
	u, err := Authenticate("Bearer tok")
	assert.NoError(t, err)
	assert.NotNil(t, u)
}

// TestAuthenticateDebugKeepsClass checks that debug_auth adds detail to the
// error without hiding its class.
func TestAuthenticateDebugKeepsClass(t *testing.T) {
	authstSetup(t, authstFail(authstDown))
	conf.DEBUG_AUTH = true
	_, err := Authenticate("Bearer tok")
	assert.Equal(t, "unavailable", authstClass(err))
	assert.Contains(t, err.Error(), "connection refused")

	authstSetup(t, authstFail(authstNotMine), authstFail(e.ErrCredentialsRejected), authstFail(authstDown))
	conf.DEBUG_AUTH = true
	_, err = Authenticate("Bearer tok")
	assert.Equal(t, "invalid", authstClass(err))
	assert.Contains(t, err.Error(), "No authMethod matched")

	authstSetup(t, authstNilNil)
	conf.DEBUG_AUTH = true
	u, err := Authenticate("Bearer tok")
	assert.Nil(t, u)
	assert.Equal(t, "unavailable", authstClass(err))
}

// TestAuthenticateRealMethods runs Initialize with real methods whose token
// servers are down: a credential rejected by the method that owns its format
// is 401, anything else is 503. Basic headers are also taken by globus, so
// local basic auth owns them only when globus is not configured.
func TestAuthenticateRealMethods(t *testing.T) {
	dead := httptest.NewServer(nil)
	deadURL := dead.URL
	dead.Close()

	secret := "shocksvc_authst-good"
	sum := sha256.Sum256([]byte(secret))
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte("authst "+hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	authstSetup(t)
	old := struct {
		basicOn, bvbrc        bool
		oauth                 map[string]string
		oauthDefault, tokFile string
		gTok, gProf           string
	}{conf.AUTH_BASIC, conf.AUTH_BVBRC, conf.AUTH_OAUTH, conf.OAUTH_DEFAULT, conf.AUTH_SERVICE_TOKENS_FILE,
		conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL}
	t.Cleanup(func() {
		conf.AUTH_BASIC, conf.AUTH_BVBRC, conf.AUTH_OAUTH, conf.OAUTH_DEFAULT, conf.AUTH_SERVICE_TOKENS_FILE =
			old.basicOn, old.bvbrc, old.oauth, old.oauthDefault, old.tokFile
		conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = old.gTok, old.gProf
		basic.MockFindByUsernamePassword = nil
		user.MockSetMongoInfo = nil
	})
	conf.AUTH_BASIC, conf.AUTH_BVBRC = true, false
	conf.AUTH_OAUTH = map[string]string{"oauth": deadURL}
	conf.OAUTH_DEFAULT = deadURL
	conf.AUTH_SERVICE_TOKENS_FILE = tokens
	conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = deadURL, deadURL
	if err := Initialize(); err != nil {
		t.Fatal(err)
	}
	basic.MockFindByUsernamePassword = func(string, string) (*user.User, error) { return nil, db.ErrNotFound }
	user.MockSetMongoInfo = func(u *user.User) error { u.Uuid = "uuid-" + u.Username; return nil }

	for _, c := range []struct{ header, want string }{
		{"OAuth " + secret, "ok"},                             // service account, oauth not needed
		{"OAuth shocksvc_authst-revoked", "invalid"},          // owner (service) rejects; oauth down
		{"Basic YTpi", "unavailable"},                         // a:b, not a local user; globus (down) may know it
		{"OAuth sometoken", "unavailable"},                    // only oauth could check it
		{"Globus-Goauthtoken client_id=x|y=z", "unavailable"}, // only globus could check it
		{"Weird header", "unrecognised"},
	} {
		u, err := Authenticate(c.header)
		assert.Equal(t, c.want, authstClass(err), c.header)
		if c.want == "ok" {
			if assert.NotNil(t, u, c.header) {
				assert.Equal(t, "authst", u.Username)
			}
		}
	}

	// without globus, basic owns Basic headers: its rejection wins over the
	// oauth outage
	conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = "", ""
	if err := Initialize(); err != nil {
		t.Fatal(err)
	}
	_, err := Authenticate("Basic YTpi")
	assert.Equal(t, "invalid", authstClass(err))
	assert.ErrorIs(t, err, e.ErrInvalidCredentials)

	// MongoDB down: the service account cannot be loaded
	user.MockSetMongoInfo = func(*user.User) error { return errors.New("server selection timeout") }
	authCache.m = make(map[string]cacheValue)
	_, err = Authenticate("OAuth " + secret)
	assert.Equal(t, "unavailable", authstClass(err))
	// basic auth with MongoDB down (the refusal above is still remembered)
	authRejected.reset()
	basic.MockFindByUsernamePassword = func(string, string) (*user.User, error) {
		return nil, errors.New("server selection timeout")
	}
	_, err = Authenticate("Basic YTpi")
	assert.Equal(t, "unavailable", authstClass(err))
}
