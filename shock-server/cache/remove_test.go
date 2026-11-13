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
// data and cache node directories of removeID, each with an empty idx/.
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

// cachedCopy writes the layout of an S3 import or FMOpen download: the data
// file in the cache node dir and a symlink to it in the data node dir.
func cachedCopy(t *testing.T, dataDir, cacheDir string) {
	t.Helper()
	write(t, filepath.Join(cacheDir, removeID+".data"))
	link(t, filepath.Join(cacheDir, removeID+".data"), filepath.Join(dataDir, removeID+".data"))
}

func evict(t *testing.T) bool {
	t.Helper()
	evicted, err := cache.Evict(removeID)
	must(t, err)
	assert.NotContains(t, cache.CacheMap, removeID, "entry forgotten")
	return evicted
}

// Only the data file goes: the link in data and the file in cache. The .bson
// sidecar, regular files, idx/ on both sides and the non-empty cache dir stay.
func TestEvictRemovesOnlyTheDataFile(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	write(t, filepath.Join(dataDir, removeID+".bson"))
	write(t, filepath.Join(cacheDir, "idx", "bai.idx"))
	link(t, filepath.Join(cacheDir, "idx", "bai.idx"), filepath.Join(dataDir, "idx", "bai.idx"))
	write(t, filepath.Join(dataDir, "idx", "real.idx"))
	// another link into the cache dir is not the data file: it stays
	write(t, filepath.Join(cacheDir, "other"))
	link(t, filepath.Join(cacheDir, "other"), filepath.Join(dataDir, "other"))

	assert.True(t, evict(t))

	assert.False(t, exists(filepath.Join(dataDir, removeID+".data")), "data link removed")
	assert.False(t, exists(filepath.Join(cacheDir, removeID+".data")), "cached file removed")
	for _, kept := range []string{
		filepath.Join(dataDir, removeID+".bson"),
		filepath.Join(dataDir, "idx", "bai.idx"),
		filepath.Join(dataDir, "idx", "real.idx"),
		filepath.Join(dataDir, "other"),
		filepath.Join(cacheDir, "idx", "bai.idx"),
		filepath.Join(cacheDir, "other"),
	} {
		assert.True(t, exists(kept), "%s kept", kept)
	}
}

// A .bson sidecar that is a symlink into the cache dir is kept, with its target.
func TestEvictKeepsBsonLink(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	write(t, filepath.Join(cacheDir, removeID+".bson"))
	link(t, filepath.Join(cacheDir, removeID+".bson"), filepath.Join(dataDir, removeID+".bson"))

	assert.True(t, evict(t))
	assert.False(t, exists(filepath.Join(dataDir, removeID+".data")))
	assert.True(t, exists(filepath.Join(dataDir, removeID+".bson")))
	_, err := os.Stat(filepath.Join(dataDir, removeID+".bson"))
	assert.NoError(t, err, ".bson link still resolves")
}

// Nothing left but an empty idx/: the cache node dir goes, the data dir stays.
func TestEvictPrunesEmptyCacheDir(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	assert.True(t, evict(t))
	assert.False(t, exists(cacheDir))
	assert.True(t, exists(filepath.Join(dataDir, "idx")))
}

// FMOpen's index download links the whole idx dir: keep it even when empty.
func TestEvictKeepsLinkedIdxDir(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	must(t, os.Remove(filepath.Join(dataDir, "idx")))
	link(t, filepath.Join(cacheDir, "idx"), filepath.Join(dataDir, "idx"))

	assert.True(t, evict(t))
	assert.True(t, exists(filepath.Join(cacheDir, "idx")))
	_, err := os.Stat(filepath.Join(dataDir, "idx"))
	assert.NoError(t, err, "data idx link still resolves")
}

// A dangling data link into the cache dir is removed, so FMOpen downloads again.
func TestEvictDanglingLink(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	link(t, filepath.Join(cacheDir, removeID+".data"), filepath.Join(dataDir, removeID+".data"))
	assert.True(t, evict(t))
	assert.False(t, exists(filepath.Join(dataDir, removeID+".data")))
}

