package integration_test

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// GET /node/{id}?export: the node directory as a zip for a peer server,
// admin only. The tests that look at or change the node directory need the
// server on the same filesystem (it.sh) and skip without SHOCK_CONFIG.

// expGet requests the export of id and returns the response and its body.
func expGet(t *testing.T, id, auth string) (*http.Response, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?export", auth, nil, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading export of %s: %v", id, err)
	}
	return resp, body
}

// expEntries returns the entries of a zip (name -> content) and fails on a
// duplicate or directory entry.
func expEntries(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("export is not a zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		_, dup := out[f.Name]
		assert.False(t, dup, "duplicate entry %s", f.Name)
		assert.False(t, f.FileInfo().IsDir(), "directory entry %s", f.Name)
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("opening entry %s: %v", f.Name, err)
		}
		c, err := io.ReadAll(rc)
		rc.Close()
		assert.NoError(t, err, f.Name)
		out[f.Name] = string(c)
	}
	return out
}

// expNodeDir returns the directory of node id on the server's disk.
func expNodeDir(t *testing.T, id string) string {
	t.Helper()
	return filepath.Dir(prB4DataFile(t, id))
}

// expIndexedNode uploads content as user1 and builds its line index.
func expIndexedNode(t *testing.T, content []byte) string {
	t.Helper()
	id := nodesB4Upload(t, "export.txt", content)
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	if rep.Status != http.StatusOK {
		t.Fatalf("creating line index: %d %v", rep.Status, rep.Errors)
	}
	nodesB4Poll(t, id, nodesB4HasIndex("line"))
	return id
}

// expAssertError checks the status (HTTP and envelope) of a refused export.
func expAssertError(t *testing.T, id, auth string, status int) standardResponse {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?export", auth, nil, "")
	assert.Equal(t, status, resp.StatusCode)
	sr := parseStandardResponse(t, resp)
	assert.Equal(t, status, sr.Status, "errors: %v", sr.Error)
	return sr
}

// An admin gets the data file, the sidecar and the index files, and nothing
// else that lies in the node directory.
func TestExpAdminGetsNodeZip(t *testing.T) {
	content := []byte("line one\nline two\nline three\n")
	id := expIndexedNode(t, content)
	dir := expNodeDir(t, id)

	// files a 2021 server would have sent along
	for _, rel := range []string{"parts/1", "idx/sub/deep.idx", "stray.txt"} {
		p := filepath.Join(dir, rel)
		if !assert.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755)) || !assert.NoError(t, os.WriteFile(p, []byte("not exported"), 0o644)) {
			return
		}
	}

	want := map[string]string{id + ".data": string(content)}
	sidecar, err := os.ReadFile(filepath.Join(dir, id+".bson"))
	if !assert.NoError(t, err, "the node has a sidecar") {
		return
	}
	want[id+".bson"] = string(sidecar)
	idx, err := os.ReadDir(filepath.Join(dir, "idx"))
	assert.NoError(t, err)
	for _, entry := range idx {
		if entry.Type().IsRegular() {
			b, err := os.ReadFile(filepath.Join(dir, "idx", entry.Name()))
			assert.NoError(t, err)
			want["idx/"+entry.Name()] = string(b)
		}
	}
	assert.Contains(t, want, "idx/line.idx")

	resp, body := expGet(t, id, adminAuth)
	if !assert.Equal(t, http.StatusOK, resp.StatusCode, string(body)) {
		return
	}
	assert.Equal(t, "application/zip", resp.Header.Get("Content-Type"))
	assert.Equal(t, "attachment; filename="+id+".zip", resp.Header.Get("Content-Disposition"))
	assert.Equal(t, want, expEntries(t, body))
}

// Only admins export: the owner gets 403, anonymous 401, also for a node
// that does not exist.
func TestExpAdminOnly(t *testing.T) {
	id := createNodeWithFile(t, user1Auth, "export.txt", []byte("owner data"))
	cleanupNode(t, user1Auth, id)
	const missing = "00000000-0000-4000-8000-000000000000"

	sr := expAssertError(t, id, user1Auth, http.StatusForbidden)
	assert.Equal(t, []string{"User Unauthorized"}, sr.Error)
	expAssertError(t, id, user2Auth, http.StatusForbidden)
	expAssertError(t, missing, user1Auth, http.StatusForbidden)
	sr = expAssertError(t, id, "", http.StatusUnauthorized)
	assert.Equal(t, []string{"No Authorization"}, sr.Error)
	expAssertError(t, missing, "", http.StatusUnauthorized)
	expAssertError(t, missing, adminAuth, http.StatusNotFound)
}

