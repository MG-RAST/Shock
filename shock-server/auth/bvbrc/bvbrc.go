// Package bvbrc authenticates requests carrying a signed BV-BRC token.
//
// The token is verified offline against the issuer's RSA public key
// (verify.go, copied from GoWe), so a client cannot claim another user's
// name. Accepted headers: "Authorization: OAuth <token>" (what GoWe sends)
// and "Authorization: Bearer <token>".
package bvbrc

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// ErrNotBVBRC means the header does not carry a BV-BRC token, so another
// auth method may handle it.
var ErrNotBVBRC = errors.New("(bvbrc) not a BV-BRC token")

// verifier checks token signatures. Tests replace it with one that trusts a
// local key server (WithAllowlist).
var verifier = NewVerifier()

// SetVerifier replaces the verifier. For tests only.
func SetVerifier(v *Verifier) { verifier = v }

// SetIssuers makes Auth accept only tokens signed by the issuers in list, a
// comma-separated list of https key URLs ([Auth] bvbrc_issuers). It fails,
// changing nothing, when list is empty or has an entry that is not such a URL.
// A token's SigningSubject must equal an entry byte for byte, so spellings
// that no token uses (spaces, upper case scheme, slash at the end) are errors.
// (WithAllowlist's "for tests only" note is from GoWe, which has no setting.)
func SetIssuers(list string) error {
	var urls []string
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		p, err := url.Parse(s)
		if err != nil || !strings.HasPrefix(s, "https://") || p.Host == "" || p.User != nil ||
			strings.ContainsAny(s, " \t") || p.Path == "" || strings.HasSuffix(p.Path, "/") {
			return fmt.Errorf("bvbrc_issuers: %q is not the https URL of a public key", s)
		}
		urls = append(urls, s)
	}
	if len(urls) == 0 {
		return errors.New("bvbrc_issuers: no issuer given")
	}
	verifier = NewVerifier(WithAllowlist(urls...))
	return nil
}

// Auth returns the user named by a valid BV-BRC token in header and the
// token's expiry. Errors: ErrNotBVBRC when the header is not a BV-BRC token,
// e.ErrInvalidCredentials when no pinned issuer can be read from it
// (malformed, or issuer not pinned), e.ErrCredentialsRejected for a token
// naming a BV-BRC issuer that is not accepted here, and, only for a token of
// a pinned issuer, e.ErrCredentialsRejected when it fails verification and an
// error wrapping e.ErrAuthUnavailable when the issuer key or MongoDB fails.
func Auth(header string) (*user.User, time.Time, error) {
	token, ok := tokenFromHeader(header)
	if !ok {
		return nil, time.Time{}, ErrNotBVBRC
	}
	v := verifier
	issuer := issuerOf(token)
	if _, pinned := v.allowlist[issuer]; !pinned {
		if slices.Contains(DefaultSigningSubjects, issuer) {
			// a BV-BRC server that bvbrc_issuers leaves out: the
			// token is BV-BRC's, so do not pass it on
			return nil, time.Time{}, e.ErrCredentialsRejected
		}
		// no pinned issuer: another method may know the token
		return nil, time.Time{}, e.ErrInvalidCredentials
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vt, err := v.Verify(ctx, token)
	if err != nil {
		if errors.Is(err, ErrIssuerNotAllowed) {
			// not from a pinned issuer: another method may know it
			return nil, time.Time{}, e.ErrInvalidCredentials
		}
		if errors.Is(err, ErrTokenInvalid) {
			return nil, time.Time{}, e.ErrCredentialsRejected
		}
		return nil, time.Time{}, fmt.Errorf("(bvbrc) %w: %w", e.ErrAuthUnavailable, err)
	}
	// BV-BRC usernames always carry a realm ("name@bvbrc"); names without
	// one are reserved for Shock service accounts.
	if !strings.Contains(vt.Username, "@") {
		return nil, time.Time{}, e.ErrCredentialsRejected
	}
	u := &user.User{Username: vt.Username}
	if err := u.SetMongoInfo(); err != nil {
		return nil, time.Time{}, fmt.Errorf("(bvbrc) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
	}
	return u, vt.Expiry, nil
}

// issuerOf returns the SigningSubject of token, read the way Verify reads it,
// or "" if there is none. It makes no network call.
func issuerOf(token string) string {
	payload, _, err := splitSignedPayload(token)
	if err != nil {
		return ""
	}
	return parseFieldsFirstWins(payload)["SigningSubject"]
}

// tokenFromHeader extracts the token from "OAuth <token>" or
// "Bearer <token>" (scheme case-insensitive) if it looks like a signed
// BV-BRC token.
func tokenFromHeader(header string) (string, bool) {
	scheme, token, found := strings.Cut(header, " ")
	if !found {
		return "", false
	}
	switch strings.ToLower(scheme) {
	case "oauth", "bearer":
	default:
		return "", false
	}
	token = strings.TrimSpace(token)
	if !strings.Contains(token, sigSeparator) {
		return "", false
	}
	return token, true
}
