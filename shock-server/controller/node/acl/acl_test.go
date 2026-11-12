package acl

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseAclRequestTypedEmptyName(t *testing.T) {
	const uuid = "9d4b1e2c-3f5a-4b6c-8d7e-0f1a2b3c4d5e"
	for _, users := range []string{"", ",", uuid + ",", "," + uuid, uuid + ",," + uuid} {
		for _, create := range []bool{true, false} {
			r := httptest.NewRequest("PUT", "/node/x/acl/read?users="+users, nil)
			ids, err := parseAclRequestTyped(r, create)
			if assert.Error(t, err, "users=%q", users) {
				assert.Equal(t, "empty username in 'users' parameter", err.Error())
			}
			assert.Nil(t, ids)
		}
	}

	// multipart form value
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	assert.NoError(t, w.WriteField("users", uuid+",,"+uuid))
	assert.NoError(t, w.Close())
	r := httptest.NewRequest("PUT", "/node/x/acl/read", &buf)
	r.Header.Set("Content-Type", w.FormDataContentType())
	ids, err := parseAclRequestTyped(r, true)
	if assert.Error(t, err) {
		assert.Equal(t, "empty username in 'users' parameter", err.Error())
	}
	assert.Nil(t, ids)

	// uuids are accepted without a database lookup
	r = httptest.NewRequest("PUT", "/node/x/acl/read?users="+uuid+","+uuid, nil)
	ids, err = parseAclRequestTyped(r, true)
	assert.NoError(t, err)
	assert.Equal(t, []string{uuid, uuid}, ids)
}
