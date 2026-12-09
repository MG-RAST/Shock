package integration_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestLockerRequiresAdmin checks that the lock status endpoints answer only
// to admins: 401 without auth, with wrong credentials or for a regular user.
func TestLockerRequiresAdmin(t *testing.T) {
	for _, path := range []string{"/locker", "/locked/node", "/locked/file", "/locked/index"} {
		for name, auth := range map[string]string{
			"none":    "",
			"wrong":   basicAuth("test_user1", "not-the-password"),
			"regular": user1Auth,
		} {
			sr := parseStandardResponse(t, doRequest(t, "GET", path, auth, nil, ""))
			assert.Equal(t, http.StatusUnauthorized, sr.Status, "%s with %s auth", path, name)
			assert.Contains(t, []string{"", "null"}, string(sr.Data), "%s with %s auth", path, name)
		}
		sr := parseStandardResponse(t, doRequest(t, "GET", path, adminAuth, nil, ""))
		assert.Equal(t, http.StatusOK, sr.Status, "%s as admin, errors: %v", path, sr.Error)
	}
}