func TestExpNodeWithoutFile(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	sr := expAssertError(t, id, adminAuth, http.StatusBadRequest)
	assert.Equal(t, []string{"Node has no file"}, sr.Error)
}

func TestExpVirtualNode(t *testing.T) {
	src := createNodeWithFile(t, user1Auth, "part.txt", []byte("part data"))
	cleanupNode(t, user1Auth, src)
	rep := nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", src}}, nil)
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	sr := expAssertError(t, nodesB4ID(t, rep), adminAuth, http.StatusBadRequest)
	assert.Contains(t, strings.Join(sr.Error, " "), "virtual")
}

// A copy node has no data file of its own: no export of the source's
// directory through it.
func TestExpCopyNode(t *testing.T) {
	src := createNodeWithFile(t, user1Auth, "src.txt", []byte("source data"))
	cleanupNode(t, user1Auth, src)
	rep := nodesB4Create(t, [][2]string{{"copy_data", src}}, nil)
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	sr := expAssertError(t, nodesB4ID(t, rep), adminAuth, http.StatusBadRequest)
	assert.Contains(t, strings.Join(sr.Error, " "), "not its own")

	// the source itself exports
	resp, body := expGet(t, src, adminAuth)
	if assert.Equal(t, http.StatusOK, resp.StatusCode, string(body)) {
		assert.Equal(t, "source data", expEntries(t, body)[src+".data"])
	}
}

// A file kept in place lies in a foreign directory.
func TestExpKeepFileNode(t *testing.T) {
	dir := nioImportDir(t)
	src := nioWrite(t, dir, "kept.txt", "kept content")
	nioWrite(t, dir, "neighbour.txt", "not part of the node")
	sr, nd := nioImport(t, src, "keep_file")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	sr = expAssertError(t, nd.Id, adminAuth, http.StatusBadRequest)
	assert.Contains(t, strings.Join(sr.Error, " "), "not its own")
}

// A data file that is not on this server gives 404 and the server keeps
// answering.
func TestExpDataFileMissing(t *testing.T) {
	id := createNodeWithFile(t, user1Auth, "gone.txt", []byte("soon gone"))
	cleanupNode(t, user1Auth, id)
	if !assert.NoError(t, os.Remove(prB4DataFile(t, id))) {
		return
	}
	sr := expAssertError(t, id, adminAuth, http.StatusNotFound)
	assert.Contains(t, strings.Join(sr.Error, " "), "not present on this server")

	resp := doRequest(t, "GET", "/node/"+id, adminAuth, nil, "")
	assert.Equal(t, http.StatusOK, parseStandardResponse(t, resp).Status, "the server still answers")
}

// An index file that is a symlink to a file outside the node is left out; a
// symlink to a file of the node is exported.
func TestExpSymlinkedIndexFiles(t *testing.T) {
	content := []byte("a\nb\n")
	id := expIndexedNode(t, content)
	dir := expNodeDir(t, id)
	secret := filepath.Join(t.TempDir(), "secret")
	if !assert.NoError(t, os.WriteFile(secret, []byte("outside the node"), 0o644)) ||
		!assert.NoError(t, os.Symlink(secret, filepath.Join(dir, "idx", "outside.idx"))) ||
		!assert.NoError(t, os.Symlink(filepath.Join(dir, "idx", "line.idx"), filepath.Join(dir, "idx", "inside.idx"))) {
		return
	}

	resp, body := expGet(t, id, adminAuth)
	if !assert.Equal(t, http.StatusOK, resp.StatusCode, string(body)) {
		return
	}
	got := expEntries(t, body)
	assert.NotContains(t, got, "idx/outside.idx")
	assert.NotContains(t, string(body), "outside the node")
	assert.Equal(t, string(content), got[id+".data"])
	assert.Contains(t, got, "idx/line.idx")
	assert.Equal(t, got["idx/line.idx"], got["idx/inside.idx"])
}
