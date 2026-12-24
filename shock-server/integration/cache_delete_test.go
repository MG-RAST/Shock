package integration_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// These tests change and inspect the server's data and cache directories
// directly, so they need the server on the same filesystem (it.sh runs it on
// the same host). They skip without SHOCK_CONFIG or [Cache] cache_path, and
// fail, not pass, when the configured directories are not the ones the server
// writes to: every test first checks that the server's data file of a fresh
// node is visible at the expected path and that the cache node directory it
// works on exists before the delete.

// cacheDirs returns the server's data and cache directories.
func cacheDirs(t *testing.T) (dataDir, cacheDir string) {
	t.Helper()
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server directories")
	}
	c, err := conf.ReadINI(cfgPath)
	prB4Fatal(t, assert.NoError(t, err))
	dataDir, err = c.String("Paths", "data")
	prB4Fatal(t, assert.NoError(t, err))
	cacheDir, _ = c.String("Cache", "cache_path")
	if cacheDir == "" {
		t.Skip("server has no [Cache] cache_path")
	}
	dataDir, _ = filepath.Abs(dataDir)
	cacheDir, _ = filepath.Abs(cacheDir)
	return
}

// newCacheNode creates a node with content and checks that the server wrote
// its data file where this process looks for it.
func newCacheNode(t *testing.T, dataDir, name string, content []byte) string {
	t.Helper()
	id := createNodeWithFile(t, user1Auth, name, content)
	cleanupNode(t, user1Auth, id)
	dataFile := filepath.Join(prB4NodeDir(dataDir, id), id+".data")
	got, err := os.ReadFile(dataFile)
	prB4Fatal(t, assert.NoError(t, err, "the server's data file must be visible to the test at %s (shared filesystem required)", dataFile))
	prB4Fatal(t, assert.Equal(t, content, got))
	return id
}

// moveToCache turns the node's data file into a cached copy the way an S3
// download does: the real file and an index go to the cache node directory,
// the data node directory gets symlinks to them. It returns the cache node dir.
func moveToCache(t *testing.T, dataDir, cacheDir, id string) string {
	t.Helper()
	nodeData := prB4NodeDir(dataDir, id)
	nodeCache := prB4NodeDir(cacheDir, id)
	prB4Fatal(t, assert.False(t, pathExists(nodeCache), "cache node dir of a new node must not exist yet"))
	prB4Fatal(t, assert.NoError(t, os.MkdirAll(filepath.Join(nodeCache, "idx"), 0700)))
	t.Cleanup(func() { os.RemoveAll(nodeCache) })
	dataFile := filepath.Join(nodeData, id+".data")
	prB4Fatal(t, assert.NoError(t, os.Rename(dataFile, filepath.Join(nodeCache, id+".data"))))
	prB4Fatal(t, assert.NoError(t, os.Symlink(filepath.Join(nodeCache, id+".data"), dataFile)))
	idx := filepath.Join(nodeCache, "idx", "test.idx")
	prB4Fatal(t, assert.NoError(t, os.WriteFile(idx, []byte("idx"), 0600)))
	prB4Fatal(t, assert.NoError(t, os.MkdirAll(filepath.Join(nodeData, "idx"), 0700)))
	prB4Fatal(t, assert.NoError(t, os.Symlink(idx, filepath.Join(nodeData, "idx", "test.idx"))))
	return nodeCache
}

func download(t *testing.T, auth, id string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?download", auth, nil, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	prB4Fatal(t, assert.NoError(t, err))
	return resp.StatusCode, body
}

func deleteStatus(t *testing.T, auth, id string) int {
	t.Helper()
	sr := parseStandardResponse(t, doRequest(t, "DELETE", "/node/"+id, auth, nil, ""))
	return sr.Status
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// linksInto reports whether p is a symlink whose target lies in dir.
func linksInto(p, dir string) bool {
	target, err := os.Readlink(p)
	return err == nil && strings.HasPrefix(target, dir+string(filepath.Separator))
}

func TestNodeDeleteRemovesCacheDir(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("cached copy of a node")
	id := newCacheNode(t, dataDir, "cached.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, id)

	// another node's cached copy must survive
	other := newCacheNode(t, dataDir, "other.txt", []byte("other"))
	otherCache := moveToCache(t, dataDir, cacheDir, other)

	status, body := download(t, user1Auth, id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, status))
	assert.Equal(t, content, body, "served through the symlink into the cache")

	prB4Fatal(t, assert.True(t, pathExists(filepath.Join(nodeCache, id+".data")), "cache node dir exists before the delete"))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, id)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, id)), "data node dir removed")
	assert.False(t, pathExists(nodeCache), "cache node dir removed")
	assert.True(t, pathExists(filepath.Join(otherCache, other+".data")), "other cache dir kept")
	status, body = download(t, user1Auth, other)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("other"), body)
}

// host_mode=master: ShockImport leaves an empty cache/<..>/<id>/idx dir next
// to the real data file. Deleting the node removes it too.
func TestNodeDeleteWithoutCachedCopy(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	id := newCacheNode(t, dataDir, "plain.txt", []byte("plain"))
	nodeCache := prB4NodeDir(cacheDir, id)
	prB4Fatal(t, assert.NoError(t, os.MkdirAll(filepath.Join(nodeCache, "idx"), 0700)))
	t.Cleanup(func() { os.RemoveAll(nodeCache) })

	prB4Fatal(t, assert.True(t, pathExists(nodeCache), "cache node dir exists before the delete"))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, id)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, id)), "data node dir removed")
	assert.False(t, pathExists(nodeCache), "cache node dir removed")
}

