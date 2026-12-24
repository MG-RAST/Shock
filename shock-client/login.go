package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	fp "path/filepath"
	"runtime"
	"strings"
	"time"

	sc "github.com/MG-RAST/Shock/clients/shock-go"
)

// Login with an OpenID Connect provider such as Google, as described for
// desktop applications: the browser shows the provider's login page and is
// sent back to a port of this program on the loopback address, with a code
// that only this program can exchange for the ID token (PKCE).

const (
	defaultIssuer = "https://accounts.google.com"
	loginTimeout  = 5 * time.Minute
)

// oidcClient is what the provider knows this program as.
type oidcClient struct {
	Issuer string `json:"issuer"`
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
}

// readOIDCClient reads the JSON file the Google console offers for a client of
// type "Desktop app", or one with issuer, client_id and client_secret.
func readOIDCClient(path string) (c oidcClient, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("client file: %w", err)
	}
	f := struct {
		oidcClient
		Installed *oidcClient     `json:"installed"`
		Web       json.RawMessage `json:"web"`
	}{}
	if err := json.Unmarshal(b, &f); err != nil {
		return c, fmt.Errorf("client file %s: %w", path, err)
	}
	c = f.oidcClient
	if f.Installed != nil {
		c = *f.Installed
	} else if f.Web != nil {
		return c, fmt.Errorf("client file %s is for a client of type \"Web application\"; \"Desktop app\" is needed", path)
	}
	if c.ID == "" {
		return c, fmt.Errorf("client file %s has no client_id", path)
	}
	if c.Issuer == "" {
		c.Issuer = defaultIssuer
	}
	return c, nil
}

// noRedirects is used for everything sent to the provider by this program.
var noRedirects = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type endpoints struct {
	Issuer string `json:"issuer"`
	Auth   string `json:"authorization_endpoint"`
	Token  string `json:"token_endpoint"`
}

func discover(ctx context.Context, issuer string) (ep endpoints, err error) {
	if !secureURL(issuer) {
		return ep, fmt.Errorf("issuer %q is not an https URL", issuer)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return ep, err
	}
	if err := doJSON(req, &ep); err != nil {
		return ep, fmt.Errorf("login provider: %w", err)
	}
	if ep.Issuer != issuer {
		return ep, fmt.Errorf("login provider calls itself %q, not %q", ep.Issuer, issuer)
	}
	if !secureURL(ep.Auth) || !secureURL(ep.Token) {
		return ep, errors.New("login provider lists endpoints that are not https URLs")
	}
	return ep, nil
}

// secureURL reports whether s is an https URL, or an http URL of this host.
func secureURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback())
}

func doJSON(req *http.Request, dst interface{}) error {
	res, err := noRedirects.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		json.Unmarshal(b, &e)
		return errors.New(strings.TrimSpace(fmt.Sprintf("%s answered %s %s %s", req.URL.Host, res.Status, e.Error, e.Description)))
	}
	return json.Unmarshal(b, dst)
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// idLogin is a login made with the provider.
type idLogin struct {
	Token   string
	Expires time.Time
	Name    string // as shown to the user: name and email address
}

