package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	fp "path/filepath"
	"testing"
	"time"

	sc "github.com/MG-RAST/Shock/clients/shock-go"
	"github.com/stretchr/testify/assert"
)

// provider simulates an OpenID Connect provider for one login.
type provider struct {
	*httptest.Server
	client oidcClient
	claims map[string]interface{} // override the claims of the ID token
	issuer string                 // overrides the issuer in the discovery document
	query  url.Values             // of the login page
}

func newProvider(t *testing.T) *provider {
	p := &provider{claims: map[string]interface{}{}}
	mux := http.NewServeMux()
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	p.client = oidcClient{Issuer: p.URL, ID: "client-1", Secret: "s3"}
	p.issuer = p.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(endpoints{Issuer: p.issuer, Auth: p.URL + "/auth", Token: p.URL + "/token"})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if r.PostFormValue("code") != "c0de" || r.PostFormValue("client_secret") != "s3" ||
			r.PostFormValue("client_id") != "client-1" || r.PostFormValue("grant_type") != "authorization_code" ||
			r.PostFormValue("redirect_uri") != p.query.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != p.query.Get("code_challenge") {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		claims := map[string]interface{}{"iss": p.URL, "aud": "client-1", "nonce": p.query.Get("nonce"), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}
		b, _ := json.Marshal(claims)
		json.NewEncoder(w).Encode(map[string]string{"id_token": "h." + base64.RawURLEncoding.EncodeToString(b) + ".s", "access_token": "a"})
	})
	return p
}

// browser answers the login page: the user logs in and is sent back with extra.
func (p *provider) browser(t *testing.T, back url.Values) func(string) {
	return func(loginURL string) {
		u, err := url.Parse(loginURL)
		assert.NoError(t, err)
		p.query = u.Query()
		assert.Equal(t, "S256", p.query.Get("code_challenge_method"))
		assert.Equal(t, "openid profile", p.query.Get("scope"))
		if !back.Has("state") {
			back.Set("state", p.query.Get("state"))
		}
		go func() {
			// a page that guesses the port has no state and changes nothing
			res, err := http.Get(p.query.Get("redirect_uri") + "?code=evil&state=x")
			if assert.NoError(t, err) {
				res.Body.Close()
				assert.Equal(t, http.StatusBadRequest, res.StatusCode)
			}
			if res, err = http.Get(p.query.Get("redirect_uri") + "?" + back.Encode()); assert.NoError(t, err) {
				res.Body.Close()
			}
		}()
	}
}

func TestBrowserLogin(t *testing.T) {
	tests := []struct {
		name    string
		change  func(p *provider)
		back    url.Values
		wantErr string
	}{
		{name: "ok", back: url.Values{"code": {"c0de"}}},
		{name: "single audience as list", change: func(p *provider) { p.claims["aud"] = []string{"client-1"} }, back: url.Values{"code": {"c0de"}}},
		{name: "refused by the user", back: url.Values{"error": {"access_denied"}}, wantErr: "access_denied"},
		{name: "wrong code", back: url.Values{"code": {"other"}}, wantErr: "invalid_grant"},
		{name: "other nonce", change: func(p *provider) { p.claims["nonce"] = "x" }, back: url.Values{"code": {"c0de"}}, wantErr: "not the answer"},
		{name: "other audience", change: func(p *provider) { p.claims["aud"] = "client-2" }, back: url.Values{"code": {"c0de"}}, wantErr: "not the answer"},
		{name: "two audiences", change: func(p *provider) { p.claims["aud"] = []string{"client-1", "client-2"} }, back: url.Values{"code": {"c0de"}}, wantErr: "not the answer"},
		{name: "other issuer in token", change: func(p *provider) { p.claims["iss"] = "https://x" }, back: url.Values{"code": {"c0de"}}, wantErr: "not the answer"},
		{name: "other issuer in discovery", change: func(p *provider) { p.issuer = "https://x" }, wantErr: "calls itself"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newProvider(t)
			if tt.change != nil {
				tt.change(p)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tkn, expires, err := browserLogin(ctx, p.client, 0, p.browser(t, tt.back))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.NotEmpty(t, tkn)
			assert.WithinDuration(t, time.Now().Add(time.Hour), expires, time.Minute)
		})
	}
}

func TestSecureURL(t *testing.T) {
	for s, want := range map[string]bool{
		"https://accounts.google.com": true, "http://127.0.0.1:7461": true, "http://localhost:1": true, "http://[::1]:1": true,
		"http://example.org": false, "http://127.0.0.1.example.org": false, "ftp://127.0.0.1": false, "x": false,
	} {
		assert.Equal(t, want, secureURL(s), s)
	}
}

func TestReadOIDCClient(t *testing.T) {
	for content, want := range map[string]oidcClient{
		`{"installed":{"client_id":"a","client_secret":"b","token_uri":"https://x"}}`: {Issuer: defaultIssuer, ID: "a", Secret: "b"},
		`{"issuer":"https://i","client_id":"a"}`:                                      {Issuer: "https://i", ID: "a"},
		`{"web":{"client_id":"a","client_secret":"b"}}`:                               {},
		`{}`: {},
		`x`:  {},
	} {
		path := fp.Join(t.TempDir(), "c.json")
		assert.NoError(t, os.WriteFile(path, []byte(content), 0600))
		c, err := readOIDCClient(path)
		assert.Equal(t, want == oidcClient{}, err != nil, content)
		if err == nil {
			assert.Equal(t, want, c)
		}
	}
}

func TestSavedLogin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	assert.Empty(t, loadLogin("https://a"))
	assert.NoError(t, deleteLogin(), "nothing to remove")
	assert.NoError(t, saveLogin(savedLogin{ShockURL: "https://a/", Token: "t", Expires: time.Now().Add(time.Hour)}))
	path, _ := configPath("login.json")
	fi, err := os.Stat(path)
	assert.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
	assert.Equal(t, "t", loadLogin("https://a"))
	assert.Empty(t, loadLogin("https://b"), "only sent to the server it was made for")
	assert.Empty(t, loadLogin("http://a"))
	assert.NoError(t, saveLogin(savedLogin{ShockURL: "https://a", Token: "t", Expires: time.Now().Add(-time.Second)}))
	assert.Empty(t, loadLogin("https://a"), "expired")
	assert.NoError(t, deleteLogin())
	assert.NoFileExists(t, path)
}

func TestLinkLoginHeaders(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect followed")
	}))
	defer other.Close()
	redirect := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirect {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		link := r.Header.Get("Link-Authorization")
		if r.Method == "POST" {
			assert.Equal(t, "/user/links", r.URL.Path)
			assert.Equal(t, "Bearer idt", link)
		} else {
			assert.Empty(t, link, "only sent when linking")
		}
		assert.Equal(t, "OAuth main", r.Header.Get("Authorization"))
		io.WriteString(w, `{"status":200,"data":{"username":"u@bvbrc","linked":["1@google"]},"error":null}`)
	}))
	defer srv.Close()
	c := sc.New(srv.URL, sc.WithToken("main"))
	a, err := c.LinkLogin(context.Background(), "idt")
	assert.NoError(t, err)
	assert.Equal(t, []string{"1@google"}, a.Linked)
	_, err = c.GetAccount(context.Background())
	assert.NoError(t, err)
	redirect = true
	_, err = c.LinkLogin(context.Background(), "idt")
	assert.Error(t, err)
}
