package bvbrc

import (
	"errors"
	"testing"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/stretchr/testify/assert"
)

func TestSetIssuers(t *testing.T) {
	old := verifier
	t.Cleanup(func() { SetVerifier(old) })

	for _, bad := range []string{"", " , ", "http://user.bv-brc.org/public_key", "user.bv-brc.org/public_key",
		"https:///public_key", "https://user.bv-brc.org/public_key/", "HTTPS://user.bv-brc.org/public_key",
		"https://user.bv-brc.org", "https://user.bv-brc.org/public_key https://user.patricbrc.org/public_key", "https://a@user.bv-brc.org/k", "https://user.bv-brc.org/public_key,ftp://x/y"} {
		assert.Error(t, SetIssuers(bad), bad)
		assert.Same(t, old, verifier, bad)
	}

	const prod, beta = "https://user.bv-brc.org/public_key", "https://user.beta.patricbrc.org/public_key"
	assert.NoError(t, SetIssuers(" "+prod+" ,"))
	assert.Equal(t, map[string]struct{}{prod: {}}, verifier.allowlist)

	// a token naming a BV-BRC server that is left out is refused by this
	// method (no other one is asked) and without a key fetch
	fields, order := standardFields("alice@bvbrc", beta, time.Now().Add(time.Hour))
	tok := mintTestToken(t, genKey(t), fields, order)
	_, _, err := Auth("OAuth " + tok)
	assert.ErrorIs(t, err, e.ErrCredentialsRejected)
	assert.Empty(t, verifier.failed)

	// a foreign issuer is still left to other methods
	fields, order = standardFields("alice@bvbrc", "https://issuer.example.org/key", time.Now().Add(time.Hour))
	_, _, err = Auth("OAuth " + mintTestToken(t, genKey(t), fields, order))
	assert.ErrorIs(t, err, e.ErrInvalidCredentials)
	assert.False(t, errors.Is(err, e.ErrCredentialsRejected))

	assert.NoError(t, SetIssuers(prod+","+beta))
	assert.Contains(t, verifier.allowlist, beta)
}
