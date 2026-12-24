package user

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/auth/bvbrc"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

// TestLinkBVBRCAndOIDC runs the /user routes with a local BV-BRC key server
// and a local OpenID Connect provider.
func TestLinkBVBRCAndOIDC(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NoError(t, err)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := base64.RawURLEncoding.EncodeToString
		switch r.URL.Path {
		case "/public_key":
			der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
			p := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
			json.NewEncoder(w).Encode(map[string]any{"valid": 1, "pubkey": string(p)})
		case "/keys":
			json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "k",
				"n": b(key.N.Bytes()), "e": b(big.NewInt(int64(key.E)).Bytes())}}})
		default:
			json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "jwks_uri": srv.URL + "/keys"})
		}
	}))
	defer srv.Close()

	bvToken := func(name string) string {
		p := fmt.Sprintf("un=%s|tokenid=t|expiry=%d|SigningSubject=%s/public_key", name, time.Now().Add(time.Hour).Unix(), srv.URL)
		sum := sha1.Sum([]byte(p))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, sum[:])
		return "OAuth " + p + "|sig=" + hex.EncodeToString(sig)
	}
	age := time.Duration(0)
	idToken := func(sub string) string {
		b := base64.RawURLEncoding.EncodeToString
		now := time.Now().Unix()
		c, _ := json.Marshal(map[string]any{"iss": srv.URL, "aud": "c1", "sub": sub, "iat": now - int64(age.Seconds()), "exp": now + 3600})
		s := b([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b(c)
		sum := sha256.Sum256([]byte(s))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		return "Bearer " + s + "." + b(sig)
	}

	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	conf.MONGODB_HOSTS, conf.MONGODB_DATABASE = host, "shock_links_unit_test"
	conf.AUTH_BVBRC, conf.AUTH_ACCOUNT_LINKS, conf.AUTH_CACHE_TIMEOUT = true, true, 60
	conf.AUTH_BVBRC_ISSUERS = "https://user.bv-brc.org/public_key"
	conf.AUTH_OIDC_PROVIDERS = "google " + srv.URL + " c1"
	conf.AdminUsers = []string{"alice@bvbrc"}
	assert.NoError(t, db.Initialize())
	assert.NoError(t, db.Drop())
	defer db.Drop()
	assert.NoError(t, user.Initialize())
	assert.NoError(t, auth.Initialize())
	bvbrc.SetVerifier(bvbrc.NewVerifier(bvbrc.WithAllowlist(srv.URL + "/public_key")))

	rt := chi.NewRouter()
	rt.Get("/user", Self)
	rt.Post("/user/links", AddLink)
	rt.Delete("/user/links/{username}", RemoveLink)
	do := func(method, path, authz, link string) (int, account) {
		r := httptest.NewRequest(method, path, nil)
		if authz != "" {
			r.Header.Set("Authorization", authz)
		}
		if link != "" {
			r.Header.Set(LinkHeader, link)
		}
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, r)
		var a struct{ Data account }
		json.Unmarshal(w.Body.Bytes(), &a)
		return w.Code, a.Data
	}
	status := func(want int, method, path, authz, link string) account {
		t.Helper()
		got, a := do(method, path, authz, link)
		assert.Equal(t, want, got, method+" "+path)
		return a
	}

	alice, bob, g := bvToken("alice@bvbrc"), bvToken("bob@bvbrc"), idToken("42")
	assert.Equal(t, "alice@bvbrc", status(200, "GET", "/user", alice, "").Username)
	status(401, "GET", "/user", "", "")
	status(401, "GET", "/user", g, "") // no record here
	// a BV-BRC token cannot claim a name of the oidc realm
	status(401, "GET", "/user", bvToken("42@google"), "")
	status(401, "POST", "/user/links", bvToken("42@google"), alice)

	status(400, "POST", "/user/links", alice, "")
	status(401, "POST", "/user/links", "", g)
	status(401, "POST", "/user/links", alice, "Bearer x")
	status(401, "POST", "/user/links", alice, g[:len(g)-8]+"AAAAAAAA")
	assert.Empty(t, status(200, "GET", "/user", alice, "").Linked)

	a := status(200, "POST", "/user/links", alice, g)
	assert.Equal(t, []string{"42@google"}, a.Linked)
	// at once, although the login was just refused; without admin rights
	a = status(200, "GET", "/user", g, "")
	assert.Equal(t, "alice@bvbrc", a.Username)
	assert.False(t, a.Admin)
	assert.True(t, status(200, "GET", "/user", alice, "").Admin)

	status(409, "POST", "/user/links", bob, g)
	// a BV-BRC login can only be the main account
	status(401, "POST", "/user/links", bob, alice)
	status(401, "POST", "/user/links", g, bob)
	// a linked login cannot add more, and the refused one gets no record
	status(409, "POST", "/user/links", g, idToken("43"))
	_, err = user.LookupUuid("43@google")
	assert.True(t, db.IsNotFound(err))
	// nor can a token that has been around for a while be linked
	age = 20 * time.Minute
	status(401, "POST", "/user/links", bob, idToken("44"))
	age = 0
	status(404, "DELETE", "/user/links/42@google", bob, "")
	status(200, "DELETE", "/user/links/42%40google", g, "")
	a = status(200, "GET", "/user", g, "") // has a record now
	assert.Equal(t, "42@google", a.Username)
	assert.Empty(t, status(200, "GET", "/user", alice, "").Linked)
}
