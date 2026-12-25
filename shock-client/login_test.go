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
	"runtime"
	"strings"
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
		claims := map[string]interface{}{"sub": "7", "name": "Ann\x1b[2J", "email": "ann@example.org", "iss": p.URL, "aud": "client-1", "nonce": p.query.Get("nonce"), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}
		b, _ := json.Marshal(claims)
		json.NewEncoder(w).Encode(map[string]string{"id_token": "h." + base64.RawURLEncoding.EncodeToString(b) + ".s", "access_token": "a"})
	})
	return p
}

// browser answers the login page: the user logs in and is sent back with extra.
// It leaves the login address alone: see TestOpenBrowser for how it is passed.
func (p *provider) browser(t *testing.T, back url.Values) func(string) {
	return func(loginURL string) {
		u, err := url.Parse(loginURL)
		assert.NoError(t, err)
		p.query = u.Query()
		assert.Equal(t, "S256", p.query.Get("code_challenge_method"))
		assert.Equal(t, "openid profile email", p.query.Get("scope"))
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
			l, err := browserLogin(ctx, p.client, 0, p.browser(t, tt.back))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.NotEmpty(t, l.Token)
			assert.Equal(t, `"Ann\x1b[2J", email "ann@example.org", id "7"`, l.Name, "control characters are quoted")
			assert.WithinDuration(t, time.Now().Add(time.Hour), l.Expires, time.Minute)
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
	load := func(server string) string {
		s, err := loadLogin(server)
		assert.NoError(t, err)
		return s
	}
	assert.Empty(t, load("https://a"))
	assert.NoError(t, deleteLogin(), "nothing to remove")
	assert.NoError(t, saveLogin(savedLogin{ShockURL: "https://a/", Token: "t", Expires: time.Now().Add(time.Hour)}))
	path, _ := configPath("login.json")
	fi, err := os.Stat(path)
	assert.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
	assert.Equal(t, "t", load("https://a"))
	assert.Empty(t, load("https://b"), "only sent to the server it was made for")
	assert.Empty(t, load("http://a"))
	assert.NoError(t, saveLogin(savedLogin{ShockURL: "https://a", Token: "t", Expires: time.Now().Add(-time.Second)}))
	_, err = loadLogin("https://a")
	assert.ErrorContains(t, err, "expired")
	assert.Empty(t, load("https://b"), "an expired login for another server does not matter")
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

// Every user of the host can read the arguments of a program. The login
// address must not be among them.
func TestOpenBrowser(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("replaces xdg-open")
	}
	dir := t.TempDir()
	out := fp.Join(dir, "args")
	assert.NoError(t, os.WriteFile(fp.Join(dir, "xdg-open"), []byte("#!/bin/sh\necho \"$*\" > "+out+".tmp && mv "+out+".tmp "+out+"\n"), 0700))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TMPDIR", dir)
	cleanup := openBrowser("https://p/auth?state=sEcret&nonce=n\"x")
	var args []byte
	for i := 0; i < 100 && len(args) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		args, _ = os.ReadFile(out)
	}
	path := strings.TrimSpace(string(args))
	assert.Equal(t, dir, fp.Dir(path))
	assert.NotContains(t, path, "sEcret")
	fi, err := os.Stat(path)
	if assert.NoError(t, err) {
		assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
	}
	page, _ := os.ReadFile(path)
	assert.Contains(t, string(page), `url=https://p/auth?state=sEcret&amp;nonce=n&#34;x"`)
	cleanup()
	assert.NoFileExists(t, path)
}

func TestGetUserInfoScheme(t *testing.T) {
	file := fp.Join(t.TempDir(), "tok")
	assert.NoError(t, os.WriteFile(file, []byte("filetoken\n"), 0600))
	tests := []struct {
		command, envToken, envBearer string
		args                         []string
		token, scheme                string
	}{
		{"get", "", "", nil, "", "mgrast"},
		{"get", "e", "", nil, "e", "mgrast"},
		{"get", "e", "B", nil, "e", "B"},
		{"get", "e", "", []string{"--token_file=" + file}, "filetoken", "OAuth"},
		{"get", "", "", []string{"--token_file=" + file, "--bearer=mgrast"}, "filetoken", "mgrast"},
		{"get", "", "", []string{"--token_file=" + file, "--token=t"}, "t", "mgrast"},
		{"get", "shockkey_1", "", nil, "shockkey_1", "Bearer"},
		{"link", "e", "", nil, "e", "OAuth"},
		{"link", "", "", []string{"--token=t", "--bearer=Bearer"}, "t", "Bearer"},
	}
	for _, tt := range tests {
		t.Setenv("TOKEN", tt.envToken)
		t.Setenv("BEARER", tt.envBearer)
		flags = setFlags()
		assert.NoError(t, flags.Parse(tt.args))
		_, tkn, scheme := getUserInfo(tt.command)
		assert.Equal(t, tt.token, tkn, "%+v", tt)
		assert.Equal(t, tt.scheme, scheme, "%+v", tt)
	}
}

func TestLoginServerMustBeNamed(t *testing.T) {
	t.Setenv("SHOCK_URL", "")
	flags = setFlags()
	assert.NoError(t, flags.Parse(nil))
	assert.Error(t, loginServer("http://localhost:7445"))
	assert.NoError(t, flags.Parse([]string{"--shock_url=http://localhost:7445"}))
	assert.NoError(t, loginServer("http://localhost:7445"))
}

func TestLinkError(t *testing.T) {
	assert.ErrorContains(t, linkError(&sc.APIError{StatusCode: 400}), "account_links")
	assert.NotContains(t, linkError(&sc.APIError{StatusCode: 409}).Error(), "account_links")
}

func TestCreateKey(t *testing.T) {
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST /user/keys?days=9&name=my+laptop&read_only=true", r.Method+" "+r.URL.String())
		w.WriteHeader(status)
		if status == 200 {
			io.WriteString(w, `{"status":200,"data":{"id":"i1","key":"shockkey_1"},"error":null}`)
		} else {
			io.WriteString(w, `{"status":400,"data":null,"error":["no"]}`)
		}
	}))
	defer srv.Close()
	client, days, readOnly = sc.New(srv.URL), 9, true
	defer func() { client, days, readOnly = nil, 0, false }()

	path := fp.Join(t.TempDir(), "key")
	k, err := createKey(context.Background(), "my laptop", path)
	assert.NoError(t, err)
	assert.Equal(t, "i1", k.ID)
	assert.Empty(t, k.Key)
	b, _ := os.ReadFile(path)
	assert.Equal(t, "shockkey_1\n", string(b))
	fi, _ := os.Stat(path)
	assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
	_, err = createKey(context.Background(), "my laptop", path)
	assert.ErrorIs(t, err, os.ErrExist)

	status = 400
	_, err = createKey(context.Background(), "my laptop", path+"2")
	assert.Error(t, err)
	assert.NoFileExists(t, path+"2")
}
