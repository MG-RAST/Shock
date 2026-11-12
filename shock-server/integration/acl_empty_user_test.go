package integration_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// An empty name in the users list is rejected; no user with an empty username is created.
func TestAclEmptyUserName(t *testing.T) {
	tag := qaclB4Tag(t)
	id := qaclB4Attrs(t, user1Auth, tag, nil)
	_, before := qaclB4Acl(t, "GET", id, "", "", user1Auth)

	for _, users := range []string{"", ",", "test_user2,", ",test_user2", "test_user2,,test_user2"} {
		for _, typ := range []string{"read", "write", "delete", "all", "owner"} {
			st, _ := qaclB4Acl(t, "PUT", id, typ, "users="+users, user1Auth)
			assert.Equal(t, http.StatusBadRequest, st, "PUT %s users=%q", typ, users)
		}
		st, _ := qaclB4Acl(t, "DELETE", id, "read", "users="+users, user1Auth)
		assert.Equal(t, http.StatusBadRequest, st, "DELETE users=%q", users)
	}

	assertNoUser(t, "")
	_, after := qaclB4Acl(t, "GET", id, "", "", user1Auth)
	assert.Equal(t, before, after)
}