// assertHeldForCopy deletes src, whose data file cp uses: src is gone for
// users, its data stays for cp.
func assertHeldForCopy(t *testing.T, dataDir, src, cp string) {
	t.Helper()
	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, src)))
	assert.Equal(t, http.StatusNotFound, parseStandardResponse(t, doRequest(t, "GET", "/node/"+src, user1Auth, nil, "")).Status, "deleted node is hidden")
	assert.True(t, pathExists(prB4NodeDir(dataDir, src)), "data node dir kept for the copy node")
	assert.False(t, pathExists(filepath.Join(prB4NodeDir(dataDir, cp), cp+".data")), "nothing handed over")
	assert.Equal(t, http.StatusOK, parseStandardResponse(t, doRequest(t, "GET", "/node/"+cp, user1Auth, nil, "")).Status, "copy node still answers")
}

// Deleting a node whose data file a copy node uses keeps the file, also when
// it is a symlink into the cache.
func TestNodeDeleteKeepsCacheDirOfCopyNode(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("shared by a copy node")
	src := newCacheNode(t, dataDir, "src.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})
	cleanupNode(t, user1Auth, cp)

	assertHeldForCopy(t, dataDir, src, cp)
	assert.True(t, pathExists(filepath.Join(nodeCache, src+".data")), "cached data file kept for the copy node")
	status, body := download(t, user1Auth, cp)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, content, body, "copy node still readable")
}

// evict removes the node's cached copy the way the cache reaper does: the data
// link and the file in the cache node dir.
func evict(t *testing.T, dataDir, cacheDir, id string) {
	t.Helper()
	prB4Fatal(t, assert.NoError(t, os.Remove(filepath.Join(prB4NodeDir(dataDir, id), id+".data"))))
	prB4Fatal(t, assert.NoError(t, os.Remove(filepath.Join(prB4NodeDir(cacheDir, id), id+".data"))))
}

// The data file of a node with a copy node was evicted and cannot be fetched
// again (the node has no location). The delete does not need the file; reading
// the copy node fails cleanly.
func TestNodeDeleteWithCopyAndEvictedData(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	src := newCacheNode(t, dataDir, "src.txt", []byte("evicted, not refetchable"))
	moveToCache(t, dataDir, cacheDir, src)
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})
	cleanupNode(t, user1Auth, cp)
	evict(t, dataDir, cacheDir, src)

	assertHeldForCopy(t, dataDir, src, cp)
	status, _ := download(t, user1Auth, cp)
	assert.GreaterOrEqual(t, status, http.StatusInternalServerError, "clean failure")
}

// An older delete moved a node's cache link to a copy node without a pin and
// cleared the copy node's file.path: the copy node's data file is a symlink
// into the cache dir of the node, which no longer links there itself. Deleting
// the node leaves that cache dir (for the cleanup tool) and the copy readable.
func TestNodeDeleteLeavesCacheDirTakenOverWithoutPin(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("taken over by an older delete")
	src := newCacheNode(t, dataDir, "src.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	other := newCacheNode(t, dataDir, "other.txt", content)
	// the old takeover: src's link moved to other's data path
	otherData := filepath.Join(prB4NodeDir(dataDir, other), other+".data")
	prB4Fatal(t, assert.NoError(t, os.Remove(otherData)))
	prB4Fatal(t, assert.NoError(t, os.Rename(filepath.Join(prB4NodeDir(dataDir, src), src+".data"), otherData)))
	prB4Fatal(t, assert.True(t, linksInto(otherData, nodeCache)))

	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, src)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, src)), "data node dir removed")
	assert.True(t, pathExists(filepath.Join(nodeCache, src+".data")), "cache data file kept")
	status, body := download(t, user1Auth, other)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, content, body, "other node still readable")
}

// The same with a data file missing outside the cache (e.g. removed by hand).
func TestNodeDeleteWithCopyAndMissingData(t *testing.T) {
	dataDir, _ := cacheDirs(t)
	src := newCacheNode(t, dataDir, "src.txt", []byte("data file removed"))
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})
	cleanupNode(t, user1Auth, cp)
	prB4Fatal(t, assert.NoError(t, os.Remove(filepath.Join(prB4NodeDir(dataDir, src), src+".data"))))

	assertHeldForCopy(t, dataDir, src, cp)
	status, _ := download(t, user1Auth, cp)
	assert.GreaterOrEqual(t, status, http.StatusInternalServerError, "clean failure")
}

// POST copy_data from a node whose cached copy was evicted and cannot be
// fetched again: 503, no node is created; the source stays readable once its
// data file is back.
func TestCopyDataFromEvictedNotRefetchable(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("evicted source of a copy")
	src := newCacheNode(t, dataDir, "src.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	saved, err := os.ReadFile(filepath.Join(nodeCache, src+".data"))
	prB4Fatal(t, assert.NoError(t, err))
	evict(t, dataDir, cacheDir, src)

	tag := nodesB4Tag(t)
	rep := nodesB4Create(t, [][2]string{{"copy_data", src}, {"attributes_str", `{"b4q":"` + tag + `"}`}}, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rep.HTTP)
	assert.Equal(t, http.StatusServiceUnavailable, rep.Status)
	if assert.Len(t, rep.Errors, 1) {
		assert.Contains(t, rep.Errors[0], "copy not created: data file of "+src+" missing locally and not restorable")
	}
	assert.Equal(t, "0", nodesB4QueryCount(t, tag), "no copy node created")

	// with the data file back the copy works
	srcData := filepath.Join(prB4NodeDir(dataDir, src), src+".data")
	prB4Fatal(t, assert.NoError(t, os.WriteFile(srcData, saved, 0600)))
	rep = nodesB4Create(t, [][2]string{{"copy_data", src}, {"attributes_str", `{"b4q":"` + tag + `"}`}}, nil)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, rep.Status))
	code, body := nodesB4Download(t, nodesB4ID(t, rep))
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, content, body)
}
