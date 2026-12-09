package globus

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

const (
	authstBasic   = "Basic dGVzdF91c2VyOnRlc3RfcGFzc3dvcmQ=" // test_user:test_password
	authstNewTok  = "Globus-Goauthtoken newstyle"            // client id looked up on the token server
	authstOldTok  = "Globus-Goauthtoken client_id=cid|x=y"   // client id in the token
	authstProfile = `{"username":"authst_user","fullname":"Authst User"}`
)

// authstSetup points the token and profile URLs at tokenURL and profileURL,
// makes SetMongoInfo succeed (or fail with mongoErr) and restores all of it
// when the test ends.
func authstSetup(t *testing.T, tokenURL, profileURL string, mongoErr error) {
	t.Helper()
	oldTok, oldProf, oldMongo, oldClient := conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL, user.MockSetMongoInfo, httpClient
	t.Cleanup(func() {
		conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL, user.MockSetMongoInfo, httpClient = oldTok, oldProf, oldMongo, oldClient
	})
	conf.AUTH_GLOBUS_TOKEN_URL, conf.AUTH_GLOBUS_PROFILE_URL = tokenURL, profileURL
	user.MockSetMongoInfo = func(u *user.User) error { u.Uuid = "uuid-" + u.Username; return mongoErr }
}

