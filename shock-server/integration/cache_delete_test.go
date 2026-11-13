package integration_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// cacheDirs returns the server's data and cache directories; it skips the
// test when the configuration is not available or has no cache_path.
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

// moveToCache turns the node's data file into a cached copy the way an S3
// download does: the real file and an index go to the cache node directory,
// the data node directory gets symlinks to them. It returns the cache node dir.
func moveToCache(t *testing.T, dataDir, cacheDir, id string) string {
	t.Helper()
	nodeData := prB4NodeDir(dataDir, id)
	nodeCache := prB4NodeDir(cacheDir, id)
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

func TestNodeDeleteRemovesCacheDir(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("cached copy of a node")
	id := createNodeWithFile(t, user1Auth, "cached.txt", content)
	cleanupNode(t, user1Auth, id)
	nodeCache := moveToCache(t, dataDir, cacheDir, id)

	// another node's cached copy must survive
	other := createNodeWithFile(t, user1Auth, "other.txt", []byte("other"))
	cleanupNode(t, user1Auth, other)
	otherCache := moveToCache(t, dataDir, cacheDir, other)

	status, body := download(t, user1Auth, id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, status))
	assert.Equal(t, content, body, "served through the symlink into the cache")

	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, id)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, id)), "data node dir removed")
	assert.False(t, pathExists(nodeCache), "cache node dir removed")
	assert.True(t, pathExists(filepath.Join(otherCache, other+".data")), "other cache dir kept")
	status, body = download(t, user1Auth, other)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("other"), body)
}

func TestNodeDeleteWithoutCachedCopy(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	id := createNodeWithFile(t, user1Auth, "plain.txt", []byte("plain"))
	cleanupNode(t, user1Auth, id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, id)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, id)))
	assert.False(t, pathExists(prB4NodeDir(cacheDir, id)))
}

// A copy node takes over the data file of the deleted node; when that file is
// a symlink into the cache, the cache node dir has to stay.
func TestNodeDeleteKeepsCacheDirOfCopyNode(t *testing.T) {
	dataDir, cacheDir := cacheDirs(t)
	content := []byte("shared by a copy node")
	src := createNodeWithFile(t, user1Auth, "src.txt", content)
	cleanupNode(t, user1Auth, src)
	nodeCache := moveToCache(t, dataDir, cacheDir, src)
	cp := prB4Create(t, user1Auth, "", nil, nil, map[string]string{"copy_data": src})

	prB4Fatal(t, assert.Equal(t, http.StatusOK, deleteStatus(t, user1Auth, src)))
	assert.False(t, pathExists(prB4NodeDir(dataDir, src)), "data node dir removed")
	assert.True(t, pathExists(filepath.Join(nodeCache, src+".data")), "cache node dir kept for the copy node")

	status, body := download(t, user1Auth, cp)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, content, body, "copy node still readable")
}
