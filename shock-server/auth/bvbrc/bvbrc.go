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

// Auth returns the user named by a valid BV-BRC token in header and the
// token's expiry. Errors: ErrNotBVBRC when the header is not a BV-BRC token,
// e.ErrInvalidCredentials when no pinned issuer can be read from it
// (malformed, or issuer not pinned), and, only for a token of a pinned
// issuer, e.ErrCredentialsRejected when it fails verification and an error
// wrapping e.ErrAuthUnavailable when the issuer key or MongoDB fails.
func Auth(header string) (*user.User, time.Time, error) {
	token, ok := tokenFromHeader(header)
	if !ok {
		return nil, time.Time{}, ErrNotBVBRC
	}
	v := verifier
	if !v.issuerPinned(token) {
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

// issuerPinned reports whether the SigningSubject of token, read the way
// Verify reads it, is in v's allow-list. It makes no network call.
func (v *Verifier) issuerPinned(token string) bool {
	payload, _, err := splitSignedPayload(token)
	if err != nil {
		return false
	}
	_, ok := v.allowlist[parseFieldsFirstWins(payload)["SigningSubject"]]
	return ok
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