// No data file, a real data file, or a link somewhere else: not a cached
// copy. Nothing is deleted and the entry is forgotten.
func TestEvictNotACachedCopy(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		dataDir, cacheDir := useDirs(t)
		write(t, filepath.Join(cacheDir, removeID+".data"))
		assert.False(t, evict(t))
		assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")))
		assert.True(t, exists(dataDir))
	})
	t.Run("regular file", func(t *testing.T) {
		dataDir, cacheDir := useDirs(t)
		write(t, filepath.Join(dataDir, removeID+".data"))
		write(t, filepath.Join(cacheDir, removeID+".data"))
		assert.False(t, evict(t))
		assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
		assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")))
	})
	t.Run("link into another cache dir", func(t *testing.T) {
		dataDir, cacheDir := useDirs(t)
		other := cacheDir + "x"
		write(t, filepath.Join(other, removeID+".data"))
		write(t, filepath.Join(cacheDir, removeID+".data"))
		link(t, filepath.Join(other, removeID+".data"), filepath.Join(dataDir, removeID+".data"))
		assert.False(t, evict(t))
		assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
		assert.True(t, exists(filepath.Join(other, removeID+".data")))
		assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")))
	})
}

func TestEvictPinned(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	must(t, cache.Keep(removeID))
	assert.True(t, cache.Pinned(removeID))
	assert.False(t, evict(t))
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
	assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")))
}

func TestEvictRefusesWhenCacheIsData(t *testing.T) {
	dataDir, _ := useDirs(t)
	conf.PATH_CACHE = conf.PATH_DATA
	write(t, filepath.Join(dataDir, removeID+".data"))

	_, err := cache.Evict(removeID)
	assert.Error(t, err)
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))

	// the same through a symlinked cache root
	conf.PATH_CACHE = filepath.Join(filepath.Dir(conf.PATH_DATA), "cachelink")
	link(t, conf.PATH_DATA, conf.PATH_CACHE)
	_, err = cache.Evict(removeID)
	assert.Error(t, err)
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
}

func TestEvictAndRemoveInvalidID(t *testing.T) {
	_, cacheDir := useDirs(t)
	for _, id := range []string{"", "a1b2", "../../a1b2c3", "a1b2c3/x"} {
		_, err := cache.Evict(id)
		assert.Error(t, err, "id %q", id)
		assert.Error(t, cache.Remove(id), "id %q", id)
	}
	assert.True(t, exists(cacheDir))
}

func TestIsCachedCopy(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	assert.False(t, cache.IsCachedCopy(removeID), "no data file")
	write(t, filepath.Join(dataDir, removeID+".data"))
	assert.False(t, cache.IsCachedCopy(removeID), "regular data file")
	must(t, os.Remove(filepath.Join(dataDir, removeID+".data")))
	cachedCopy(t, dataDir, cacheDir)
	assert.True(t, cache.IsCachedCopy(removeID))
}

// Remove is for deleted nodes: the data node dir is gone, the whole cache
// node dir goes, without following symlinks inside it.
func TestRemoveDeletedNode(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	write(t, filepath.Join(cacheDir, removeID+".data"))
	write(t, filepath.Join(cacheDir, "idx", "bai.idx"))
	outside := filepath.Join(filepath.Dir(conf.PATH_DATA), "outside", "keep.txt")
	write(t, outside)
	link(t, outside, filepath.Join(cacheDir, "idx", "out.idx"))
	link(t, filepath.Dir(outside), filepath.Join(cacheDir, "outdir"))
	otherCache := cacheDir + "x"
	write(t, filepath.Join(otherCache, "other.data"))
	must(t, os.RemoveAll(dataDir))

	must(t, cache.Remove(removeID))
	assert.False(t, exists(cacheDir))
	assert.True(t, exists(outside), "target of a symlink in the cache dir kept")
	assert.True(t, exists(filepath.Join(otherCache, "other.data")), "other cache dir kept")
	assert.NotContains(t, cache.CacheMap, removeID)
	// nothing cached at all is not an error
	must(t, cache.Remove(removeID))
}

func TestRemoveRefusesWhileDataDirExists(t *testing.T) {
	dataDir, cacheDir := useDirs(t)
	cachedCopy(t, dataDir, cacheDir)
	assert.Error(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(dataDir, removeID+".data")))
	assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")))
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

	assert.False(t, cache.Pinned(removeID))
	must(t, cache.Keep(removeID))
	assert.True(t, cache.Pinned(removeID))
	assert.NotContains(t, cache.CacheMap, removeID)
	must(t, os.RemoveAll(dataDir))
	must(t, cache.Remove(removeID))
	assert.True(t, exists(filepath.Join(cacheDir, removeID+".data")), "pinned cache dir survives Remove")
}

func TestKeepFailsWithoutCacheDir(t *testing.T) {
	_, cacheDir := useDirs(t)
	must(t, os.RemoveAll(cacheDir))
	assert.Error(t, cache.Keep(removeID))
}
