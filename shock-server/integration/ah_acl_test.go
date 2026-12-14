package integration_test

// /node/{id}/acl/{type} for users that are neither owner nor admin: such a
// user may only remove himself, only from ACLs he is in; a user in no ACL of
// the node gets the same answer as from GET /node/{id}/acl/. Every change is
// applied to the node as loaded under the node lock, and a failed save is
// answered with 500.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// ahAcl sends method /node/{nid}/acl/{typ}?{query} and returns the response;
// it checks that the HTTP status equals the status in the body.
func ahAcl(t *testing.T, method, nid, typ, query, auth string) standardResponse {
	t.Helper()
	path := "/node/" + nid + "/acl/" + typ
	if query != "" {
		path += "?" + query
	}
	resp := doRequest(t, method, path, auth, nil, "")
	httpStatus := resp.StatusCode
	sr := parseStandardResponse(t, resp)
	assert.Equal(t, httpStatus, sr.Status, "%s %s", method, path)
	return sr
}

// ahOwnerAcl returns the ACL of nid as seen by its owner test_user1.
func ahOwnerAcl(t *testing.T, nid string) aclData {
	t.Helper()
	sr := ahAcl(t, "GET", nid, "", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	return parseAclData(t, sr)
}

// ahNode returns node nid as seen by test_user1.
func ahNode(t *testing.T, nid string) nodeData {
	t.Helper()
	sr := parseStandardResponse(t, doRequest(t, "GET", "/node/"+nid, user1Auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	return parseNodeData(t, sr)
}

// ahNoData checks that a response carries no data.
func ahNoData(t *testing.T, sr standardResponse, msg string) {
	t.Helper()
	assert.Contains(t, []string{"", "null"}, string(sr.Data), msg)
}

// A user with no rights on a node gets, for every request on its typed ACLs,
// the answer GET /node/{id}/acl/ gives him, and the node is not changed.
func TestAhAclNoRightsSameAnswerAsGet(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	ref := ahAcl(t, "GET", id, "", "", user2Auth)
	qaclB4R.Equal(t, http.StatusUnauthorized, ref.Status)
	ahNoData(t, ref, "GET /acl/")
	aclBefore := ahOwnerAcl(t, id)
	nodeBefore := ahNode(t, id)

	for _, c := range []struct{ method, typ, query string }{
		{"DELETE", "read", "users=test_user2&verbosity=full"},
		{"DELETE", "read", "users=test_user2"},
		{"DELETE", "write", "users=test_user2"},
		{"DELETE", "delete", "users=test_user2"},
		{"DELETE", "all", "users=test_user2"},
		{"DELETE", "owner", "users=test_user2"},
		{"DELETE", "read", "users=test_user1"},
		{"DELETE", "public_read", ""},
		{"PUT", "read", "users=test_user2"},
		{"GET", "read", ""},
		{"GET", "owner", "verbosity=full"},
	} {
		name := c.method + " " + c.typ + "?" + c.query
		sr := ahAcl(t, c.method, id, c.typ, c.query, user2Auth)
		assert.Equal(t, ref.Status, sr.Status, name)
		assert.Equal(t, ref.Error, sr.Error, name)
		ahNoData(t, sr, name)
	}

	assert.Equal(t, aclBefore, ahOwnerAcl(t, id))
	nodeAfter := ahNode(t, id)
	assert.Equal(t, nodeBefore.LastModified, nodeAfter.LastModified, "node was not saved")
}

// A user in the write ACL only may remove himself from it, but not from
// ACLs he is not in; since he may not view the ACLs, the answer has no data.
func TestAhAclSelfRemoveOnlyFromOwnAcl(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	sr := ahAcl(t, "PUT", id, "write", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	sr = ahAcl(t, "GET", id, "", "", user2Auth)
	qaclB4R.Equal(t, http.StatusUnauthorized, sr.Status, "write-only user may not view the ACLs")

	for _, typ := range []string{"read", "delete"} {
		sr = ahAcl(t, "DELETE", id, typ, "users=test_user2", user2Auth)
		assert.Equal(t, http.StatusBadRequest, sr.Status, typ)
		assert.Equal(t, []string{"Users that are not node owners can delete themselves only from ACLs they are in."}, sr.Error, typ)
		ahNoData(t, sr, typ)
	}
	a := ahOwnerAcl(t, id)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Write)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Delete)

	sr = ahAcl(t, "DELETE", id, "write", "users=test_user2&verbosity=full", user2Auth)
	assert.Equal(t, http.StatusOK, sr.Status, sr.Error)
	ahNoData(t, sr, "ACLs are not shown to a user who could not view them")
	a = ahOwnerAcl(t, id)
	assert.Equal(t, []string{user1UUID}, a.Write)

	// no rights left
	sr = ahAcl(t, "DELETE", id, "write", "users=test_user2", user2Auth)
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
}

// A reader removing himself gets the ACLs as before; "all" removes him from
// every ACL.
func TestAhAclSelfRemoveReader(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	sr := ahAcl(t, "PUT", id, "all", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)

	sr = ahAcl(t, "DELETE", id, "write", "users=test_user2", user2Auth)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	a := parseAclData(t, sr)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Delete)

	sr = ahAcl(t, "DELETE", id, "all", "users=test_user2", user2Auth)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	a = parseAclData(t, sr)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID}, a.Delete)
	assert.Equal(t, a, ahOwnerAcl(t, id))

	sr = ahAcl(t, "GET", id, "", "", user2Auth)
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
}