// browserLogin runs the login. show is called with the address of the login
// page. Whoever learns that address while the login waits can complete it with
// an account of their own, so it must not become visible to other users.
func browserLogin(ctx context.Context, c oidcClient, port int, show func(loginURL string)) (login idLogin, err error) {
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	ep, err := discover(ctx, c.Issuer)
	if err != nil {
		return login, err
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return login, err
	}
	state, nonce, verifier := randomToken(), randomToken(), randomToken()
	redirect := "http://" + l.Addr().String() + "/callback"

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// anything without our state was not caused by this login
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "This page does not belong to the login that is waiting.", http.StatusBadRequest)
			return
		}
		res := result{code: q.Get("code")}
		msg := "Login received. You can close this page and go back to the terminal."
		if res.code == "" {
			res.err = fmt.Errorf("login refused by the provider: %q", q.Get("error"))
			msg = "The login did not succeed. See the terminal."
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, msg)
		select {
		case results <- res:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(l)
	defer func() {
		// let the browser get its answer
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()

	challenge := sha256.Sum256([]byte(verifier))
	u, err := url.Parse(ep.Auth)
	if err != nil {
		return login, err
	}
	q := u.Query()
	for k, v := range map[string]string{
		"response_type":         "code",
		"client_id":             c.ID,
		"redirect_uri":          redirect,
		"scope":                 "openid profile email",
		"state":                 state,
		"nonce":                 nonce,
		"code_challenge":        base64.RawURLEncoding.EncodeToString(challenge[:]),
		"code_challenge_method": "S256",
		"prompt":                "select_account",
	} {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	show(u.String())

	var res result
	select {
	case <-ctx.Done():
		return login, errors.New("no login within " + loginTimeout.String())
	case res = <-results:
	}
	if res.err != nil {
		return login, res.err
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {redirect},
		"client_id":     {c.ID},
		"code_verifier": {verifier},
	}
	if c.Secret != "" {
		form.Set("client_secret", c.Secret)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", ep.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return login, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// access and refresh tokens are not wanted and dropped here
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	if err := doJSON(req, &tokens); err != nil {
		return login, fmt.Errorf("login provider: %w", err)
	}
	return checkIDToken(tokens.IDToken, c, nonce)
}

// checkIDToken checks that the token is the answer to this login. The
// signature is left to the Shock server: the token came straight from the
// provider over TLS (OpenID Connect Core 3.1.3.7).
func checkIDToken(token string, c oidcClient, nonce string) (login idLogin, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return login, errors.New("login provider sent no ID token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return login, errors.New("login provider sent an unreadable ID token")
	}
	var claims struct {
		Iss   string      `json:"iss"`
		Aud   interface{} `json:"aud"`
		Nonce string      `json:"nonce"`
		Exp   float64     `json:"exp"`
		Sub   string      `json:"sub"`
		Name  string      `json:"name"`
		Email string      `json:"email"`
	}
	if err := json.Unmarshal(b, &claims); err != nil {
		return login, errors.New("login provider sent an unreadable ID token")
	}
	aud, _ := claims.Aud.(string)
	if l, ok := claims.Aud.([]interface{}); ok && len(l) == 1 {
		aud, _ = l[0].(string)
	}
	sameIssuer := claims.Iss == c.Issuer || c.Issuer == defaultIssuer && "https://"+claims.Iss == defaultIssuer
	if !sameIssuer || aud != c.ID || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		return login, errors.New("the ID token is not the answer to this login")
	}
	return idLogin{
		Token:   token,
		Expires: time.Unix(int64(claims.Exp), 0),
		Name:    fmt.Sprintf("%q, email %q, id %q", claims.Name, claims.Email, claims.Sub),
	}, nil
}

// openBrowser shows the login address and tries to open it. Program arguments
// can be read by every user of the host, so the browser is given a private
// file that leads to the address. The returned function removes it.
func openBrowser(loginURL string) (cleanup func()) {
	fmt.Fprintf(os.Stderr, "Log in with your browser. If it does not open, use this address (do not share it):\n\n%s\n\n", loginURL)
	cleanup = func() {}
	if noBrowser {
		return
	}
	f, err := os.CreateTemp("", "shock-login-*.html") // mode 0600
	if err != nil {
		return
	}
	cleanup = func() { os.Remove(f.Name()) }
	a := html.EscapeString(loginURL)
	_, err = fmt.Fprintf(f, `<!DOCTYPE html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=%s"><a href="%s">Log in</a>`, a, a)
	if cerr := f.Close(); err != nil || cerr != nil {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", f.Name())
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", f.Name())
	default:
		cmd = exec.Command("xdg-open", f.Name())
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
	return
}

// savedLogin is the file "login" leaves for the other commands.
type savedLogin struct {
	ShockURL string    `json:"shock_url"`
	Token    string    `json:"token"`
	Expires  time.Time `json:"expires"`
}

// configPath returns the path of a file in this program's directory below the
// user's configuration directory.
func configPath(name string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return fp.Join(dir, "shock-client", name), nil
}

func saveLogin(s savedLogin) error {
	path, err := configPath("login.json")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(fp.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(fp.Dir(path), ".login-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// loadLogin returns the saved token if it is for this server. A token is
// never sent to another one. An expired login is an error: going on without
// it could create nodes that belong to nobody.
func loadLogin(shockURL string) (string, error) {
	path, err := configPath("login.json")
	if err != nil {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	var s savedLogin
	if json.Unmarshal(b, &s) != nil || !sameServer(s.ShockURL, shockURL) {
		return "", nil
	}
	if time.Now().After(s.Expires) {
		return "", errors.New("your login has expired: run \"shock-client login\" again, or \"shock-client logout\" to go on without one")
	}
	return s.Token, nil
}

func sameServer(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func deleteLogin() error {
	path, err := configPath("login.json")
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// startLogin runs a new login in the browser. It is not saved yet.
func startLogin(ctx context.Context) (login idLogin, err error) {
	path := clientFile
	if path == "" {
		if path, err = configPath("client.json"); err != nil {
			return login, err
		}
	}
	c, err := readOIDCClient(path)
	if err != nil {
		return login, err
	}
	cleanup := func() {}
	defer func() { cleanup() }()
	return browserLogin(ctx, c, loginPort, func(u string) { cleanup = openBrowser(u) })
}

// keepLogin saves a login the server at shockURL has accepted.
func keepLogin(shockURL string, l idLogin) error {
	if err := saveLogin(savedLogin{ShockURL: shockURL, Token: l.Token, Expires: l.Expires}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Logged in until %s.\n", l.Expires.Local().Format("15:04"))
	if os.Getenv("TOKEN") != "" {
		fmt.Fprintln(os.Stderr, "Note: the environment variable TOKEN is set. It is used instead of this login.")
	}
	return nil
}

// loginServer checks, before any credential is sent, that the user named the
// server: on a shared host anybody can listen on the default address.
func loginServer(shockURL string) error {
	named := os.Getenv("SHOCK_URL") != ""
	flags.Visit(func(f *flag.Flag) { named = named || f.Name == "shock_url" })
	if !named {
		return errors.New("name the server to log in to: --shock_url or env SHOCK_URL")
	}
	fmt.Fprintf(os.Stderr, "Shock server: %s\n", shockURL)
	if !secureURL(shockURL) {
		fmt.Fprintln(os.Stderr, "Warning: the connection to it is not encrypted. Others on the network could read your login.")
	}
	return nil
}

// confirm asks a question on the terminal; anything but yes is a no.
func confirm(question string) bool {
	fmt.Fprint(os.Stderr, question+" [y/N] ")
	var answer string
	fmt.Fscanln(os.Stdin, &answer)
	answer = strings.ToLower(answer)
	return answer == "y" || answer == "yes"
}

// linkError explains the answer of a server without account_links: to Shock an
// unknown path is a bad request.
func linkError(err error) error {
	var ae *sc.APIError
	if errors.As(err, &ae) && (ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusNotFound) {
		return fmt.Errorf("%w\nThis server probably does not link logins (account_links is off)", err)
	}
	return err
}
