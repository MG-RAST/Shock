package integration_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// Path uploads (POST /node with path and action). The test writes the files
// to import below the server's first [Paths] local_paths entry, so it needs
// the server on the same filesystem (it.sh runs it on the same host); it
// skips without SHOCK_CONFIG or without local_paths. Each test works in a
// fresh directory below that entry and removes it.

// nioImportDir returns a fresh directory below the server's local_paths.
func nioImportDir(t *testing.T) string {
	t.Helper()
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server's local_paths")
	}
	c, err := conf.ReadINI(cfgPath)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	local, _ := c.String("Paths", "local_paths")
	root := strings.TrimSpace(strings.Split(local, ",")[0])
	if !filepath.IsAbs(root) {
		t.Skip("server has no absolute [Paths] local_paths entry")
	}
	if !assert.NoError(t, os.MkdirAll(root, 0o700)) {
		t.FailNow()
	}
	dir, err := os.MkdirTemp(root, "nio-")
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// nioWrite creates the file dir/rel with content.
func nioWrite(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	if !assert.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700)) || !assert.NoError(t, os.WriteFile(p, []byte(content), 0o600)) {
		t.FailNow()
	}
	return p
}

// nioForm sends a multipart form with fields only.
func nioForm(t *testing.T, method, path, auth string, fields map[string]string) standardResponse {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if !assert.NoError(t, w.WriteField(k, v)) {
			t.FailNow()
		}
	}
	if !assert.NoError(t, w.Close()) {
		t.FailNow()
	}
	return parseStandardResponse(t, doRequest(t, method, path, auth, &buf, w.FormDataContentType()))
}

// nioImport creates a node from path with action; it returns the response
// and registers the deletion of a created node.
func nioImport(t *testing.T, path, action string) (standardResponse, nodeData) {
	t.Helper()
	sr := nioForm(t, "POST", "/node", user1Auth, map[string]string{"path": path, "action": action})
	var nd nodeData
	if sr.Status == http.StatusOK {
		nd = parseNodeData(t, sr)
		cleanupNode(t, user1Auth, nd.Id)
	}
	return sr, nd
}

func nioDownload(t *testing.T, id string) (int, string) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?download", user1Auth, nil, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestNioPathImportCopyFile(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "copy.txt", "copied content")
	sr, nd := nioImport(t, src, "copy_file")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	assert.Equal(t, "copy.txt", nd.File.Name)
	code, body := nioDownload(t, nd.Id)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "copied content", body)
	_, err := os.Stat(src)
	assert.NoError(t, err, "copy_file leaves the source")
}

// move_file used to panic in the request (nil FileInfo).
func TestNioPathImportMoveFile(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "move.txt", "moved content")
	sr, nd := nioImport(t, src, "move_file")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	assert.Equal(t, "move.txt", nd.File.Name)
	code, body := nioDownload(t, nd.Id)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "moved content", body)
	_, err := os.Lstat(src)
	assert.True(t, os.IsNotExist(err), "move_file removes the source")
}

// A kept file with a name that is not <uuid>.data downloads; after a
// directory component is replaced by a symlink leading out of local_paths
// the download fails instead of serving the other file.
func TestNioPathImportKeepFile(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "sub/foo.txt", "kept content")
	outside := t.TempDir()
	nioWrite(t, outside, "foo.txt", "outside content")

	sr, nd := nioImport(t, src, "keep_file")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	assert.Equal(t, "foo.txt", nd.File.Name)
	code, body := nioDownload(t, nd.Id)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "kept content", body)

	sub := filepath.Join(dir, "sub")
	if !assert.NoError(t, os.Rename(sub, sub+".orig")) || !assert.NoError(t, os.Symlink(outside, sub)) {
		return
	}
	code, body = nioDownload(t, nd.Id)
	assert.NotEqual(t, http.StatusOK, code)
	assert.NotContains(t, body, "outside content")

	// keep_file of a name like a Shock data file is refused
	dataName := nioWrite(t, dir, "0123abcd-0000-4000-8000-0123456789ab.data", "x")
	sr, _ = nioImport(t, dataName, "keep_file")
	assert.Equal(t, http.StatusBadRequest, sr.Status)
}

// A symlink leading out of local_paths and a FIFO are refused (400), the
// FIFO without hanging the request.
func TestNioPathImportRefused(t *testing.T) {
	dir := nioImportDir(t)
	outside := t.TempDir()
	secret := nioWrite(t, outside, "secret.txt", "secret")
	link := filepath.Join(dir, "out.txt")
	if !assert.NoError(t, os.Symlink(secret, link)) {
		return
	}
	for _, action := range []string{"copy_file", "move_file", "keep_file"} {
		sr, _ := nioImport(t, link, action)
		assert.Equal(t, http.StatusBadRequest, sr.Status, action)
	}
	_, err := os.Stat(secret)
	assert.NoError(t, err)

	fifo := filepath.Join(dir, "fifo")
	if !assert.NoError(t, syscall.Mkfifo(fifo, 0o600)) {
		return
	}
	sr, _ := nioImport(t, fifo, "copy_file")
	assert.Equal(t, http.StatusBadRequest, sr.Status)
}

// download_post of a kept file posts the file opened through local_paths;
// once a directory component leads out of local_paths nothing is posted. A
// bai index or samtools request on a kept file answers 400 (samtools would
// open the file by path).
func TestNioKeepFileDownloadPostAndBam(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "sub/post.bam", "kept content")
	outside := t.TempDir()
	nioWrite(t, outside, "post.bam", "outside content")
	sr, nd := nioImport(t, src, "keep_file")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}

	sr = parseStandardResponse(t, doRequest(t, "GET", "/node/"+nd.Id+"?download&index=bai", user1Auth, nil, ""))
	assert.Equal(t, http.StatusBadRequest, sr.Status, "samtools view of a kept file")
	sr = parseStandardResponse(t, doRequest(t, "PUT", "/node/"+nd.Id+"/index/bai", user1Auth, nil, ""))
	assert.Equal(t, http.StatusBadRequest, sr.Status, "bai index of a kept file")

	target, _ := url.Parse(serverURL)
	var posts atomic.Int32
	rp := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		r.Header.Set("Authorization", user1Auth)
		rp.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	postPath := "/node/" + nd.Id + "?download_post&post_url=" + url.QueryEscape(proxy.URL)

	sr = parseStandardResponse(t, doRequest(t, "GET", postPath, user1Auth, nil, ""))
	if assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		copied := parseNodeData(t, sr)
		cleanupNode(t, user1Auth, copied.Id)
		assert.Equal(t, "post.bam", copied.File.Name)
		code, body := nioDownload(t, copied.Id)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "kept content", body)
	}

	sub := filepath.Join(dir, "sub")
	if !assert.NoError(t, os.Rename(sub, sub+".orig")) || !assert.NoError(t, os.Symlink(outside, sub)) {
		return
	}
	posts.Store(0)
	sr = parseStandardResponse(t, doRequest(t, "GET", postPath, user1Auth, nil, ""))
	assert.NotEqual(t, http.StatusOK, sr.Status)
	assert.Equal(t, int32(0), posts.Load(), "nothing posted")
}
