package oidc

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

type claims map[string]any

func b64(v any) string {
	b, ok := v.([]byte)
	if !ok {
		b, _ = json.Marshal(v)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// issuer is a local OpenID Connect provider.
type issuer struct {
	*httptest.Server
	key     *rsa.PrivateKey
	kid     atomic.Value
	fetches atomic.Int32
	down    atomic.Bool
	doc     func(d claims)
}

func genKey(t *testing.T, bits int) *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newIssuer(t *testing.T) *issuer {
	is := &issuer{key: genKey(t, 2048)}
	is.kid.Store("k1")
	is.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if is.down.Load() {
			w.WriteHeader(500)
			return
		}
		if r.URL.Path == "/.well-known/openid-configuration" {
			d := claims{"issuer": is.URL, "jwks_uri": is.URL + "/keys"}
			if is.doc != nil {
				is.doc(d)
			}
			json.NewEncoder(w).Encode(d)
			return
		}
		is.fetches.Add(1)
		json.NewEncoder(w).Encode(claims{"keys": []claims{
			{"kty": "EC", "kid": "ec", "use": "sig"},
			{"kty": "RSA", "kid": is.kid.Load(), "use": "sig", "alg": "RS256",
				"n": b64(is.key.N.Bytes()), "e": b64(big.NewInt(int64(is.key.E)).Bytes())},
		}})
	}))
	t.Cleanup(is.Close)
	return is
}

func (is *issuer) header() claims { return claims{"alg": "RS256", "typ": "JWT", "kid": is.kid.Load()} }

func (is *issuer) claims() claims {
	now := time.Now().Unix()
	return claims{"iss": is.URL, "aud": "client-1", "azp": "client-1", "sub": "1234567890", "name": "Alice",
		"email": "alice@example.org", "iat": now, "exp": now + 3600}
}

func sign(key *rsa.PrivateKey, h, c claims) string {
	s := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(s))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	return s + "." + b64(sig)
}

func setup(t *testing.T) *issuer {
	is := newIssuer(t)
	old, oldLookup := providers, lookupUser
	t.Cleanup(func() { providers, lookupUser, user.MockSetMongoInfo = old, oldLookup, nil })
	user.MockSetMongoInfo = func(u *user.User) error { u.Uuid = "uuid-" + u.Username; return nil }
	lookupUser = func(string) (string, error) { return "", db.ErrNotFound }
	assert.NoError(t, Configure("google "+is.URL+" client-1 client-2"))
	return is
}

func TestConfigure(t *testing.T) {
	old := providers
	t.Cleanup(func() { providers = old })
	assert.NoError(t, Configure("google https://accounts.google.com c1 c2, lab https://id.example.org c3"))
	assert.Len(t, providers, 3) // Google has two spellings
	assert.Same(t, providers["accounts.google.com"], providers["https://accounts.google.com"])
	assert.True(t, OwnsRealm("123@google"))
	assert.True(t, OwnsRealm("a@b@lab"))
	assert.False(t, OwnsRealm("google"))
	assert.False(t, OwnsRealm("a@google.com"))
	for _, bad := range []string{"google https://accounts.google.com", "bvbrc https://a.org c", "Goo https://a.org c",
		"g@x https://a.org c", "g http://a.org c", "g http://localhost.a.org c", "g a.org c", "g https://a.org?x=1 c",
		"a https://a.org c, a https://b.org c", "a https://a.org c, b https://a.org c"} {
		assert.Error(t, Configure(bad), bad)
		assert.Len(t, providers, 3, bad)
	}
	assert.NoError(t, Configure(""))
	assert.False(t, Enabled())
}

func TestAuthAccepts(t *testing.T) {
	is := setup(t)
	tok := sign(is.key, is.header(), is.claims())
	for _, h := range []string{"Bearer " + tok, "bearer " + tok, "OAuth " + tok} {
		u, exp, err := Auth(h, true)
		if assert.NoError(t, err) {
			assert.Equal(t, "1234567890@google", u.Username)
			assert.Equal(t, "Alice", u.Fullname)
			assert.Empty(t, u.Email)
			assert.WithinDuration(t, time.Now().Add(time.Hour), exp, 5*time.Second)
		}
	}
	assert.EqualValues(t, 1, is.fetches.Load())

	// without signup only users with a record
	_, _, err := Auth("Bearer "+tok, false)
	assert.ErrorIs(t, err, e.ErrCredentialsRejected)
	lookupUser = func(string) (string, error) { return "x", nil }
	_, _, err = Auth("Bearer "+tok, false)
	assert.NoError(t, err)
	lookupUser = func(string) (string, error) { return "", errors.New("timeout") }
	_, _, err = Auth("Bearer "+tok, false)
	assert.ErrorIs(t, err, e.ErrAuthUnavailable)
	user.MockSetMongoInfo = func(*user.User) error { return errors.New("timeout") }
	_, _, err = Auth("Bearer "+tok, true)
	assert.ErrorIs(t, err, e.ErrAuthUnavailable)
}

