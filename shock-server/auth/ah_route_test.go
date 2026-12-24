package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/bvbrc"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// ahToken returns an unsigned token in the BV-BRC format issued by
// signingSubject and expiring at expiry.
func ahToken(signingSubject string, expiry time.Time) string {
	return "un=ah@bvbrc|tokenid=ah-1|expiry=" + strconv.FormatInt(expiry.Unix(), 10) +
		"|SigningSubject=" + signingSubject + "|sig=00ff"
}

// TestAhOwnedCredentialNotPassedOn configures service tokens, BV-BRC and an
// OAuth provider together and checks which credentials reach the OAuth
// provider: a service secret or a token whose issuer is read and pinned is
// decided by its own method (rejected or unavailable) and never sent to the
// OAuth provider; other tokens still are, including ones that contain the
// BV-BRC signature separator but from which no pinned issuer can be read.
func TestAhOwnedCredentialNotPassedOn(t *testing.T) {
	var oauthCalls atomic.Int64
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthCalls.Add(1)
		fmt.Fprint(w, `{"login":"ah_oauth"}`)
	}))
	t.Cleanup(oauthSrv.Close)
	dead := httptest.NewServer(nil)
	keyURL := dead.URL // pinned BV-BRC issuer whose key server is down
	dead.Close()

	secret := "shocksvc_ah-good"
	sum := sha256.Sum256([]byte(secret))
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte("ah "+hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	authstSetup(t)
	old := struct {
		basicOn, bvbrcOn      bool
		oauth                 map[string]string
		oauthDefault, tokFile string
		gTok, gProf           string
	}{conf.AUTH_BASIC, conf.AUTH_BVBRC, conf.AUTH_OAUTH, conf.OAUTH_DEFAULT, conf.AUTH_SERVICE_TOKENS_FILE,
		conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL}
	t.Cleanup(func() {
		conf.AUTH_BASIC, conf.AUTH_BVBRC, conf.AUTH_OAUTH, conf.OAUTH_DEFAULT, conf.AUTH_SERVICE_TOKENS_FILE =
			old.basicOn, old.bvbrcOn, old.oauth, old.oauthDefault, old.tokFile
		conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = old.gTok, old.gProf
		user.MockSetMongoInfo = nil
		bvbrc.SetVerifier(bvbrc.NewVerifier())
	})
	conf.AUTH_BASIC, conf.AUTH_BVBRC = false, true
	conf.AUTH_OAUTH = map[string]string{"oauth": oauthSrv.URL, "bearer": oauthSrv.URL}
	conf.OAUTH_DEFAULT = oauthSrv.URL
	conf.AUTH_SERVICE_TOKENS_FILE = tokens
	conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = "", ""
	oldIssuers := conf.AUTH_BVBRC_ISSUERS
	t.Cleanup(func() { conf.AUTH_BVBRC_ISSUERS = oldIssuers })
	conf.AUTH_BVBRC_ISSUERS = ""
	if err := Initialize(); err == nil {
		t.Fatal("Initialize accepted bvbrc=true without an issuer")
	}
	conf.AUTH_BVBRC_ISSUERS = "https://user.bv-brc.org/public_key"
	if err := Initialize(); err != nil {
		t.Fatal(err)
	}
	// Initialize sets the configured issuers; the test needs its local one
	bvbrc.SetVerifier(bvbrc.NewVerifier(bvbrc.WithAllowlist(keyURL)))
	mongoDown := false
	user.MockSetMongoInfo = func(u *user.User) error {
		if mongoDown {
			return errors.New("server selection timeout")
		}
		u.Uuid = "uuid-" + u.Username
		return nil
	}

	hour := time.Hour
	for _, c := range []struct {
		name, header, want string
		mongoDown          bool
		oauthCalled        bool
	}{
		{"unknown service secret (OAuth)", "OAuth shocksvc_ah-revoked", "invalid", false, false},
		{"unknown service secret (Bearer)", "Bearer shocksvc_ah-revoked", "invalid", false, false},
		{"service secret, MongoDB down", "OAuth " + secret, "unavailable", true, false},
		{"expired token of pinned issuer", "OAuth " + ahToken(keyURL, time.Now().Add(-hour)), "invalid", false, false},
		{"pinned issuer, key server down", "Bearer " + ahToken(keyURL, time.Now().Add(hour)), "unavailable", false, false},
		{"pinned issuer, no expiry", "OAuth un=ah@bvbrc|tokenid=ah-1|SigningSubject=" + keyURL + "|sig=00ff", "invalid", false, false},
		{"pinned issuer, signature not hex", "OAuth un=ah@bvbrc|tokenid=ah-1|expiry=" +
			strconv.FormatInt(time.Now().Add(hour).Unix(), 10) + "|SigningSubject=" + keyURL + "|sig=zz", "invalid", false, false},
		// not owned by service or BV-BRC: OAuth decides, as before
		{"service secret", "OAuth " + secret, "ok", false, false},
		{"plain token", "OAuth ah-plain-token", "ok", false, true},
		{"token of an issuer that is not pinned", "OAuth " + ahToken("https://other.example/key", time.Now().Add(hour)), "ok", false, true},
		{"token without issuer", "OAuth un=ah@bvbrc|tokenid=ah-1|sig=00ff", "ok", false, true},
		// the issuer is not read when the signed part cannot be split off
		{"signature separator, empty signature", "OAuth ah-plain-token|sig=", "ok", false, true},
		{"signature separator, empty payload", "Bearer |sig=00ff", "ok", false, true},
		{"pinned issuer, empty signature", "OAuth un=ah@bvbrc|SigningSubject=" + keyURL + "|sig=", "ok", false, true},
	} {
		authCache.m = make(map[string]cacheValue)
		mongoDown = c.mongoDown
		before := oauthCalls.Load()
		u, err := Authenticate(c.header)
		assert.Equal(t, c.want, authstClass(err), c.name)
		assert.Equal(t, c.oauthCalled, oauthCalls.Load() != before, "%s: OAuth provider called", c.name)
		if c.want == "ok" {
			assert.NotNil(t, u, c.name)
		} else {
			assert.Nil(t, u, c.name)
		}
		if c.want == "invalid" {
			assert.ErrorIs(t, err, e.ErrInvalidCredentials, c.name)
		}
	}
}

