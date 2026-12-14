package integration_test

import (
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestLkSizeIndexReadNodeDeletedWhileWaiting checks that a download with
// index=size on a node without a size index entry (a virtual node) that
// waits for the node lock while the node is deleted is answered with 404.
// A PUT holds the lock; a DELETE and then the read wait for it and get it in
// that order.
func TestLkSizeIndexReadNodeDeletedWhileWaiting(t *testing.T) {
	srcID := createNodeWithFile(t, user1Auth, "lk.txt", []byte("size index content\n"))
	cleanupNode(t, user1Auth, srcID)
	sr := nioForm(t, "POST", "/node", user1Auth, map[string]string{"type": "virtual", "source": srcID})
	if !assert.Equal(t, http.StatusOK, sr.Status, "create virtual node: %v", sr.Error) {
		return
	}
	id := parseNodeData(t, sr).Id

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

	deleteDone := make(chan lkResult, 1)
	go func() { deleteDone <- lkDo("DELETE", "/node/"+id, user1Auth, nil, "") }()
	select {
	case res := <-deleteDone:
		t.Fatalf("the DELETE completed while the PUT held the node lock: status %d, err %v", res.status, res.err)
	case <-time.After(time.Second):
	}
	readDone := make(chan lkResult, 1)
	go func() { readDone <- lkDo("GET", "/node/"+id+"?download&index=size&part=1", user1Auth, nil, "") }()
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
	del := <-deleteDone
	if assert.NoError(t, del.err) && !assert.Equal(t, http.StatusOK, del.status, "DELETE: %s", del.body) {
		cleanupNode(t, user1Auth, id)
	}
	read := <-readDone
	if assert.NoError(t, read.err) {
		assert.Equal(t, http.StatusNotFound, read.status, "read: %s", read.body)
	}
}

// TestLkPartsNodePathRefused checks that PUT on a parts node with path=,
// with or without a part file, is refused with 400 and leaves the source
// file in place; the parts node still takes the part afterwards.
func TestLkPartsNodePathRefused(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "lk-parts-path.txt", "content to keep")
	sr := nioForm(t, "POST", "/node", user1Auth, map[string]string{"parts": "1"})
	if !assert.Equal(t, http.StatusOK, sr.Status, "create parts node: %v", sr.Error) {
		return
	}
	id := parseNodeData(t, sr).Id
	cleanupNode(t, user1Auth, id)

	fields := [][2]string{{"path", src}, {"action", "move_file"}}
	part := []nodesB4File{{Field: "1", Filename: "part1", Content: []byte("part content")}}
	for _, files := range [][]nodesB4File{part, nil} {
		body, ct := nodesB4Multipart(t, fields, files)
		sr = parseStandardResponse(t, doRequest(t, "PUT", "/node/"+id, user1Auth, body, ct))
		assert.Equal(t, http.StatusBadRequest, sr.Status, "with part file %v: %v", files != nil, sr.Error)
		got, err := os.ReadFile(src)
		if !assert.NoError(t, err, "source file in place") {
			return
		}
		assert.Equal(t, "content to keep", string(got))
	}

	// the node still takes its part and is assembled from it
	body, ct := nodesB4Multipart(t, nil, part)
	sr = parseStandardResponse(t, doRequest(t, "PUT", "/node/"+id, user1Auth, body, ct))
	if !assert.Equal(t, http.StatusOK, sr.Status, "%v", sr.Error) {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, got := nioDownload(t, id)
		if code == http.StatusOK {
			assert.Equal(t, "part content", got)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("parts node not assembled: status %d, %s", code, got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