func TestAuthRefuses(t *testing.T) {
	is := setup(t)
	now := time.Now().Unix()
	other := genKey(t, 2048)
	with := func(k string, v any) claims {
		c := is.claims()
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	head := func(k string, v any) claims {
		h := is.header()
		h[k] = v
		return h
	}
	good := sign(is.key, is.header(), is.claims())
	p := strings.Split(good, ".")
	for name, tok := range map[string]string{
		"other key":             sign(other, is.header(), is.claims()),
		"changed claims":        p[0] + "." + b64(with("sub", "999")) + "." + p[2],
		"empty signature":       p[0] + "." + p[1] + ".",
		"alg none":              b64(head("alg", "none")) + "." + p[1] + ".",
		"alg HS256":             sign(is.key, head("alg", "HS256"), is.claims()),
		"alg RS512":             sign(is.key, head("alg", "RS512"), is.claims()),
		"crit":                  sign(is.key, head("crit", []string{"x"}), is.claims()),
		"access token":          sign(is.key, head("typ", "at+jwt"), is.claims()),
		"unknown kid":           sign(is.key, head("kid", "zzz"), is.claims()),
		"no kid":                sign(is.key, head("kid", ""), is.claims()),
		"other aud":             sign(is.key, is.header(), with("aud", "other-service")),
		"no aud":                sign(is.key, is.header(), with("aud", nil)),
		"two aud":               sign(is.key, is.header(), with("aud", []string{"client-1", "other"})),
		"two own aud":           sign(is.key, is.header(), with("aud", []string{"client-1", "client-2"})),
		"service account's azp": sign(is.key, is.header(), with("azp", "1155")),
		"azp not a string":      sign(is.key, is.header(), with("azp", 1)),
		"expired":               sign(is.key, is.header(), with("exp", now-1)),
		"no exp":                sign(is.key, is.header(), with("exp", nil)),
		"exp a string":          sign(is.key, is.header(), with("exp", "99999999999")),
		"exp huge":              sign(is.key, is.header(), with("exp", 1e300)),
		"no iat":                sign(is.key, is.header(), with("iat", nil)),
		"iat in the future":     sign(is.key, is.header(), with("iat", now+600)),
		"nbf in the future":     sign(is.key, is.header(), with("nbf", now+600)),
		"no sub":                sign(is.key, is.header(), with("sub", nil)),
		"sub with @":            sign(is.key, is.header(), with("sub", "alice@bvbrc")),
		"sub with newline":      sign(is.key, is.header(), with("sub", "1\n")),
		"sub in other case":     sign(is.key, is.header(), claims{"iss": is.URL, "aud": "client-1", "SUB": "1", "iat": now, "exp": now + 60}),
	} {
		u, _, err := Auth("Bearer "+tok, true)
		assert.Nil(t, u, name)
		assert.ErrorIs(t, err, e.ErrCredentialsRejected, name)
		assert.False(t, errors.Is(err, e.ErrAuthUnavailable), name)
	}
	assert.LessOrEqual(t, is.fetches.Load(), int32(1), "bad tokens must not cause fetches")

	// one element list and the second client are fine
	for _, c := range []claims{with("aud", []string{"client-2"}), with("azp", nil)} {
		_, _, err := Auth("Bearer "+sign(is.key, is.header(), c), true)
		assert.NoError(t, err)
	}
	// left to other methods
	for _, h := range []string{"", "Bearer", "Bearer x", "Basic " + good, good, "Bearer a.b.c", "Bearer " + p[0] + "." + p[1],
		"Bearer " + sign(is.key, is.header(), with("iss", "https://other.example.org")),
		"Bearer " + b64([]byte("null")) + "." + p[1] + "." + p[2]} {
		_, _, err := Auth(h, true)
		assert.Equal(t, ErrNotOIDC, err, h)
	}
}

func TestKeyRotationAndOutage(t *testing.T) {
	is := setup(t)
	ks := providers[is.URL].keys
	now := time.Now()
	ks.now = func() time.Time { return now }
	login := func() error {
		_, _, err := Auth("Bearer "+sign(is.key, is.header(), is.claims()), true)
		return err
	}
	settle := func() { ks.fetching <- struct{}{}; <-ks.fetching }

	// provider down at start: unavailable, and only one attempt a minute
	is.down.Store(true)
	assert.ErrorIs(t, login(), e.ErrAuthUnavailable)
	is.down.Store(false)
	assert.ErrorIs(t, login(), e.ErrAuthUnavailable)
	assert.EqualValues(t, 0, is.fetches.Load())
	now = now.Add(fetchInterval)
	assert.NoError(t, login())

	// a new key is fetched once the last fetch is a minute old
	is.kid.Store("k2")
	assert.ErrorIs(t, login(), e.ErrCredentialsRejected)
	now = now.Add(fetchInterval)
	assert.NoError(t, login())
	assert.EqualValues(t, 2, is.fetches.Load())

	// old keys are refreshed in the background
	now = now.Add(keysFresh)
	assert.NoError(t, login())
	settle()
	assert.EqualValues(t, 3, is.fetches.Load())

	// outage: known keys serve for keysUsable, then no more
	is.down.Store(true)
	now = now.Add(keysUsable - time.Minute)
	assert.NoError(t, login())
	settle()
	now = now.Add(2 * time.Minute)
	assert.ErrorIs(t, login(), e.ErrAuthUnavailable)
	is.down.Store(false)
	now = now.Add(fetchInterval)
	assert.NoError(t, login())
}

// TestOutageDoesNotDelayKnownKeys: a fetch that hangs for an unknown key does
// not hold up a login whose key is known.
func TestOutageDoesNotDelayKnownKeys(t *testing.T) {
	is := setup(t)
	good := "Bearer " + sign(is.key, is.header(), is.claims())
	_, _, err := Auth(good, true)
	assert.NoError(t, err)
	ks := providers[is.URL].keys
	now := time.Now().Add(keysFresh + time.Minute) // old enough to be fetched again
	ks.now = func() time.Time { return now }
	ks.fetching <- struct{}{} // a fetch is running
	start := time.Now()
	_, _, err = Auth(good, true)
	assert.NoError(t, err)
	assert.Less(t, time.Since(start), time.Second)
	<-ks.fetching
}

// TestClockSetBack: keys fetched "in the future" are fetched again.
func TestClockSetBack(t *testing.T) {
	is := setup(t)
	ks := providers[is.URL].keys
	now := time.Now().Add(72 * time.Hour)
	ks.now = func() time.Time { return now }
	tok := "Bearer " + sign(is.key, is.header(), is.claims())
	_, _, err := Auth(tok, true)
	assert.NoError(t, err)
	now = time.Now()
	_, _, err = Auth(tok, true)
	assert.NoError(t, err)
	assert.EqualValues(t, 2, is.fetches.Load())
}

func TestFreshLogin(t *testing.T) {
	is := setup(t)
	user.MockSetMongoInfo = func(*user.User) error { t.Error("a record was created"); return nil }
	c := is.claims()
	u, err := FreshLogin("Bearer " + sign(is.key, is.header(), c))
	if assert.NoError(t, err) {
		assert.Equal(t, "1234567890@google", u.Username)
	}
	c["iat"] = time.Now().Add(-freshFor - time.Minute).Unix()
	_, err = FreshLogin("Bearer " + sign(is.key, is.header(), c))
	assert.ErrorIs(t, err, ErrNotFresh)
	_, err = FreshLogin("Bearer " + sign(genKey(t, 2048), is.header(), c))
	assert.ErrorIs(t, err, e.ErrCredentialsRejected)
}

func TestFetchKeysRefuses(t *testing.T) {
	is := setup(t)
	for name, doc := range map[string]func(claims){
		"other issuer":      func(d claims) { d["issuer"] = "https://evil.example.org" },
		"no jwks_uri":       func(d claims) { delete(d, "jwks_uri") },
		"jwks_uri not http": func(d claims) { d["jwks_uri"] = "file:///etc/passwd" },
		"remote plain http": func(d claims) { d["jwks_uri"] = "http://example.org/keys" },
	} {
		is.doc = doc
		_, err := fetchKeys(t.Context(), is.URL)
		assert.Error(t, err, name)
	}
	is.doc = nil
	is.key = genKey(t, 1024)
	_, err := fetchKeys(t.Context(), is.URL)
	assert.Error(t, err, "short key")
}
