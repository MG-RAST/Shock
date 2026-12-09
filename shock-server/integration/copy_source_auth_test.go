package integration_test

import (
	"crypto/md5"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// nioPrivateNode creates a node with content owned by user1 and readable by
// user1 only.
func nioPrivateNode(t *testing.T, content string) string {
	t.Helper()
	id := createNodeWithFile(t, user1Auth, "src.txt", []byte(content))
	cleanupNode(t, user1Auth, id)
	return id
}

func nioMakePublic(t *testing.T, id string) {
	t.Helper()
	sr := parseStandardResponse(t, doRequest(t, "PUT", "/node/"+id+"/acl/public_read", user1Auth, nil, ""))
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		t.FailNow()
	}
}

// POST with copy_data or parent_node naming a node the user may not read is
// 401 (was 400), as for PUT.
func TestNioCopySourceUnauthorized(t *testing.T) {
	src := nioPrivateNode(t, "private content")
	for _, key := range []string{"copy_data", "parent_node"} {
		sr := nioForm(t, "POST", "/node", user2Auth, map[string]string{key: src})
		assert.Equal(t, http.StatusUnauthorized, sr.Status, "POST %s: %v", key, sr.Error)
	}

	empty := createEmptyNode(t, user2Auth)
	cleanupNode(t, user2Auth, empty)
	sr := nioForm(t, "PUT", "/node/"+empty, user2Auth, map[string]string{"copy_data": src})
	assert.Equal(t, http.StatusUnauthorized, sr.Status, "PUT copy_data: %v", sr.Error)
}

// A source with public read rights owned by another user may be copied by
// POST and PUT (PUT tested acl.owner == "public" instead), and its
// locations and restore info read.
func TestNioCopySourcePublicRead(t *testing.T) {
	src := nioPrivateNode(t, "public content")
	nioMakePublic(t, src)

	sr := nioForm(t, "POST", "/node", user2Auth, map[string]string{"copy_data": src})
	if assert.Equal(t, http.StatusOK, sr.Status, "POST copy_data: %v", sr.Error) {
		nd := parseNodeData(t, sr)
		cleanupNode(t, user2Auth, nd.Id)
		code, body := download(t, user2Auth, nd.Id)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "public content", string(body))
	}

	empty := createEmptyNode(t, user2Auth)
	cleanupNode(t, user2Auth, empty)
	sr = nioForm(t, "PUT", "/node/"+empty, user2Auth, map[string]string{"copy_data": src})
	assert.Equal(t, http.StatusOK, sr.Status, "PUT copy_data: %v", sr.Error)

	for _, path := range []string{"/node/" + src + "/locations/", "/node/" + src + "/restore/"} {
		sr = parseStandardResponse(t, doRequest(t, "GET", path, user2Auth, nil, ""))
		assert.Equal(t, http.StatusOK, sr.Status, "GET %s: %v", path, sr.Error)
	}
	private := nioPrivateNode(t, "private content")
	for _, path := range []string{"/node/" + private + "/locations/", "/node/" + private + "/restore/"} {
		sr = parseStandardResponse(t, doRequest(t, "GET", path, user2Auth, nil, ""))
		assert.Equal(t, http.StatusUnauthorized, sr.Status, "GET %s: %v", path, sr.Error)
	}
}

// checksum-md5 of a file only another user can read creates a plain node:
// the answer does not reveal that the file exists (it was 400).
func TestNioMD5DedupOnlyReadable(t *testing.T) {
	content := fmt.Sprintf("dedup content for %s", t.Name())
	src := nioPrivateNode(t, content)
	sum := fmt.Sprintf("%x", md5.Sum([]byte(content)))

	sr := nioForm(t, "POST", "/node", user2Auth, map[string]string{"checksum-md5": sum})
	if assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		nd := parseNodeData(t, sr)
		cleanupNode(t, user2Auth, nd.Id)
		assert.Equal(t, "basic", nd.Type)
		assert.Equal(t, int64(0), nd.File.Size, "not a copy of the unreadable node")
	}

	nioMakePublic(t, src)
	sr = nioForm(t, "POST", "/node", user2Auth, map[string]string{"checksum-md5": sum})
	if assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		nd := parseNodeData(t, sr)
		cleanupNode(t, user2Auth, nd.Id)
		assert.Equal(t, "copy", nd.Type)
		assert.Equal(t, int64(len(content)), nd.File.Size)
	}
}
