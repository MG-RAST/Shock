package integration_test

// Delegates ([Admin] delegates=test_delegate in the test config) may create a
// node owned by another user with POST /node owner=<username>. The owner gets
// the rights of a node creator; the delegate keeps read and write only.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

const delegateName = "test_delegate"

// delegateUser seeds the delegate user and returns its uuid and auth header.
func delegateUser(t *testing.T) (string, string) {
	t.Helper()
	u, err := seedTestUser(delegateName, "password-delegate")
	qaclB4R.NoError(t, err)
	return u.Uuid, basicAuth(u.Username, u.Password)
}

// delegateTag returns attributes_str carrying a unique tag, and the tag.
func delegateTag(t *testing.T) ([2]string, string) {
	tag := "deleg-" + qaclB4Rand(t, 6)
	return [2]string{"attributes_str", `{"dtag":"` + tag + `"}`}, tag
}

// delegateCountTagged returns the number of stored nodes with the given tag.
func delegateCountTagged(t *testing.T, tag string) int64 {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	n, err := db.Collection("Nodes").CountDocuments(ctx, db.M{"attributes.dtag": tag})
	qaclB4R.NoError(t, err)
	return n
}

// delegateCountOwned returns the number of stored nodes owned by uuid.
func delegateCountOwned(t *testing.T, uuid string) int64 {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	n, err := db.Collection("Nodes").CountDocuments(ctx, db.M{"acl.owner": uuid})
	qaclB4R.NoError(t, err)
	return n
}

