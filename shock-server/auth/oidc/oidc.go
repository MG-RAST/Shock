// Package oidc authenticates requests carrying an OpenID Connect ID token,
// e.g. from Google ("Authorization: Bearer <id token>" or "OAuth <id token>").
//
// [Auth] oidc_providers names the providers. A token is verified here against
// the provider's published RSA keys; it is not sent anywhere. The user is
// "<sub>@<label>": sub is the provider's permanent id of the account, label
// the configured name of the provider. Email addresses are never used, since
// they can change and be given to another person.
package oidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// ErrNotOIDC means the header does not carry an ID token of a configured
// provider, so another auth method may handle it.
var ErrNotOIDC = errors.New("(oidc) not an ID token of a configured provider")

// clockSkew is how far the provider's clock may be ahead of ours.
const clockSkew = 2 * time.Minute

const googleIssuer = "https://accounts.google.com"

var (
	labelRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// subRe limits sub to characters allowed in an owner name (POST /node
	// owner=...); the length leaves room for "@<label>"
	subRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,94}$`)
)

// provider is one entry of oidc_providers.
type provider struct {
	label   string
	issuer  string
	clients []string // accepted audiences
	keys    *keySet
}

// providers is set at startup by Configure, by "iss" claim.
var providers = map[string]*provider{}

// lookupUser is replaced by tests.
var lookupUser = user.LookupUuid

// Configure sets the providers from list: comma-separated entries
// "<label> <issuer URL> <client id> [<client id> ...]". On an error nothing
// is changed. It makes no network call.
func Configure(list string) error {
	m := map[string]*provider{}
	labels := map[string]bool{}
	for _, entry := range strings.Split(list, ",") {
		f := strings.Fields(entry)
		if len(f) == 0 {
			continue
		}
		if len(f) < 3 {
			return fmt.Errorf("oidc_providers: %q: want \"<label> <issuer URL> <client id> ...\"", strings.TrimSpace(entry))
		}
		label, issuer := f[0], f[1]
		if !labelRe.MatchString(label) || label == "bvbrc" {
			return fmt.Errorf("oidc_providers: invalid label %q", label)
		}
		if !allowedURL(issuer) {
			return fmt.Errorf("oidc_providers: issuer %q is not an https URL", issuer)
		}
		if labels[label] || m[issuer] != nil {
			return fmt.Errorf("oidc_providers: label %q or issuer %q given twice", label, issuer)
		}
		labels[label] = true
		m[issuer] = &provider{label: label, issuer: issuer, clients: f[2:], keys: newKeySet(issuer)}
	}
	if p := m[googleIssuer]; p != nil {
		// Google documents both spellings of its "iss" claim
		m[strings.TrimPrefix(googleIssuer, "https://")] = p
	}
	providers = m
	return nil
}

// allowedURL reports whether s is an https URL or, for tests on one machine,
// an http URL of a loopback address.
func allowedURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		ip := net.ParseIP(u.Hostname())
		return ip != nil && ip.IsLoopback()
	}
	return false
}

// Enabled reports whether a provider is configured.
func Enabled() bool { return len(providers) > 0 }

// OwnsRealm reports whether username ends in "@<label>" of a configured
// provider. Only this package may log in such a user.
func OwnsRealm(username string) bool {
	i := strings.LastIndexByte(username, '@')
	if i < 0 {
		return false
	}
	for _, p := range providers {
		if p.label == username[i+1:] {
			return true
		}
	}
	return false
}

// Auth returns the user of a valid ID token in header and the token's expiry.
// A user without a record here is refused unless signup is true, which
// creates the record; otherwise a record exists once somebody has granted
// "<sub>@<label>" access to a node, or by account linking.
// Errors: ErrNotOIDC when the header is no ID token of a configured provider,
// else e.ErrCredentialsRejected, or an error wrapping e.ErrAuthUnavailable
// when the provider's keys or MongoDB cannot be reached.
func Auth(header string, signup bool) (*user.User, time.Time, error) {
	u, t, err := check(header)
	if err != nil {
		return nil, time.Time{}, err
	}
	if !signup {
		if _, err := lookupUser(u.Username); db.IsNotFound(err) {
			logger.Infof("(oidc) login refused: %s has no user record here (oidc_signup is off)", u.Username)
			return nil, time.Time{}, e.ErrCredentialsRejected
		} else if err != nil {
			return nil, time.Time{}, fmt.Errorf("(oidc) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
		}
	}
	if err := u.SetMongoInfo(); err != nil {
		return nil, time.Time{}, fmt.Errorf("(oidc) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
	}
	expires, _ := t.claims.time("exp")
	return u, expires, nil
}

// freshFor is how long after its issue a token can be used to link a login.
const freshFor = 10 * time.Minute

// ErrNotFresh is returned by FreshLogin for a valid token issued too long ago.
var ErrNotFresh = errors.New("the token to link must be from a login within the last 10 minutes")

// FreshLogin returns the name of the user of a valid ID token issued just
// now. It neither needs nor creates a user record. The errors are those of
// Auth, and ErrNotFresh.
func FreshLogin(header string) (*user.User, error) {
	u, t, err := check(header)
	if err != nil {
		return nil, err
	}
	if iat, _ := t.claims.time("iat"); time.Since(iat) > freshFor {
		return nil, ErrNotFresh
	}
	return u, nil
}

// check verifies the token in header and returns the name of its user.
func check(header string) (*user.User, jwt, error) {
	scheme, token, found := strings.Cut(header, " ")
	if !found || !(strings.EqualFold(scheme, "bearer") || strings.EqualFold(scheme, "oauth")) {
		return nil, jwt{}, ErrNotOIDC
	}
	t, ok := parse(strings.TrimSpace(token))
	if !ok {
		return nil, jwt{}, ErrNotOIDC
	}
	p := providers[t.claims.str("iss")]
	if p == nil {
		return nil, jwt{}, ErrNotOIDC
	}
	if err := p.verify(t, time.Now()); err != nil {
		if errors.Is(err, e.ErrAuthUnavailable) {
			return nil, jwt{}, err
		}
		logger.Infof("(oidc) %s token refused: %s", p.label, err.Error())
		return nil, jwt{}, e.ErrCredentialsRejected
	}

	return &user.User{Username: t.claims.str("sub") + "@" + p.label, Fullname: displayName(t.claims.str("name"))}, t, nil
}

// displayName shortens the free-text name of an account.
func displayName(s string) string {
	if !utf8.ValidString(s) {
		return ""
	}
	if r := []rune(s); len(r) > 100 {
		return string(r[:100])
	}
	return s
}

// object is a JSON object whose member names are compared exactly (decoding
// into a struct would also accept "ISS" for "iss").
type object map[string]json.RawMessage

func (o object) str(name string) (s string) {
	if json.Unmarshal(o[name], &s) != nil {
		return ""
	}
	return s
}

// time returns the NumericDate name; ok is false if it is missing or no
// number of a sensible size.
func (o object) time(name string) (t time.Time, ok bool) {
	raw, has := o[name]
	if !has || string(raw) == "null" {
		return t, false
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil || f < 0 || f > 1e11 {
		return t, false
	}
	return time.Unix(int64(f), 0), true
}

// strings returns a claim that is a string or a list of strings.
func (o object) strings(name string) (l []string) {
	if s := o.str(name); s != "" {
		return []string{s}
	}
	if json.Unmarshal(o[name], &l) != nil {
		return nil
	}
	return l
}

type jwt struct {
	header, claims object
	signed         string // the bytes under the signature
	sig            []byte
}

// parse splits a compact JWT. Nothing in it is verified.
func parse(token string) (t jwt, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return t, false
	}
	b64 := base64.RawURLEncoding.Strict()
	for i, dst := range []*object{&t.header, &t.claims} {
		b, err := b64.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, dst) != nil || *dst == nil {
			return t, false
		}
	}
	var err error
	if t.sig, err = b64.DecodeString(parts[2]); err != nil {
		return t, false
	}
	t.signed = parts[0] + "." + parts[1]
	return t, true
}

// verify checks t, whose "iss" is p's. The cheap checks
// come first, so a token that cannot be valid causes no key fetch.
func (p *provider) verify(t jwt, now time.Time) error {
	// the algorithm is fixed; the token does not choose it
	if alg := t.header.str("alg"); alg != "RS256" {
		return fmt.Errorf("alg %.20q is not RS256", alg)
	}
	if _, has := t.header["crit"]; has {
		return errors.New("unsupported crit header")
	}
	// an access token of the same issuer ("at+jwt") is not an ID token
	if _, has := t.header["typ"]; has && !strings.EqualFold(t.header.str("typ"), "JWT") {
		return errors.New("typ is not JWT")
	}
	kid := t.header.str("kid")
	if kid == "" {
		return errors.New("no kid")
	}

	// made for one of our clients, and for nobody else
	aud := t.claims.strings("aud")
	if len(aud) != 1 || !slices.Contains(p.clients, aud[0]) {
		return errors.New("aud is not exactly one of the configured client ids")
	}
	// requested by one of our clients: a Google service account can obtain a
	// token with any aud, and is named in azp
	if _, has := t.claims["azp"]; has && !slices.Contains(p.clients, t.claims.str("azp")) {
		return errors.New("azp is not a configured client id")
	}
	if !subRe.MatchString(t.claims.str("sub")) {
		return errors.New("missing or unsupported sub")
	}
	if expires, ok := t.claims.time("exp"); !ok || !now.Before(expires) {
		return errors.New("expired or no exp")
	}
	if iat, ok := t.claims.time("iat"); !ok || iat.After(now.Add(clockSkew)) {
		return errors.New("no iat, or issued in the future")
	}
	if _, has := t.claims["nbf"]; has {
		if nbf, ok := t.claims.time("nbf"); !ok || nbf.After(now.Add(clockSkew)) {
			return errors.New("not valid yet")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key, err := p.keys.get(ctx, kid)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(t.signed))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], t.sig) != nil {
		return errors.New("bad signature")
	}
	return nil
}