// ahWaitLocked waits until node nid is listed as locked by GET /locked/node.
func ahWaitLocked(t *testing.T, nid string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		sr := parseStandardResponse(t, doRequest(t, "GET", "/locked/node", adminAuth, nil, ""))
		qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
		var locks []struct {
			Id     string `json:"id"`
			Locked bool   `json:"locked"`
		}
		qaclB4R.NoError(t, json.Unmarshal(sr.Data, &locks), string(sr.Data))
		for _, l := range locks {
			if l.Id == nid && l.Locked {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("node %s was not locked within 15s", nid)
}

// An ACL change that waits for the node lock while an upload holds it is
// applied to the node as it is after the upload: both the uploaded file and
// the ACL change are kept.
func TestAhAclChangeWaitingForLockKeepsUpload(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	content := bytes.Repeat([]byte("ah-upload-line\n"), 4096)

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	uploadStatus := make(chan int, 1)
	go func() {
		req, err := http.NewRequest("PUT", serverURL+"/node/"+id, pr)
		if err != nil {
			pr.CloseWithError(err)
			uploadStatus <- -1
			return
		}
		req.Header.Set("Authorization", user1Auth)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			pr.CloseWithError(err)
			uploadStatus <- -1
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		uploadStatus <- resp.StatusCode
	}()
	part, err := mw.CreateFormFile("upload", "ah.txt")
	qaclB4R.NoError(t, err)
	_, err = part.Write(content[:len(content)/2])
	qaclB4R.NoError(t, err)
	ahWaitLocked(t, id) // the upload holds the lock and waits for the rest

	aclStatus := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("PUT", serverURL+"/node/"+id+"/acl/read?users=test_user2", nil)
		req.Header.Set("Authorization", user1Auth)
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			aclStatus <- -1
			return
		}
		resp.Body.Close()
		aclStatus <- resp.StatusCode
	}()
	// give the ACL request time to reach the lock; the result must not
	// depend on whether it read the node before
	time.Sleep(time.Second)
	_, err = part.Write(content[len(content)/2:])
	qaclB4R.NoError(t, err)
	qaclB4R.NoError(t, mw.Close())
	qaclB4R.NoError(t, pw.Close())

	assert.Equal(t, http.StatusOK, <-uploadStatus, "upload")
	assert.Equal(t, http.StatusOK, <-aclStatus, "ACL change")
	nd := ahNode(t, id)
	assert.Equal(t, int64(len(content)), nd.File.Size, "uploaded file is kept")
	assert.Equal(t, "ah.txt", nd.File.Name)
	assert.Equal(t, []string{user1UUID, user2UUID}, ahOwnerAcl(t, id).Read, "ACL change is kept")
}

// A change whose save fails (here: the node document with its revisions
// would exceed MongoDB's 16 MB limit) is answered with 500 and not applied.
func TestAhAclSaveErrorIs500(t *testing.T) {
	big := strings.Repeat("a", 6<<20)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	qaclB4R.NoError(t, mw.WriteField("attributes_str", fmt.Sprintf(`{"ah":%q}`, big)))
	qaclB4R.NoError(t, mw.Close())
	sr := parseStandardResponse(t, doRequest(t, "POST", "/node", user1Auth, &buf, mw.FormDataContentType()))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	var created struct {
		Id string `json:"id"`
	}
	qaclB4R.NoError(t, json.Unmarshal(sr.Data, &created))
	id := created.Id
	cleanupNode(t, user1Auth, id)

	// each change adds a revision with a copy of the attributes
	failed := false
	for i := 0; i < 4 && !failed; i++ {
		method := "PUT"
		if i%2 == 1 {
			method = "DELETE"
		}
		before := ahOwnerAcl(t, id)
		sr = ahAcl(t, method, id, "read", "users=test_user2", user1Auth)
		switch sr.Status {
		case http.StatusOK:
			assert.NotEqual(t, before, ahOwnerAcl(t, id), "change %d is saved", i)
		case http.StatusInternalServerError:
			failed = true
			ahNoData(t, sr, "failed save")
			if assert.Len(t, sr.Error, 1) {
				assert.Contains(t, sr.Error[0], "(node.Save) id="+id)
			}
			assert.Equal(t, before, ahOwnerAcl(t, id), "failed change is not applied")
		default:
			t.Fatalf("change %d: status %d, errors %v", i, sr.Status, sr.Error)
		}
	}
	if !failed {
		t.Skip("saves did not fail: node revisions are probably disabled (max_revisions)")
	}
}