// TestAhOwnerRejectionStopsSearch checks that no method is asked after the
// method owning the credential's format rejected it or, for an exclusive
// method, could not check it, while a non-owner failure lets the next method
// try.
func TestAhOwnerRejectionStopsSearch(t *testing.T) {
	var laterCalls int
	later := func(string) (*user.User, time.Time, error) {
		laterCalls++
		return &user.User{Username: "later"}, time.Time{}, nil
	}
	for _, c := range []struct {
		name   string
		first  authMethod
		want   string
		called bool
	}{
		{"owner rejection", authstFail(e.ErrCredentialsRejected), "invalid", false},
		{"exclusive method unavailable", exclusive(authstFail(authstDown)), "unavailable", false},
		{"exclusive method rejects", exclusive(authstFail(e.ErrCredentialsRejected)), "invalid", false},
		{"exclusive method, not its format", exclusive(authstFail(authstNotMine)), "ok", true},
		{"exclusive method, issuer not pinned", exclusive(authstFail(e.ErrInvalidCredentials)), "ok", true},
		{"non-exclusive method unavailable", authstFail(authstDown), "ok", true},
		{"non-owner rejection", authstFail(authstBadToken), "ok", true},
	} {
		authstSetup(t, c.first, later)
		laterCalls = 0
		_, err := Authenticate("Bearer something")
		assert.Equal(t, c.want, authstClass(err), c.name)
		assert.Equal(t, c.called, laterCalls == 1, "%s: next method called", c.name)
	}
}
