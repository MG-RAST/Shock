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

// A copy node takes over the data file of the deleted node; when that file is
// a symlink into the cache, the cache node dir is pinned and stays.
func TestNodeDeleteKeepsCacheDirOfCopyNode(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("shared by a copy node")
	src := newCacheNode(t, dataDir, "src.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})
	cleanupNode(t, user1Auth, cp)

	prB4Fatal(t, assert.True(t, pathExists(filepath.Join(nodeCache, src+".data")), "cache node dir exists before the delete"))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, src)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, src)), "data node dir removed")
	assert.True(t, pathExists(filepath.Join(nodeCache, src+".data")), "cache node dir kept for the copy node")
	// the server itself pinned the directory this test looks at
	assert.True(t, pathExists(filepath.Join(nodeCache, ".shock-keep")), "pin marker written by the server")
	cpData := filepath.Join(prB4NodeDir(dataDir, cp), cp+".data")
	assert.True(t, linksInto(cpData, nodeCache), "copy node took over the symlink into the cache dir")

	status, body := download(t, user1Auth, cp)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, content, body, "copy node still readable")
}

// If the cache node dir cannot be pinned, the delete is refused before
// anything changes: the node, its data link and the copy node stay intact.
func TestNodeDeleteAbortsWhenPinFails(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("pin must succeed first")
	src := newCacheNode(t, dataDir, "src.txt", content)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})
	cleanupNode(t, user1Auth, cp)
	// read-only cache node dir: the server cannot write the pin marker
	prB4Fatal(t, assert.NoError(t, os.Chmod(nodeCache, 0500)))
	t.Cleanup(func() { os.Chmod(nodeCache, 0700) })
	if f, err := os.Create(filepath.Join(nodeCache, "probe")); err == nil {
		f.Close()
		os.Remove(filepath.Join(nodeCache, "probe"))
		t.Skip("running as a user that ignores directory permissions")
	}

	assert.NotEqual(t, http.StatusOK, deleteStatus(t, user1Auth, src), "delete refused")
	srcData := filepath.Join(prB4NodeDir(dataDir, src), src+".data")
	assert.True(t, linksInto(srcData, nodeCache), "source data link untouched")
	assert.False(t, pathExists(filepath.Join(nodeCache, ".shock-keep")))
	for _, id := range []string{src, cp} {
		status, body := download(t, user1Auth, id)
		assert.Equal(t, http.StatusOK, status, id)
		assert.Equal(t, content, body, id)
	}
}
