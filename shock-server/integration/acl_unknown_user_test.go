package integration_test

// Usernames passed as request parameters (GET /node querynode ACL filters and
// the "users" parameter of /node/{id}/acl/{type}) are resolved without creating
// users, except when granting access (PUT), which creates the user record so
// access can be granted before the user's first login.

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

func aclGhostName(t *testing.T) string {
	t.Helper()
	return "aclghost" + qaclB4Rand(t, 6)
}

// assertNoUser checks that no user record exists for username.
func assertNoUser(t *testing.T, username string) {
	t.Helper()
	_, err := user.LookupUuid(username)
	assert.True(t, db.IsNotFound(err), "user %q must not exist (err=%v)", username, err)
}

func TestAclUnknownUserQueryFilter(t *testing.T) {
	tag := qaclB4Tag(t)
	n1 := qaclB4Attrs(t, user1Auth, tag, nil)
	st, _ := qaclB4Acl(t, "PUT", n1, "public_read", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	ghost := aclGhostName(t)

	// control: a known username matches
	_, ids := qaclB4List(t, adminAuth, "querynode", url.Values{"attributes.qtag": {tag}, "owner": {"test_user1"}})
	assert.Equal(t, []string{n1}, ids)

	for _, typ := range []string{"owner", "read", "write", "delete"} {
		for _, auth := range []string{adminAuth, user1Auth, user2Auth, ""} {
			pr, ids := qaclB4List(t, auth, "querynode", url.Values{"attributes.qtag": {tag}, typ: {ghost}})
			assert.Equal(t, http.StatusOK, pr.Status, typ)
			assert.Empty(t, ids, typ)
			assert.Equal(t, 0, pr.TotalCount, typ)
		}
	}
	// an unknown name in a list (users are ANDed) and next to other filters
	_, ids = qaclB4List(t, adminAuth, "querynode", url.Values{"attributes.qtag": {tag}, "read": {"test_user1," + ghost}})
	assert.Empty(t, ids)
	_, ids = qaclB4List(t, adminAuth, "querynode", url.Values{"attributes.qtag": {tag}, "owner": {"test_user1"}, "public_read": {""}, "write": {ghost}})
	assert.Empty(t, ids)

	assertNoUser(t, ghost)
}

func TestAclUnknownUserRevoke(t *testing.T) {
	id := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)
	st, _ := qaclB4Acl(t, "PUT", id, "read", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	ghost := aclGhostName(t)

	// owner: revoking an unknown username is a no-op for that name
	st, a := qaclB4Acl(t, "DELETE", id, "write", "users="+ghost, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	// ... and known names in the same list are still revoked
	st, a = qaclB4Acl(t, "DELETE", id, "all", "users="+ghost+",test_user2", user1Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Read)
	// admin
	st, _ = qaclB4Acl(t, "DELETE", id, "read", "users="+ghost, adminAuth)
	assert.Equal(t, http.StatusOK, st)

	// non-owner with read access: only self-removal is allowed
	st, _ = qaclB4Acl(t, "PUT", id, "read", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "read", "users="+ghost, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "PUT", id, "read", "users="+ghost, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)

	assertNoUser(t, ghost)
}

func TestAclUnknownUserGet(t *testing.T) {
	id := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)
	st, _ := qaclB4Acl(t, "PUT", id, "read", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	ghost := aclGhostName(t)

	st, a := qaclB4Acl(t, "GET", id, "read", "users="+ghost, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	st, _ = qaclB4Acl(t, "GET", id, "read", "users="+ghost, adminAuth)
	assert.Equal(t, http.StatusOK, st)
	// non-owners may only delete themselves; GET with users= is rejected
	st, _ = qaclB4Acl(t, "GET", id, "read", "users="+ghost, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "GET", id, "read", "users="+ghost, "")
	assert.Equal(t, http.StatusUnauthorized, st)

	assertNoUser(t, ghost)
}

// Granting access to an unknown username creates the user record (access may
// be granted before the user's first login, e.g. with token auth).
func TestAclUnknownUserGrantCreatesUser(t *testing.T) {
	tag := qaclB4Tag(t)
	id := qaclB4Attrs(t, user1Auth, tag, nil)
	ghost := aclGhostName(t)
	assertNoUser(t, ghost)

	st, a := qaclB4Acl(t, "PUT", id, "read", "users="+ghost, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	qaclB4R.Len(t, a.Read, 2)
	uuid, err := user.LookupUuid(ghost)
	qaclB4R.NoError(t, err)
	assert.Equal(t, uuid, a.Read[1])

	// the created user is found by name afterwards, by query filter and revoke
	_, ids := qaclB4List(t, adminAuth, "querynode", url.Values{"attributes.qtag": {tag}, "read": {ghost}})
	assert.Equal(t, []string{id}, ids)
	st, a = qaclB4Acl(t, "DELETE", id, "read", "users="+ghost, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Read)
}
