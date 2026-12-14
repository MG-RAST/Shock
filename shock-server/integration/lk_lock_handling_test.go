package integration_test

import (
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// lkResult is the outcome of a request sent in a goroutine.
type lkResult struct {
	status int
	body   []byte
	err    error
}

// lkDo sends a request and returns its outcome; it does not use t, so it can
// run in a goroutine.
func lkDo(method, path, auth string, body io.Reader, contentType string) lkResult {
	req, err := http.NewRequest(method, serverURL+path, body)
	if err != nil {
		return lkResult{err: err}
	}
	req.Header.Set("Authorization", auth)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return lkResult{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return lkResult{status: resp.StatusCode, body: b, err: err}
}

// lkNodeLocked reports whether GET /locked/node lists the node id as locked.
func lkNodeLocked(t *testing.T, id string) bool {
	t.Helper()
	sr := parseStandardResponse(t, doRequest(t, "GET", "/locked/node", adminAuth, nil, ""))
	var locks []struct {
		Id     string `json:"id"`
		Locked bool   `json:"locked"`
	}
	if sr.Status != http.StatusOK || json.Unmarshal(sr.Data, &locks) != nil {
		t.Fatalf("GET /locked/node: status %d, errors %v", sr.Status, sr.Error)
	}
	for _, l := range locks {
		if l.Id == id && l.Locked {
			return true
		}
	}
	return false
}

// TestLkSizeIndexReadKeepsConcurrentUpdate checks that a download with
// index=size on a node without a size index entry (a virtual node), sent
// while a PUT holds the node lock, keeps the attributes saved by that PUT and
// adds the entry.
func TestLkSizeIndexReadKeepsConcurrentUpdate(t *testing.T) {
	content := []byte("size index content\n")
	srcID := createNodeWithFile(t, user1Auth, "lk.txt", content)
	cleanupNode(t, user1Auth, srcID)
	sr := nioForm(t, "POST", "/node", user1Auth, map[string]string{"type": "virtual", "source": srcID})
	if !assert.Equal(t, http.StatusOK, sr.Status, "create virtual node: %v", sr.Error) {
		return
	}
	id := parseNodeData(t, sr).Id
	cleanupNode(t, user1Auth, id) // runs before the cleanup of the source

	sr = parseStandardResponse(t, doRequest(t, "GET", "/node/"+id, user1Auth, nil, ""))
	var before struct {
		Indexes map[string]json.RawMessage `json:"indexes"`
	}
	if !assert.Equal(t, http.StatusOK, sr.Status) || !assert.NoError(t, json.Unmarshal(sr.Data, &before)) {
		return
	}
	if !assert.NotContains(t, before.Indexes, "size", "a virtual node has no size index entry") {
		return
	}

	// a PUT whose form is sent in two steps holds the node lock in between
	pr, pw := io.Pipe()
	defer pw.Close()
	mw := multipart.NewWriter(pw)
	putDone := make(chan lkResult, 1)
	go func() { putDone <- lkDo("PUT", "/node/"+id, user1Auth, pr, mw.FormDataContentType()) }()
	fw, err := mw.CreateFormField("attributes_str")
	if !assert.NoError(t, err) {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for !lkNodeLocked(t, id) {
		if time.Now().After(deadline) {
			t.Fatal("the PUT did not take the node lock")
		}
		time.Sleep(20 * time.Millisecond)
	}

	readDone := make(chan lkResult, 1)
	go func() { readDone <- lkDo("GET", "/node/"+id+"?download&index=size&part=1", user1Auth, nil, "") }()
	// let the read load the node and reach the lock
	select {
	case res := <-readDone:
		t.Fatalf("the read completed while the PUT held the node lock: status %d, err %v", res.status, res.err)
	case <-time.After(time.Second):
	}

	_, err = fw.Write([]byte(`{"lk":"updated"}`))
	assert.NoError(t, err)
	assert.NoError(t, mw.Close())
	assert.NoError(t, pw.Close())

	put := <-putDone
	if assert.NoError(t, put.err) {
		assert.Equal(t, http.StatusOK, put.status, "PUT: %s", put.body)
	}
	read := <-readDone
	if assert.NoError(t, read.err) {
		assert.Equal(t, http.StatusOK, read.status)
		assert.Equal(t, string(content), string(read.body))
	}

	sr = parseStandardResponse(t, doRequest(t, "GET", "/node/"+id, user1Auth, nil, ""))
	var n struct {
		Attributes map[string]interface{}     `json:"attributes"`
		Indexes    map[string]json.RawMessage `json:"indexes"`
	}
	if assert.Equal(t, http.StatusOK, sr.Status) && assert.NoError(t, json.Unmarshal(sr.Data, &n)) {
		assert.Equal(t, map[string]interface{}{"lk": "updated"}, n.Attributes, "attributes saved by the PUT are kept")
		assert.Contains(t, n.Indexes, "size", "the size index entry was added")
	}
}

// TestLkMoveFileInvalidLaterParameter checks that a move_file path upload
// with an invalid other parameter is refused with 400 and leaves the source
// file in place with its content, for POST /node and PUT /node/{id}.
func TestLkMoveFileInvalidLaterParameter(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "lk-move.txt", "content to keep")
	emptyID := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, emptyID)

	for _, c := range []struct {
		method, path string
		bad          map[string]string
	}{
		{"POST", "/node", map[string]string{"attributes_str": "{bad"}},
		{"POST", "/node", map[string]string{"priority": "high"}},
		{"POST", "/node", map[string]string{"expiration": "soon"}},
		{"PUT", "/node/" + emptyID, map[string]string{"attributes_str": "{bad"}},
	} {
		fields := map[string]string{"path": src, "action": "move_file"}
		for k, v := range c.bad {
			fields[k] = v
		}
		sr := nioForm(t, c.method, c.path, user1Auth, fields)
		if sr.Status == http.StatusOK && c.method == "POST" {
			cleanupNode(t, user1Auth, parseNodeData(t, sr).Id)
		}
		assert.Equal(t, http.StatusBadRequest, sr.Status, "%s %s %v: %v", c.method, c.path, c.bad, sr.Error)
		got, err := os.ReadFile(src)
		if !assert.NoError(t, err, "%s %s %v: source file in place", c.method, c.path, c.bad) {
			return
		}
		assert.Equal(t, "content to keep", string(got))
	}

	// the node of the refused PUT still has no file and can take the import
	sr := nioForm(t, "PUT", "/node/"+emptyID, user1Auth, map[string]string{"path": src, "action": "move_file"})
	if assert.Equal(t, http.StatusOK, sr.Status, "%v", sr.Error) {
		code, body := nioDownload(t, emptyID)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "content to keep", body)
		_, err := os.Lstat(src)
		assert.True(t, os.IsNotExist(err), "move_file removes the source")
	}
}
