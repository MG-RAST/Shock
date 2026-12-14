package bvbrc

import (
	"errors"
	"strconv"
	"testing"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// TestAuthStatusClass pins how Auth classifies failures: a token from a
// pinned issuer that fails verification is rejected by its owner (wins over
// other methods' outages), one from which no pinned issuer can be read
// (unpinned, missing, or signed part not separable) is only invalid, and a
// key server or MongoDB failure is unavailable.
func TestAuthStatusClass(t *testing.T) {
	user.MockSetMongoInfo = func(u *user.User) error { return nil }
	t.Cleanup(func() { user.MockSetMongoInfo = nil })

	priv := genKey(t)
	srv, _ := newKeyServer(t, &priv.PublicKey, modeJSON)
	defer srv.Close()
	old := verifier
	SetVerifier(NewVerifier(WithAllowlist(srv.URL)))
	t.Cleanup(func() { SetVerifier(old) })

	expiry := time.Now().Add(time.Hour)
	fields, order := standardFields("alice@bvbrc", srv.URL, expiry)
	expF, expO := standardFields("alice@bvbrc", srv.URL, time.Now().Add(-time.Minute))
	norealmF, norealmO := standardFields("gowe", srv.URL, expiry)
	otherF, otherO := standardFields("alice@bvbrc", "https://issuer.example.org/key", expiry)

	for _, c := range []struct {
		name, token string
		owner       bool
	}{
		{"bad signature", mintTestToken(t, genKey(t), fields, order), true},
		{"expired", mintTestToken(t, priv, expF, expO), true},
		{"name without realm", mintTestToken(t, priv, norealmF, norealmO), true},
		{"unpinned issuer", mintTestToken(t, priv, otherF, otherO), false},
		{"empty signature", "un=alice@bvbrc|SigningSubject=" + srv.URL + "|sig=", false},
		{"empty payload", "|sig=00ff", false},
		{"no issuer", "un=alice@bvbrc|tokenid=t|sig=00ff", false},
		{"pinned issuer, signature not hex", "un=alice@bvbrc|tokenid=t|expiry=" +
			strconv.FormatInt(expiry.Unix(), 10) + "|SigningSubject=" + srv.URL + "|sig=zz", true},
	} {
		_, _, err := Auth("OAuth " + c.token)
		if assert.Error(t, err, c.name) {
			assert.Equal(t, e.InvalidCredentials, err.Error(), c.name)
			assert.ErrorIs(t, err, e.ErrInvalidCredentials, c.name)
			assert.Equal(t, c.owner, errors.Is(err, e.ErrCredentialsRejected), c.name)
			assert.False(t, errors.Is(err, e.ErrAuthUnavailable), c.name)
		}
	}

	user.MockSetMongoInfo = func(u *user.User) error { return errors.New("server selection timeout") }
	_, _, err := Auth("OAuth " + mintTestToken(t, priv, fields, order))
	assert.ErrorIs(t, err, e.ErrAuthUnavailable, "MongoDB down")

	srv.Close() // key server down, no cached key
	SetVerifier(NewVerifier(WithAllowlist(srv.URL)))
	_, _, err = Auth("OAuth " + mintTestToken(t, priv, fields, order))
	assert.ErrorIs(t, err, e.ErrAuthUnavailable, "key server down")
	assert.False(t, errors.Is(err, e.ErrInvalidCredentials), "key server down")
}
