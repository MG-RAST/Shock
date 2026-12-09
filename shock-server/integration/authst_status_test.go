package integration_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/auth/basic"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/stretchr/testify/assert"
)

// authstGet returns the status, Retry-After header and error messages of
// GET path with the Authorization header auth.
func authstGet(t *testing.T, path, auth string) (int, string, []string) {
	t.Helper()
	resp := doRequest(t, "GET", path, auth, nil, "")
	retry := resp.Header.Get("Retry-After")
	sr := parseStandardResponse(t, resp)
	return resp.StatusCode, retry, sr.Error
}

// TestAuthstStatus checks the status of rejected and unrecognised
// Authorization headers on a server with only basic auth.
func TestAuthstStatus(t *testing.T) {
	for _, c := range []struct {
		name, auth string
		status     int
	}{
		{"valid", user1Auth, http.StatusOK},
		{"wrong password", basicAuth("test_user1", "authst-wrong"), http.StatusUnauthorized},
		{"unknown user", basicAuth("authst_no_such_user", "x"), http.StatusUnauthorized},
		{"bearer token, no method for it", "Bearer authst-token", http.StatusBadRequest},
		{"oauth token, no method for it", "OAuth authst-token", http.StatusBadRequest},
		{"basic without colon", "Basic YXV0aHN0", http.StatusBadRequest}, // "authst"
		{"no scheme", "authst", http.StatusBadRequest},
	} {
		status, retry, msgs := authstGet(t, "/node", c.auth)
		assert.Equal(t, c.status, status, c.name)
		assert.Empty(t, retry, c.name)
		if c.status != http.StatusOK {
			assert.Equal(t, []string{"Invalid authorization header or content"}, msgs, c.name)
		}
	}
}

// TestAuthstDebugWrongPassword checks in-process, against the test
// database, that with debug_auth a wrong basic auth password is still
// "invalid credentials" (it used to lose its class in the debug message and
// would now count as an outage).
func TestAuthstDebugWrongPassword(t *testing.T) {
	old := conf.DEBUG_AUTH
	t.Cleanup(func() { conf.DEBUG_AUTH = old })
	for _, debug := range []bool{false, true} {
		conf.DEBUG_AUTH = debug
		u, err := basic.Auth(basicAuth("test_user1", "authst-wrong"))
		assert.Nil(t, u)
		assert.ErrorIs(t, err, e.ErrCredentialsRejected, "debug=%v", debug)
		assert.False(t, errors.Is(err, e.ErrAuthUnavailable), "debug=%v", debug)
	}
}
