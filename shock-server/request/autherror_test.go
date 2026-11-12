package request

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	e "github.com/MG-RAST/Shock/shock-server/errors"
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