// authstServer answers every request with status and body.
func authstServer(t *testing.T, status int, body string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// authstTokenServer is a working token server: 201 with a token for basic
// auth, 200 with the client id for a token lookup.
func authstTokenServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"access_token":"newstyle"}`))
			return
		}
		w.Write([]byte(`{"client_id":"cid"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func authstClosedURL() string {
	srv := httptest.NewServer(nil)
	srv.Close()
	return srv.URL
}

func authstCheck(t *testing.T, name string, u *user.User, err error, want error) {
	t.Helper()
	assert.Nil(t, u, name)
	if assert.Error(t, err, name) {
		if want == nil {
			assert.False(t, errors.Is(err, e.ErrAuthUnavailable) || errors.Is(err, e.ErrInvalidCredentials), "%s: %v", name, err)
			return
		}
		assert.ErrorIs(t, err, want, name)
		if want == e.ErrInvalidCredentials {
			assert.False(t, errors.Is(err, e.ErrAuthUnavailable), name)
		}
	}
}

func TestGlobusOutageStatus(t *testing.T) {
	good := authstTokenServer(t)
	profile := authstServer(t, http.StatusOK, authstProfile)
	closed := authstClosedURL()

	for _, c := range []struct {
		name, header         string
		tokenURL, profileURL string
		want                 error
	}{
		{"basic, token server closed", authstBasic, closed, profile, e.ErrAuthUnavailable},
		{"basic, token server 500", authstBasic, authstServer(t, 500, ""), profile, e.ErrAuthUnavailable},
		{"basic, token server 404", authstBasic, authstServer(t, 404, ""), profile, e.ErrAuthUnavailable},
		{"basic, token server 400", authstBasic, authstServer(t, 400, ""), profile, e.ErrInvalidCredentials},
		{"basic, token server 401", authstBasic, authstServer(t, 401, ""), profile, e.ErrInvalidCredentials},
		{"basic, token server 403", authstBasic, authstServer(t, 403, ""), profile, e.ErrInvalidCredentials},
		{"basic, token server bad JSON", authstBasic, authstServer(t, 201, "<html>"), profile, e.ErrAuthUnavailable},
		{"token lookup, closed", authstNewTok, closed, profile, e.ErrAuthUnavailable},
		{"token lookup, 500", authstNewTok, authstServer(t, 500, ""), profile, e.ErrAuthUnavailable},
		{"token lookup, 400", authstNewTok, authstServer(t, 400, ""), profile, e.ErrInvalidCredentials},
		{"token lookup, 401", authstNewTok, authstServer(t, 401, ""), profile, e.ErrInvalidCredentials},
		{"token lookup, 403", authstNewTok, authstServer(t, 403, ""), profile, e.ErrInvalidCredentials},
		// unchecked type assertion before
		{"token lookup, client_id not a string", authstNewTok, authstServer(t, 200, `{"client_id":5}`), profile, e.ErrAuthUnavailable},
		{"token lookup, no client_id", authstNewTok, authstServer(t, 200, `{}`), profile, e.ErrInvalidCredentials},
		{"token lookup, empty client_id", authstNewTok, authstServer(t, 201, `{"client_id":""}`), profile, e.ErrInvalidCredentials},
		{"profile closed", authstOldTok, good, closed, e.ErrAuthUnavailable},
		{"profile 500", authstOldTok, good, authstServer(t, 500, ""), e.ErrAuthUnavailable},
		{"profile 400", authstOldTok, good, authstServer(t, 400, ""), e.ErrInvalidCredentials},
		{"profile 401", authstOldTok, good, authstServer(t, 401, ""), e.ErrInvalidCredentials},
		{"profile 403", authstOldTok, good, authstServer(t, 403, ""), e.ErrInvalidCredentials},
		{"profile without username", authstOldTok, good, authstServer(t, 200, `{}`), e.ErrInvalidCredentials},
		{"profile null", authstOldTok, good, authstServer(t, 200, `null`), e.ErrInvalidCredentials}, // panicked before
		// index out of range before
		{"old token, client_id without value", "Globus-Goauthtoken client_id|x=y", good, profile, nil},
		{"old token, empty client_id", "Globus-Goauthtoken client_id=|x=y", good, profile, nil},
		{"unknown bearer", "Other tok", good, profile, nil},
	} {
		authstSetup(t, c.tokenURL, c.profileURL, nil)
		u, err := Auth(c.header)
		authstCheck(t, c.name, u, err, c.want)
	}

	for _, h := range []string{authstBasic, authstNewTok, authstOldTok} {
		authstSetup(t, good, profile, nil)
		u, err := Auth(h)
		if assert.NoError(t, err, h) && assert.NotNil(t, u, h) {
			assert.Equal(t, "authst_user", u.Username, h)
		}
	}

	authstSetup(t, good, profile, errors.New("server selection timeout"))
	u, err := Auth(authstOldTok)
	authstCheck(t, "MongoDB down", u, err, e.ErrAuthUnavailable)
}

func TestGlobusTimeout(t *testing.T) {
	assert.Equal(t, 10*time.Second, httpClient.Timeout, "production timeout")
	release := make(chan struct{})
	wait := func(r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	slowHeaders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { wait(r) }))
	// headers arrive, the body stalls: fetchToken used to return (nil, nil)
	// and Auth then dereferenced the nil token
	slowBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"access_token":`))
		w.(http.Flusher).Flush()
		wait(r)
	}))
	defer slowHeaders.Close()
	defer slowBody.Close()
	defer close(release)

	for _, c := range []struct{ name, header, url string }{
		{"basic, slow headers", authstBasic, slowHeaders.URL},
		{"basic, slow body", authstBasic, slowBody.URL},
		{"token lookup, slow headers", authstNewTok, slowHeaders.URL},
	} {
		authstSetup(t, c.url, c.url, nil)
		cl := *httpClient
		cl.Timeout = 200 * time.Millisecond
		httpClient = &cl
		start := time.Now()
		u, err := Auth(c.header)
		assert.Less(t, time.Since(start), 5*time.Second, c.name)
		authstCheck(t, c.name, u, err, e.ErrAuthUnavailable)
	}
}

// TestGlobusTLS checks that server certificates are verified: an untrusted
// one is refused, a trusted one works.
func TestGlobusTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Globus-Goauthtoken") != "" {
			w.Write([]byte(`{"client_id":"cid"}`))
			return
		}
		w.Write([]byte(authstProfile))
	}))
	defer srv.Close()

	authstSetup(t, srv.URL, srv.URL, nil)
	u, err := Auth(authstNewTok)
	authstCheck(t, "untrusted certificate", u, err, e.ErrAuthUnavailable)
	assert.Contains(t, err.Error(), "certificate")

	trusted := srv.Client() // trusts the test server's certificate
	trusted.Timeout = httpClient.Timeout
	httpClient = trusted
	u, err = Auth(authstNewTok)
	if assert.NoError(t, err) && assert.NotNil(t, u) {
		assert.Equal(t, "authst_user", u.Username)
	}
}
