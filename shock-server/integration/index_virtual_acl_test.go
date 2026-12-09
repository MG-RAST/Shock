package integration_test

// Index endpoints on virtual nodes need read rights on every source, index
// builds on virtual nodes are refused, index GET honours public read, and a
// virtual node whose source cannot be opened gives 500 instead of a panic.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// pavIndexEntry is one 16-byte uploaded index entry (offset, length).
func pavIndexEntry(offset, length int64) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], uint64(offset))
	binary.LittleEndian.PutUint64(b[8:16], uint64(length))
	return b
}

// pavUploadIndex PUTs an uploaded index as auth and returns the status.
func pavUploadIndex(t *testing.T, auth, id, name string, entry []byte) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("upload", name+".idx")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(entry)
	w.Close()
	return pavDo(t, "PUT", "/node/"+id+"/index/"+name+"?upload", auth, &buf, w.FormDataContentType())
}

// pavIndexes returns the index names of a node as seen by the admin.
func pavIndexes(t *testing.T, id string) map[string]json.RawMessage {
	t.Helper()
	status, b := pavDo(t, "GET", "/node/"+id, adminAuth, nil, "")
	if status != http.StatusOK {
		t.Fatalf("GET node %s: %d %.300s", id, status, b)
	}
	var sr standardResponse
	var n struct {
		Indexes map[string]json.RawMessage `json:"indexes"`
	}
	if err := json.Unmarshal(b, &sr); err != nil || json.Unmarshal(sr.Data, &n) != nil {
		t.Fatalf("decoding node from %.300s", b)
	}
	return n.Indexes
}

func TestPavIndexVirtualSourceRights(t *testing.T) {
	content := []byte("pav index source line 1\npav index source line 2\n")
	src := pavCreate(t, user2Auth, nil, content)
	pavACL(t, user2Auth, "PUT", "read", src, user1UUID)
	v := pavVirtual(t, user1Auth, src, "") // owned by user1

	// with read rights on the source user1 can upload an index and read it
	status, b := pavUploadIndex(t, user1Auth, v, "pavidx", pavIndexEntry(0, 10))
	if !assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		return
	}
	status, b = pavDo(t, "GET", "/node/"+v+"/index/pavidx", user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)
	status, b = pavDo(t, "GET", "/node/"+v+"?download_idx", user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)

	pavACL(t, user2Auth, "DELETE", "read", src, user1UUID)

	status, b = pavDo(t, "GET", "/node/"+v+"/index/pavidx", user1Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	status, b = pavDo(t, "GET", "/node/"+v+"?download_idx", user1Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	status, b = pavUploadIndex(t, user1Auth, v, "pavidx2", pavIndexEntry(0, 10))
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	_, has := pavIndexes(t, v)["pavidx2"]
	assert.False(t, has, "no index is stored when the sources are unreadable")

	// user1 still reads the virtual node's own document
	status, b = pavDo(t, "GET", "/node/"+v, user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)
}

// Index builds read the node's own data file, which a virtual node lacks.
func TestPavIndexVirtualBuildRefused(t *testing.T) {
	src := pavCreate(t, user1Auth, nil, []byte("line a\nline b\n"))
	v := pavVirtual(t, user1Auth, src, "")

	status, b := pavDo(t, "PUT", "/node/"+v+"/index/line", user1Auth, nil, "")
	assert.Equal(t, http.StatusBadRequest, status, "body %.300s", b)
	if errs := pavErrors(t, b); assert.Len(t, errs, 1) {
		assert.True(t, strings.Contains(errs[0], "virtual"), errs[0])
	}
	_, has := pavIndexes(t, v)["line"]
	assert.False(t, has, "no index entry (and no index lock) is left behind")
}

// GET /node/{id}/index/{type} on a public-read node, like GET /node/{id}.
func TestPavIndexGetPublicRead(t *testing.T) {
	id := pavCreate(t, user1Auth, nil, []byte("pav public index\n"))
	status, b := pavUploadIndex(t, user1Auth, id, "pavpub", pavIndexEntry(0, 3))
	if !assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		return
	}
	status, _ = pavDo(t, "GET", "/node/"+id+"/index/pavpub", user2Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, status)

	pavACL(t, user1Auth, "PUT", "public_read", id, "")
	status, b = pavDo(t, "GET", "/node/"+id+"/index/pavpub", user2Auth, nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)
	status, b = pavDo(t, "GET", "/node/"+id+"/index/pavpub", "", nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)
}

// A virtual node whose source data file is missing: the downloads answer 500
// (FileReader error) instead of panicking on a nil reader.
func TestPavVirtualMissingSourceFile(t *testing.T) {
	content := []byte("pav missing source\n")
	src := pavCreate(t, user1Auth, nil, content)
	v := pavVirtual(t, user1Auth, src, "")
	// an uploaded index for the index download (the first auto-generated size
	// index request panics on its own, see single.go idxInfo)
	status, b := pavUploadIndex(t, user1Auth, v, "pavseek", pavIndexEntry(0, 3))
	if !assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		return
	}
	status, b = pavDo(t, "GET", "/node/"+v+"?download&index=pavseek&part=1", user1Auth, nil, "")
	if !assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		return
	}
	assert.Equal(t, content[:3], b)

	dataFile := prB4DataFile(t, src)
	aside := dataFile + ".pav"
	if err := os.Rename(dataFile, aside); err != nil {
		t.Fatalf("moving data file aside: %v", err)
	}
	t.Cleanup(func() { os.Rename(aside, dataFile) })

	for _, q := range []string{"?download", "?download&seek=0&length=3", "?download&index=pavseek&part=1"} {
		status, b := pavDo(t, "GET", "/node/"+v+q, user1Auth, nil, "")
		assert.Equal(t, http.StatusInternalServerError, status, "%s: body %.300s", q, b)
		if errs := pavErrors(t, b); assert.Len(t, errs, 1, q) {
			assert.True(t, strings.Contains(errs[0], "(node.FileReader)"), "%s: %s", q, errs[0])
		}
	}

	if err := os.Rename(aside, dataFile); err != nil {
		t.Fatalf("restoring data file: %v", err)
	}
	status, b = pavDo(t, "GET", "/node/"+v+"?download", user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, content, b)
}