func delegateAcl(t *testing.T, id, auth string) aclData {
	t.Helper()
	sr := parseStandardResponse(t, doRequest(t, "GET", "/node/"+id+"/acl/", auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	return parseAclData(t, sr)
}

// delegateAssertOwned checks that id is owned by ownerUUID (full rights) and
// that the delegate can read and write but not delete it.
func delegateAssertOwned(t *testing.T, id, ownerUUID, ownerAuth, delUUID, delAuth string) {
	t.Helper()
	a := delegateAcl(t, id, ownerAuth)
	assert.Equal(t, ownerUUID, a.Owner)
	assert.ElementsMatch(t, []string{ownerUUID, delUUID}, a.Read)
	assert.ElementsMatch(t, []string{ownerUUID, delUUID}, a.Write)
	assert.Equal(t, []string{ownerUUID}, a.Delete)

	// delegate: read and write
	sr := parseStandardResponse(t, doRequest(t, "GET", "/node/"+id, delAuth, nil, ""))
	assert.Equal(t, http.StatusOK, sr.Status, sr.Error)
	rep := nodesB4Do(t, "PUT", "/node/"+id, delAuth, [][2]string{{"tags", "delegated"}}, nil)
	assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	// delegate: no delete, no ACL changes
	sr = parseStandardResponse(t, doRequest(t, "DELETE", "/node/"+id, delAuth, nil, ""))
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
	sr = parseStandardResponse(t, doRequest(t, "PUT", "/node/"+id+"/acl/owner?users="+delegateName, delAuth, nil, ""))
	assert.NotEqual(t, http.StatusOK, sr.Status)
	assert.Equal(t, ownerUUID, delegateAcl(t, id, ownerAuth).Owner)
}

func delegateCreate(t *testing.T, auth string, fields [][2]string, files []nodesB4File) nodesB4Reply {
	t.Helper()
	rep := nodesB4Do(t, "POST", "/node", auth, fields, files)
	if rep.Status == http.StatusOK {
		cleanupNode(t, adminAuth, nodesB4ID(t, rep))
	}
	return rep
}

func TestDelegateCreateUpload(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	attr, tag := delegateTag(t)
	content := []byte("delegated upload\n")

	rep := delegateCreate(t, delAuth, [][2]string{{"owner", "test_user1"}, attr},
		[]nodesB4File{{Field: "upload", Filename: "d.txt", Content: content}})
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	id := nodesB4ID(t, rep)
	assert.Equal(t, int64(1), delegateCountTagged(t, tag))
	delegateAssertOwned(t, id, user1UUID, user1Auth, delUUID, delAuth)

	// the owner has the rights of a creator; other users have none
	resp := doRequest(t, "GET", "/node/"+id+"?download", user1Auth, nil, "")
	body := new(bytes.Buffer)
	body.ReadFrom(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, content, body.Bytes())
	sr := parseStandardResponse(t, doRequest(t, "GET", "/node/"+id, user2Auth, nil, ""))
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
	sr = parseStandardResponse(t, doRequest(t, "DELETE", "/node/"+id, user2Auth, nil, ""))
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
	sr = parseStandardResponse(t, doRequest(t, "DELETE", "/node/"+id, user1Auth, nil, ""))
	assert.Equal(t, http.StatusOK, sr.Status, sr.Error)
}

func TestDelegateCreateDataBody(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	content := []byte("delegated body\n")

	sr := parseStandardResponse(t, doRequest(t, "POST", "/node?owner=test_user1", delAuth, bytes.NewReader(content), "application/octet-stream"))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	nd := parseNodeData(t, sr)
	cleanupNode(t, adminAuth, nd.Id)
	assert.Equal(t, int64(len(content)), nd.File.Size)
	delegateAssertOwned(t, nd.Id, user1UUID, user1Auth, delUUID, delAuth)

	// empty node (no body)
	sr = parseStandardResponse(t, doRequest(t, "POST", "/node?owner=test_user1", delAuth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	nd = parseNodeData(t, sr)
	cleanupNode(t, adminAuth, nd.Id)
	delegateAssertOwned(t, nd.Id, user1UUID, user1Auth, delUUID, delAuth)
}

func TestDelegateCreateParts(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	attr, _ := delegateTag(t)

	rep := delegateCreate(t, delAuth, [][2]string{{"owner", "test_user1"}, {"parts", "2"}, attr}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	id := nodesB4ID(t, rep)

	// the delegate uploads the parts
	for i, p := range []string{"part one\n", "part two\n"} {
		field := string(rune('1' + i))
		rep = nodesB4Do(t, "PUT", "/node/"+id, delAuth, nil, []nodesB4File{{Field: field, Filename: "p" + field, Content: []byte(p)}})
		qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	}
	n := nodesB4Poll(t, id, nodesB4Settled)
	assert.Equal(t, json.Number("18"), nodesB4Sub(t, n, "file")["size"])
	delegateAssertOwned(t, id, user1UUID, user1Auth, delUUID, delAuth)
}

func TestDelegateCreateCopyData(t *testing.T) {
	delUUID, delAuth := delegateUser(t)

	// source owned by the delegate
	rep := delegateCreate(t, delAuth, nil, []nodesB4File{{Field: "upload", Filename: "src.txt", Content: []byte("source\n")}})
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	src := nodesB4ID(t, rep)

	rep = delegateCreate(t, delAuth, [][2]string{{"owner", "test_user1"}, {"copy_data", src}}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	id := nodesB4ID(t, rep)
	delegateAssertOwned(t, id, user1UUID, user1Auth, delUUID, delAuth)

	// source access is checked for the delegate, not the owner
	other := createEmptyNode(t, user2Auth)
	cleanupNode(t, user2Auth, other)
	attr, tag := delegateTag(t)
	rep = delegateCreate(t, delAuth, [][2]string{{"owner", "test_user2"}, {"copy_data", other}, attr}, nil)
	assert.NotEqual(t, http.StatusOK, rep.Status)
	assert.Equal(t, int64(0), delegateCountTagged(t, tag))
}

func TestDelegateCreateWithoutOwner(t *testing.T) {
	delUUID, delAuth := delegateUser(t)

	rep := delegateCreate(t, delAuth, nil, []nodesB4File{{Field: "upload", Filename: "own.txt", Content: []byte("own\n")}})
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	a := delegateAcl(t, nodesB4ID(t, rep), delAuth)
	assert.Equal(t, delUUID, a.Owner)
	assert.Equal(t, []string{delUUID}, a.Read)
	assert.Equal(t, []string{delUUID}, a.Write)
	assert.Equal(t, []string{delUUID}, a.Delete)
}

func TestDelegateCreateNewUser(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	ghost := "delegghost" + qaclB4Rand(t, 6) + "@bvbrc"
	assertNoUser(t, ghost)

	rep := delegateCreate(t, delAuth, [][2]string{{"owner", ghost}}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	uuid, err := user.LookupUuid(ghost)
	qaclB4R.NoError(t, err)

	a := delegateAcl(t, nodesB4ID(t, rep), delAuth)
	assert.Equal(t, uuid, a.Owner)
	assert.ElementsMatch(t, []string{uuid, delUUID}, a.Read)
	assert.ElementsMatch(t, []string{uuid, delUUID}, a.Write)
	assert.Equal(t, []string{uuid}, a.Delete)

	// a second node for the same name reuses the user
	rep = delegateCreate(t, delAuth, [][2]string{{"owner", ghost}}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Equal(t, uuid, delegateAcl(t, nodesB4ID(t, rep), delAuth).Owner)
}

func TestDelegateOwnerRequiresRole(t *testing.T) {
	for name, auth := range map[string]string{"user": user2Auth, "admin": adminAuth} {
		attr, tag := delegateTag(t)
		ghost := "delegghost" + qaclB4Rand(t, 6)

		rep := delegateCreate(t, auth, [][2]string{{"owner", "test_user1"}, attr},
			[]nodesB4File{{Field: "upload", Filename: "x.txt", Content: []byte("x\n")}})
		assert.Equal(t, http.StatusBadRequest, rep.Status, name)
		assert.Equal(t, []string{"owner requires the delegate role"}, rep.Errors, name)
		assert.Equal(t, int64(0), delegateCountTagged(t, tag), name)

		rep = delegateCreate(t, auth, [][2]string{{"owner", ghost}, {"parts", "2"}, attr}, nil)
		assert.Equal(t, http.StatusBadRequest, rep.Status, name)
		assert.Equal(t, int64(0), delegateCountTagged(t, tag), name)
		assertNoUser(t, ghost)
	}

	// data-body upload and empty node with owner in the query string
	before := delegateCountOwned(t, user2UUID)
	sr := parseStandardResponse(t, doRequest(t, "POST", "/node?owner=test_user1", user2Auth, strings.NewReader("x\n"), "application/octet-stream"))
	assert.Equal(t, http.StatusBadRequest, sr.Status)
	assert.Equal(t, []string{"owner requires the delegate role"}, sr.Error)
	sr = parseStandardResponse(t, doRequest(t, "POST", "/node?owner=test_user1", user2Auth, nil, ""))
	assert.Equal(t, http.StatusBadRequest, sr.Status)
	assert.Equal(t, before, delegateCountOwned(t, user2UUID))

	// anonymous
	sr = parseStandardResponse(t, doRequest(t, "POST", "/node?owner=test_user1", "", nil, ""))
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
}

func TestDelegateOwnerInvalid(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	before := delegateCountOwned(t, delUUID)
	for _, bad := range []string{"", " ", "test user1", "-x", "public", user1UUID, "a/b", strings.Repeat("a", 129)} {
		attr, tag := delegateTag(t)
		rep := delegateCreate(t, delAuth, [][2]string{{"owner", bad}, attr}, nil)
		assert.Equal(t, http.StatusBadRequest, rep.Status, "owner=%q", bad)
		assert.Equal(t, int64(0), delegateCountTagged(t, tag), "owner=%q", bad)
	}
	sr := parseStandardResponse(t, doRequest(t, "POST", "/node?owner=", delAuth, nil, ""))
	assert.Equal(t, http.StatusBadRequest, sr.Status)
	assert.Equal(t, before, delegateCountOwned(t, delUUID))
	assertNoUser(t, "test user1")
	assertNoUser(t, "public")
}

func TestDelegateOwnerReserved(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	before := delegateCountOwned(t, delUUID)
	serviceName := "delegsvc" + qaclB4Rand(t, 6)

	cases := map[string]string{
		"delegate itself":            delegateName,
		"admin":                      "test_admin",
		"unknown name without realm": serviceName,
	}
	for name, owner := range cases {
		attr, tag := delegateTag(t)
		rep := delegateCreate(t, delAuth, [][2]string{{"owner", owner}, attr},
			[]nodesB4File{{Field: "upload", Filename: "r.txt", Content: []byte("r\n")}})
		assert.Equal(t, http.StatusBadRequest, rep.Status, name)
		if assert.Len(t, rep.Errors, 1, name) {
			assert.True(t, strings.HasPrefix(rep.Errors[0], "invalid owner "), "%s: %v", name, rep.Errors)
		}
		assert.Equal(t, int64(0), delegateCountTagged(t, tag), name)

		// data-body upload with owner in the query string
		sr := parseStandardResponse(t, doRequest(t, "POST", "/node?owner="+owner, delAuth, strings.NewReader("r\n"), "application/octet-stream"))
		assert.Equal(t, http.StatusBadRequest, sr.Status, name)
	}
	assertNoUser(t, serviceName)
	assert.Equal(t, before, delegateCountOwned(t, delUUID))

	// existing users without a realm (here basic-auth users) are allowed
	rep := delegateCreate(t, delAuth, [][2]string{{"owner", "test_user2"}}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Equal(t, user2UUID, delegateAcl(t, nodesB4ID(t, rep), user2Auth).Owner)
}

// TestDelegateConcurrentNewOwner creates nodes in parallel for one new owner:
// every request succeeds and all nodes get the same owner.
func TestDelegateConcurrentNewOwner(t *testing.T) {
	_, delAuth := delegateUser(t)
	ghost := "delegrace" + qaclB4Rand(t, 6) + "@bvbrc"
	assertNoUser(t, ghost)

	const workers = 12
	statuses := make([]int, workers)
	ids := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, err := http.NewRequest("POST", serverURL+"/node?owner="+ghost, nil)
			if err != nil {
				errs[i] = err
				return
			}
			req.Header.Set("Authorization", delAuth)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs[i] = err
				return
			}
			defer resp.Body.Close()
			var body struct {
				Status int `json:"status"`
				Data   struct {
					Id string `json:"id"`
				} `json:"data"`
			}
			errs[i] = json.NewDecoder(resp.Body).Decode(&body)
			statuses[i], ids[i] = body.Status, body.Data.Id
		}(i)
	}
	close(start)
	wg.Wait()

	uuid, err := user.LookupUuid(ghost)
	qaclB4R.NoError(t, err)
	for i := 0; i < workers; i++ {
		if !assert.NoError(t, errs[i], i) || !assert.Equal(t, http.StatusOK, statuses[i], i) {
			continue
		}
		cleanupNode(t, adminAuth, ids[i])
		assert.Equal(t, uuid, delegateAcl(t, ids[i], delAuth).Owner, i)
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	n, err := db.Collection("Users").CountDocuments(ctx, db.M{"username": ghost})
	qaclB4R.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestDelegateOwnerNoPasswordLogin checks that a user created by a delegate
// (no password) cannot log in with basic auth and an empty password.
func TestDelegateOwnerNoPasswordLogin(t *testing.T) {
	_, delAuth := delegateUser(t)
	ghost := "delegnopw" + qaclB4Rand(t, 6) + "@bvbrc"
	rep := delegateCreate(t, delAuth, [][2]string{{"owner", ghost}}, nil)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	id := nodesB4ID(t, rep)

	for _, path := range []string{"/node", "/node/" + id} {
		sr := parseStandardResponse(t, doRequest(t, "GET", path, basicAuth(ghost, ""), nil, ""))
		assert.Equal(t, http.StatusUnauthorized, sr.Status, path)
	}
	// nor can any other user record without a password (e.g. an admin created
	// from [Admin] users)
	noPw, err := user.New("delegnopwadmin"+qaclB4Rand(t, 6), "", true)
	qaclB4R.NoError(t, err)
	sr := parseStandardResponse(t, doRequest(t, "GET", "/node", basicAuth(noPw.Username, ""), nil, ""))
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
}
