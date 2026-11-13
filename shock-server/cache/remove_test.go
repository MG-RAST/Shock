package cache_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

const removeID = "a1b2c3d4-0000-4000-8000-000000000001"

// useDirs points PATH_DATA and PATH_CACHE at fresh directories and returns the
// data and cache node directories of removeID.
func useDirs(t *testing.T) (dataDir, cacheDir string) {
	t.Helper()
	root := t.TempDir()
	prevData, prevCache := conf.PATH_DATA, conf.PATH_CACHE
	t.Cleanup(func() { conf.PATH_DATA, conf.PATH_CACHE = prevData, prevCache })
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")
	sub := filepath.Join("a1", "b2", "c3", removeID)
	dataDir = filepath.Join(conf.PATH_DATA, sub)
	cacheDir = filepath.Join(conf.PATH_CACHE, sub)
	for _, d := range []string{filepath.Join(dataDir, "idx"), filepath.Join(cacheDir, "idx")} {
		must(t, os.MkdirAll(d, 0700))
	}
	cache.CacheMap = map[string]*cache.Item{}
	cache.Add(removeID, 4)
	return
}

func must(t *testing.T, err error) {
	t.Helper()
	if !assert.NoError(t, err) {
		t.FailNow()
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0700))
	must(t, os.WriteFile(p, []byte("data"), 0600))
}

func link(t *testing.T, target, p string) {
	t.Helper()
	must(t, os.Symlink(target, p))
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// The layout written by an S3 import or FMOpen download: real files in the
// cache node dir, one symlink per file in the data node dir.
func TestRemoveDeletesCacheDirAndLinksIntoIt(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	root := filepath.Dir(conf.PATH_DATA)

	write(t, filepath.Join(cacheDir, removeID+".data"))
	write(t, filepath.Join(cacheDir, "idx", "bai.idx"))
	write(t, filepath.Join(cacheDir, "idx", "rel.idx"))
	outside := filepath.Join(root, "outside", "keep.txt")
	write(t, outside)
	// a symlink inside the cache dir pointing out must not be followed
	link(t, outside, filepath.Join(cacheDir, "idx", "out.idx"))
	link(t, filepath.Dir(outside), filepath.Join(cacheDir, "outdir"))
	// the cache dir of another node whose id starts with removeID
	otherCache := cacheDir + "x"
	write(t, filepath.Join(otherCache, "other.data"))

	link(t, filepath.Join(cacheDir, removeID+".data"), filepath.Join(dataDir, removeID+".data"))
	write(t, filepath.Join(dataDir, removeID+".bson"))
	link(t, filepath.Join(cacheDir, "idx", "bai.idx"), filepath.Join(dataDir, "idx", "bai.idx"))
	rel, err := filepath.Rel(filepath.Join(dataDir, "idx"), filepath.Join(cacheDir, "idx", "rel.idx"))
	must(t, err)
	link(t, rel, filepath.Join(dataDir, "idx", "rel.idx"))
	write(t, filepath.Join(dataDir, "idx", "real.idx"))
	link(t, outside, filepath.Join(dataDir, "idx", "foreign.idx"))
	link(t, filepath.Join(otherCache, "other.data"), filepath.Join(dataDir, "other.data"))
	link(t, filepath.Join(cacheDir, "missing"), filepath.Join(dataDir, "dangling"))

	must(t, cache.Remove(removeID))

	assert.False(t, exists(cacheDir), "cache node dir removed")
	for _, gone := range []string{removeID + ".data", "idx/bai.idx", "idx/rel.idx", "dangling"} {
		assert.False(t, exists(filepath.Join(dataDir, gone)), "link %s into the cache dir removed", gone)
	}
	for _, kept := range []string{removeID + ".bson", "idx/real.idx", "idx/foreign.idx", "other.data"} {
		assert.True(t, exists(filepath.Join(dataDir, kept)), "%s kept", kept)
	}
	assert.True(t, exists(outside), "target of a symlink in the cache dir kept")
	assert.True(t, exists(filepath.Join(otherCache, "other.data")), "other cache dir kept")
	assert.NotContains(t, cache.CacheMap, removeID)
}

// FMOpen's index download links the whole idx directory.
func TestRemoveIdxDirectoryLink(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	write(t, filepath.Join(cacheDir, "idx", "bai.idx"))
	must(t, os.Remove(filepath.Join(dataDir, "idx")))
	link(t, filepath.Join(cacheDir, "idx"), filepath.Join(dataDir, "idx"))

	must(t, cache.Remove(removeID))
	assert.False(t, exists(filepath.Join(dataDir, "idx")))
	assert.False(t, exists(cacheDir))
	assert.True(t, exists(dataDir))
}

// idx linked to some other directory: Remove does not descend into it.
func TestRemoveDoesNotFollowForeignIdxLink(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	write(t, filepath.Join(cacheDir, removeID+".data"))
	foreign := filepath.Join(filepath.Dir(conf.PATH_DATA), "foreign-idx")
	must(t, os.MkdirAll(foreign, 0700))
	link(t, filepath.Join(cacheDir, removeID+".data"), filepath.Join(foreign, "l.idx"))
	must(t, os.Remove(filepath.Join(dataDir, "idx")))
	link(t, foreign, filepath.Join(dataDir, "idx"))

	must(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(foreign, "l.idx")))
	assert.True(t, exists(filepath.Join(dataDir, "idx")))
}

