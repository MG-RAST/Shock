package bvbrc

import (
	"testing"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// Uses the helpers from verify_test.go (copied from GoWe).
func TestAuthHeader(t *testing.T) {
	user.MockSetMongoInfo = func(u *user.User) error { u.Uuid = "uuid-" + u.Username; return nil }
	t.Cleanup(func() { user.MockSetMongoInfo = nil })

	priv := genKey(t)
	srv, _ := newKeyServer(t, &priv.PublicKey, modeJSON)
	defer srv.Close()
	old := verifier
	SetVerifier(NewVerifier(WithAllowlist(srv.URL)))
	t.Cleanup(func() { SetVerifier(old) })

	expiry := time.Now().Add(time.Hour).Truncate(time.Second)
	fields, order := standardFields("alice@bvbrc", srv.URL, expiry)
	tok := mintTestToken(t, priv, fields, order)

	for _, h := range []string{"OAuth " + tok, "Bearer " + tok, "oauth " + tok} {
		u, exp, err := Auth(h)
		if err != nil || u == nil || u.Username != "alice@bvbrc" || u.Uuid != "uuid-alice@bvbrc" || !exp.Equal(expiry) {
			t.Errorf("Auth(%.12q...) = %+v, %v, %v", h, u, exp, err)
		}
	}

	// signed by another key: bad credentials
	other := genKey(t)
	forged := mintTestToken(t, other, fields, order)
	if _, _, err := Auth("OAuth " + forged); err == nil || err.Error() != e.InvalidCredentials {
		t.Errorf("forged token: err = %v, want %s", err, e.InvalidCredentials)
	}

	// expired: bad credentials
	ef, eo := standardFields("alice@bvbrc", srv.URL, time.Now().Add(-time.Minute))
	if _, _, err := Auth("OAuth " + mintTestToken(t, priv, ef, eo)); err == nil || err.Error() != e.InvalidCredentials {
		t.Errorf("expired token: err = %v, want %s", err, e.InvalidCredentials)
	}

	// a validly signed name without a realm is reserved for service accounts
	nf, no := standardFields("gowe", srv.URL, expiry)
	if _, _, err := Auth("OAuth " + mintTestToken(t, priv, nf, no)); err == nil || err.Error() != e.InvalidCredentials {
		t.Errorf("realm-less name: err = %v, want %s", err, e.InvalidCredentials)
	}

	// not a BV-BRC token: left to other methods
	for _, h := range []string{"Basic YTpi", "OAuth sometoken", "Bearer shocksvc_x", tok, "Token " + tok} {
		if _, _, err := Auth(h); err != ErrNotBVBRC {
			t.Errorf("Auth(%.16q...) err = %v, want ErrNotBVBRC", h, err)
		}
	}
}

func TestAuthKeyUnavailable(t *testing.T) {
	priv := genKey(t)
	srv, _ := newKeyServer(t, &priv.PublicKey, modeJSON)
	url := srv.URL
	srv.Close() // key server down
	old := verifier
	SetVerifier(NewVerifier(WithAllowlist(url)))
	t.Cleanup(func() { SetVerifier(old) })

	fields, order := standardFields("alice@bvbrc", url, time.Now().Add(time.Hour))
	_, _, err := Auth("OAuth " + mintTestToken(t, priv, fields, order))
	if err == nil || err.Error() == e.InvalidCredentials || err == ErrNotBVBRC {
		t.Errorf("key server down: err = %v, want a key-unavailable error", err)
	}
}
