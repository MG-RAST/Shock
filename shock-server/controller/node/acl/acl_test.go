package acl

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/go-chi/chi/v5"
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

// Without a token a typed ACL request is refused before the node is looked
// up (no database is set up in this test: a lookup would not answer 401),
// and the answer does not depend on whether the node exists.
func TestAclTypedRequestNoTokenRefusedBeforeLoad(t *testing.T) {
	oldRead := conf.ANON_READ
	t.Cleanup(func() { conf.ANON_READ = oldRead })
	conf.ANON_READ = false
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		r := httptest.NewRequest(method, "/node/3f2b6c1e-0000-4000-8000-000000000001/acl/read", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("nid", "3f2b6c1e-0000-4000-8000-000000000001")
		rctx.URLParams.Add("type", "read")
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
		w := httptest.NewRecorder()
		AclTypedRequest(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without token: status %d, want 401", method, w.Code)
		}
	}
}
