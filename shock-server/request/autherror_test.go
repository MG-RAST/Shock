package request

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/stretchr/testify/assert"
)

func TestAuthErrorStatus(t *testing.T) {
	for _, c := range []struct {
		err    string
		status int
	}{
		{e.InvalidAuth, http.StatusBadRequest},
		{e.InvalidCredentials, http.StatusUnauthorized},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/node", nil)
		AuthError(errors.New(c.err), w, r)
		assert.Equal(t, c.status, w.Code, c.err)
		var body struct {
			Status int      `json:"status"`
			Error  []string `json:"error"`
		}
		if assert.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), c.err) {
			assert.Equal(t, c.status, body.Status, c.err)
			assert.Equal(t, []string{"Invalid authorization header or content"}, body.Error, c.err)
		}
	}
}

// TestAuthErrorClasses checks the status for each class of auth failure,
// the Retry-After header of a 503, and that debug_auth only changes the
// message, not the status.
func TestAuthErrorClasses(t *testing.T) {
	oldDebug := conf.DEBUG_AUTH
	t.Cleanup(func() { conf.DEBUG_AUTH = oldDebug })
	generic := "Invalid authorization header or content"
	for _, debug := range []bool{false, true} {
		conf.DEBUG_AUTH = debug
		for _, c := range []struct {
			err    error
			status int
			msg    string
		}{
			{fmt.Errorf("(oauth) token server: %w: connection refused", auth.ErrUnavailable), http.StatusServiceUnavailable, e.AuthUnavailable},
			{auth.ErrUnavailable, http.StatusServiceUnavailable, e.AuthUnavailable},
			{fmt.Errorf("(Authenticate) No authMethod matched (count: 2): %w", auth.ErrUnavailable), http.StatusServiceUnavailable, e.AuthUnavailable},
			{auth.ErrInvalidCredentials, http.StatusUnauthorized, generic},
			{e.ErrCredentialsRejected, http.StatusUnauthorized, generic},
			{fmt.Errorf("(Authenticate) authMethod returned: %w", e.ErrCredentialsRejected), http.StatusUnauthorized, generic},
			{errors.New(e.InvalidCredentials), http.StatusUnauthorized, generic},
			{errors.New(e.InvalidAuth), http.StatusBadRequest, generic},
		} {
			name := fmt.Sprintf("debug=%v %v", debug, c.err)
			w := httptest.NewRecorder()
			AuthError(c.err, w, httptest.NewRequest("GET", "/node", nil))
			assert.Equal(t, c.status, w.Code, name)
			if c.status == http.StatusServiceUnavailable {
				assert.Equal(t, AuthRetryAfter, w.Header().Get("Retry-After"), name)
			} else {
				assert.Empty(t, w.Header().Get("Retry-After"), name)
			}
			var body struct {
				Status int      `json:"status"`
				Error  []string `json:"error"`
			}
			if assert.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), name) {
				assert.Equal(t, c.status, body.Status, name)
				want := c.msg
				if debug {
					want = c.err.Error()
				}
				assert.Equal(t, []string{want}, body.Error, name)
			}
		}
	}

	// other errors: 500 as before, 400 with debug_auth as before
	if logger.Log == nil {
		conf.LOG_OUTPUT = "console"
		logger.Initialize()
	}
	conf.DEBUG_AUTH = false
	w := httptest.NewRecorder()
	AuthError(errors.New("something else"), w, httptest.NewRequest("GET", "/node", nil))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	conf.DEBUG_AUTH = true
	w = httptest.NewRecorder()
	AuthError(errors.New("something else"), w, httptest.NewRequest("GET", "/node", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}