// Without a cached copy (host_mode=master), the data dir is left alone.
func TestRemoveWithRealDataFiles(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	write(t, filepath.Join(dataDir, removeID+".data"))
	write(t, filepath.Join(dataDir, removeID+".bson"))
	write(t, filepath.Join(dataDir, "idx", "bai.idx"))

	must(t, cache.Remove(removeID))
	assert.False(t, exists(cacheDir))
	for _, kept := range []string{removeID + ".data", removeID + ".bson", "idx/bai.idx"} {
		assert.True(t, exists(filepath.Join(dataDir, kept)), "%s kept", kept)
	}
	// nothing cached at all is not an error
	must(t, cache.Remove(removeID))
}

func TestRemoveRefusesWhenCacheIsData(t *testing.T) {
	dataDir, _ := useDirs(t)
	conf.PATH_CACHE = conf.PATH_DATA
	write(t, filepath.Join(dataDir, removeID+".data"))

	assert.Error(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
	assert.NotContains(t, cache.CacheMap, removeID)

	// the same through a symlinked cache root
	conf.PATH_CACHE = filepath.Join(filepath.Dir(conf.PATH_DATA), "cachelink")
	link(t, conf.PATH_DATA, conf.PATH_CACHE)
	assert.Error(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
}

func TestRemoveInvalidID(t *testing.T) {
	_, cacheDir := useDirs(t)
	for _, id := range []string{"", "a1b2", "../../a1b2c3", "a1b2c3/x"} {
		assert.Error(t, cache.Remove(id), "id %q", id)
	}
	assert.True(t, exists(cacheDir))
}

func TestKeepAndLinksInto(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	write(t, filepath.Join(cacheDir, removeID+".data"))
	copyFile := filepath.Join(filepath.Dir(dataDir), "copy.data")
	link(t, filepath.Join(cacheDir, removeID+".data"), copyFile)
	realFile := filepath.Join(filepath.Dir(dataDir), "real.data")
	write(t, realFile)

	assert.True(t, cache.LinksInto(copyFile, removeID))
	assert.False(t, cache.LinksInto(realFile, removeID))
	assert.False(t, cache.LinksInto(copyFile, "a1b2c3d4-0000-4000-8000-000000000002"))

	must(t, cache.Keep(removeID))
	assert.NotContains(t, cache.CacheMap, removeID)
	must(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")), "kept cache dir survives Remove")
}
