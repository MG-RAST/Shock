package oauth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

const authstUserJSON = `{"login":"authst_user","name":"Authst User","email":"a@example.com"}`

// authstMongo makes SetMongoInfo succeed (or fail with err) without MongoDB.
func authstMongo(t *testing.T, err error) {
	t.Helper()
	old := user.MockSetMongoInfo
	t.Cleanup(func() { user.MockSetMongoInfo = old })
	user.MockSetMongoInfo = func(u *user.User) error {
		u.Uuid = "uuid-" + u.Username
		return err
	}
}

// authstClient replaces httpClient for the test.
func authstClient(t *testing.T, c *http.Client) {
	t.Helper()
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	httpClient = c
}

// authstServer answers every request with status and body.
func authstServer(t *testing.T, status int, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAuthTokenOutageStatus(t *testing.T) {
	authstMongo(t, nil)
	closed := httptest.NewServer(nil)
	closedURL := closed.URL
	closed.Close()

	for _, c := range []struct {
		name string
		url  string
		want error
	}{
		{"closed server", closedURL, e.ErrAuthUnavailable},
		{"500", authstServer(t, http.StatusInternalServerError, "").URL, e.ErrAuthUnavailable},
		{"502", authstServer(t, http.StatusBadGateway, "").URL, e.ErrAuthUnavailable},
		{"404", authstServer(t, http.StatusNotFound, "").URL, e.ErrAuthUnavailable},
		{"bad JSON", authstServer(t, http.StatusOK, "<html>").URL, e.ErrAuthUnavailable},
		{"400", authstServer(t, http.StatusBadRequest, "").URL, e.ErrInvalidCredentials},
		{"401", authstServer(t, http.StatusUnauthorized, "").URL, e.ErrInvalidCredentials},
		{"403", authstServer(t, http.StatusForbidden, "").URL, e.ErrInvalidCredentials},
		{"no login", authstServer(t, http.StatusOK, `{"login":""}`).URL, e.ErrInvalidCredentials},
		{"null body", authstServer(t, http.StatusOK, `null`).URL, e.ErrInvalidCredentials}, // panicked before
	} {
		u, err := authToken("tok", c.url)
		assert.Nil(t, u, c.name)
		if assert.Error(t, err, c.name) {
			assert.ErrorIs(t, err, c.want, c.name)
			if c.want == e.ErrInvalidCredentials {
				assert.False(t, errors.Is(err, e.ErrAuthUnavailable), c.name)
			}
		}
	}

	u, err := authToken("tok", authstServer(t, http.StatusOK, authstUserJSON).URL)
	if assert.NoError(t, err) && assert.NotNil(t, u) {
		assert.Equal(t, "authst_user", u.Username)
	}
}

func TestAuthTokenMongoDown(t *testing.T) {
	authstMongo(t, errors.New("server selection timeout"))
	u, err := authToken("tok", authstServer(t, http.StatusOK, authstUserJSON).URL)
	assert.Nil(t, u)
	assert.ErrorIs(t, err, e.ErrAuthUnavailable)
}

// TestAuthViaHeaderOutage goes through Auth and the configured bearer.
func TestAuthViaHeaderOutage(t *testing.T) {
	authstMongo(t, nil)
	srv := authstServer(t, http.StatusServiceUnavailable, "")
	oldMap, oldDef := conf.AUTH_OAUTH, conf.OAUTH_DEFAULT
	t.Cleanup(func() { conf.AUTH_OAUTH, conf.OAUTH_DEFAULT = oldMap, oldDef })
	conf.AUTH_OAUTH = map[string]string{"oauth": srv.URL, "authst": srv.URL}
	conf.OAUTH_DEFAULT = srv.URL
	for _, h := range []string{"OAuth tok", "authst tok"} {
		u, err := Auth(h)
		assert.Nil(t, u, h)
		assert.ErrorIs(t, err, e.ErrAuthUnavailable, h)
	}
	// headers oauth does not handle stay unclassified
	for _, h := range []string{"Basic YTpi", "Other tok", "nospace"} {
		_, err := Auth(h)
		if assert.Error(t, err, h) {
			assert.False(t, errors.Is(err, e.ErrAuthUnavailable) || errors.Is(err, e.ErrInvalidCredentials), h)
		}
	}
}

func TestAuthTokenTimeout(t *testing.T) {
	assert.Equal(t, 10*time.Second, httpClient.Timeout, "production timeout")
	authstMongo(t, nil)
	c := *httpClient
	c.Timeout = 200 * time.Millisecond
	authstClient(t, &c)

	release := make(chan struct{})
	slowHeaders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// headers arrive, the body stalls: reading the body used to give
	// (nil, nil), i.e. an anonymous request
	slowBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"login":`))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slowHeaders.Close()
	defer slowBody.Close()
	defer close(release)

	for _, url := range []string{slowHeaders.URL, slowBody.URL} {
		start := time.Now()
		u, err := authToken("tok", url)
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Nil(t, u)
		assert.ErrorIs(t, err, e.ErrAuthUnavailable)
	}
}

// TestAuthTokenTLS checks that the certificate of the token server is
// verified: an untrusted one is refused, a trusted one works.
func TestAuthTokenTLS(t *testing.T) {
	authstMongo(t, nil)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(authstUserJSON))
	}))
	defer srv.Close()

	u, err := authToken("tok", srv.URL)
	assert.Nil(t, u, "untrusted certificate must be refused")
	if assert.Error(t, err) {
		assert.ErrorIs(t, err, e.ErrAuthUnavailable)
		assert.Contains(t, err.Error(), "certificate")
	}

	trusted := srv.Client() // trusts the test server's certificate
	trusted.Timeout = httpClient.Timeout
	authstClient(t, trusted)
	u, err = authToken("tok", srv.URL)
	if assert.NoError(t, err) && assert.NotNil(t, u) {
		assert.Equal(t, "authst_user", u.Username)
	}
}
