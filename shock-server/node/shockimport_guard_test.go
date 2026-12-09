package node

import (
	"archive/zip"
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// pullLimits sets the import limits for one test.
func pullLimits(t *testing.T, idxMinTotal int64, idxMaxEntries int, bodySlack int64) {
	t.Helper()
	prevTotal, prevEntries, prevSlack := shockImportIdxMinTotal, shockImportIdxMaxEntries, shockImportBodySlack
	t.Cleanup(func() {
		shockImportIdxMinTotal, shockImportIdxMaxEntries, shockImportBodySlack = prevTotal, prevEntries, prevSlack
	})
	shockImportIdxMinTotal, shockImportIdxMaxEntries, shockImportBodySlack = idxMinTotal, idxMaxEntries, bodySlack
}

// pullRecordPlaced records the paths ShockImport puts in place; fn, if not
// nil, is called for each as well.
func pullRecordPlaced(t *testing.T, fn func(p string)) *[]string {
	t.Helper()
	var placed []string
	t.Cleanup(func() { shockImportPlaced = nil })
	shockImportPlaced = func(p string) {
		placed = append(placed, p)
		if fn != nil {
			fn(p)
		}
	}
	return &placed
}

// A peer that sends without end is cut off at the body limit, as is one that
// announces a body over the limit; nothing is left behind.
func TestPullBodyLimit(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"endless", "export archive of more than"},
		{"content-length", "export archive of 1000000000000 bytes refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := pullSetup(t, conf.HostModeMaster)
			pullLimits(t, 1024, 64, 1024)
			id := "a0b1c2d3-0000-4000-8000-00000000b001"
			n := pullNode(t, s, id, pullContent, "peer")
			chunk := bytes.Repeat([]byte("Z"), 32<<10)
			pullServe(t, func(w http.ResponseWriter, r *http.Request) {
				if c.name == "content-length" {
					w.Header().Set("Content-Length", "1000000000000")
				}
				w.WriteHeader(http.StatusOK)
				for r.Context().Err() == nil {
					if _, err := w.Write(chunk); err != nil {
						return
					}
				}
			})
			done := make(chan error, 1)
			go func() {
				err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
				done <- err
			}()
			err := waitFor(t, done, 10*time.Second, "ShockImport from an endless peer")
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), c.want)
			}
			pullAssertNothingPlaced(t, id, c.name)
		})
	}
}

// pullRawEntry adds an entry with header h and the raw (already compressed)
// body to zw.
func pullRawEntry(t *testing.T, zw *zip.Writer, h *zip.FileHeader, body []byte) {
	t.Helper()
	w, err := zw.CreateRaw(h)
	mustOK(t, err)
	_, err = w.Write(body)
	mustOK(t, err)
}

// Index files beyond the limits are all skipped, the data file is imported
// and verified: one that deflates to more than the idx total (a zip bomb),
// one that declares terabytes, several that exceed the total together, more
// entries than allowed.
func TestPullIdxLimits(t *testing.T) {
	assert.EqualValues(t, 1<<30, shockImportIdxMinTotal, "default idx total")

	id := "a0b1c2d3-0000-4000-8000-00000000bad0"
	declared := func() []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create(id + ".data")
		mustOK(t, err)
		_, err = w.Write([]byte(pullContent))
		mustOK(t, err)
		pullRawEntry(t, zw, &zip.FileHeader{Name: "idx/record.idx", Method: zip.Store, UncompressedSize64: 1 << 40, CompressedSize64: 4}, []byte("tiny"))
		mustOK(t, zw.Close())
		return buf.Bytes()
	}()
	zeros := string(make([]byte, 1<<20))
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		for _, c := range []struct {
			name    string
			archive []byte
		}{
			{"bomb", pullZip(t, pullEntry{name: id + ".data", body: pullContent}, pullEntry{name: "idx/record.idx", body: zeros})},
			{"declared", declared},
			{"sum", pullZip(t, pullEntry{name: id + ".data", body: pullContent},
				pullEntry{name: "idx/a.idx", body: strings.Repeat("a", 1000)},
				pullEntry{name: "idx/b.idx", body: strings.Repeat("b", 1000)},
				pullEntry{name: "idx/c.idx", body: strings.Repeat("c", 100)})},
			{"too many", pullZip(t, pullEntry{name: id + ".data", body: pullContent},
				pullEntry{name: "idx/1.idx", body: "1"}, pullEntry{name: "idx/2.idx", body: "2"},
				pullEntry{name: "idx/3.idx", body: "3"}, pullEntry{name: "idx/4.idx", body: "4"})},
		} {
			t.Run(mode+":"+c.name, func(t *testing.T) {
				s := pullSetup(t, mode)
				pullLimits(t, 2048, 3, 1<<20)
				n := pullNode(t, s, id, pullContent, "peer")
				pullServeZip(t, c.archive)
				err, sum := ShockImport(id, n, conf.LocationsMap["peer"])
				mustOK(t, err)
				assert.Equal(t, md5Of(pullContent), sum)
				assert.Equal(t, pullContent, readData(t, dataPath(id)))
				if mode == conf.HostModeCache {
					assert.Equal(t, []string{id + ".data@", "idx/"}, pullListing(t, uuid2Path(id)))
					assert.Equal(t, []string{id + ".data"}, pullListing(t, uuid2CachePath(id)), "no index file, no temporary file")
				} else {
					assert.Equal(t, []string{id + ".data", "idx/"}, pullListing(t, uuid2Path(id)), "no index file, no temporary file")
					assert.Nil(t, pullListing(t, uuid2CachePath(id)))
				}
			})
		}
	}

	// a wrong data file is refused as before, with the index files skipped
	t.Run("skip, bad md5", func(t *testing.T) {
		pullLimits(t, 2048, 3, 1<<20)
		pullImportFails(t, conf.HostModeMaster, declared, -1, md5Of("other"), "md5 of the data file")
	})

	// the idx total is at least 4 x the file size (a line index of short lines)
	t.Run("4 x file size", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeMaster)
		pullLimits(t, 16, 3, 1<<20)
		id := "a0b1c2d3-0000-4000-8000-00000000b00d"
		n := pullNode(t, s, id, pullContent, "peer")
		pullServeZip(t, pullZip(t, pullEntry{name: id + ".data", body: pullContent},
			pullEntry{name: "idx/line.idx", body: strings.Repeat("1", 4*len(pullContent))}))
		err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
		mustOK(t, err)
		assert.Equal(t, []string{id + ".data", "idx/", "idx/line.idx"}, pullListing(t, uuid2Path(id)))
	})

	// within the limits: imported
	t.Run("at the limits", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeMaster)
		pullLimits(t, 2048, 3, 1<<20)
		id := "a0b1c2d3-0000-4000-8000-00000000b002"
		n := pullNode(t, s, id, pullContent, "peer")
		pullServeZip(t, pullZip(t, pullEntry{name: id + ".data", body: pullContent},
			pullEntry{name: "idx/1.idx", body: strings.Repeat("1", 1000)},
			pullEntry{name: "idx/2.idx", body: strings.Repeat("2", 1000)},
			pullEntry{name: "idx/3.idx", body: strings.Repeat("3", 48)}))
		err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
		mustOK(t, err)
		assert.Equal(t, []string{id + ".data", "idx/", "idx/1.idx", "idx/2.idx", "idx/3.idx"}, pullListing(t, uuid2Path(id)))
	})
}

// The data file is put in place first, the index files after it.
func TestPullImportOrder(t *testing.T) {
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run(mode, func(t *testing.T) {
			s := pullSetup(t, mode)
			id := "a0b1c2d3-0000-4000-8000-00000000b003"
			n := pullNode(t, s, id, pullContent, "peer")
			pullServeZip(t, pullGoodArchive(t, id))
			placed := pullRecordPlaced(t, nil)
			err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
			mustOK(t, err)
			idx := func(dir string) []string {
				return []string{filepath.Join(dir, "idx", "record.idx"), filepath.Join(dir, "idx", "chunkrecord.idx")}
			}
			want := append([]string{dataPath(id)}, idx(uuid2Path(id))...)
			if mode == conf.HostModeCache {
				want = append(append([]string{cachePath(id), dataPath(id)}, idx(uuid2CachePath(id))...), idx(uuid2Path(id))...)
			}
			assert.Equal(t, want, *placed)
		})
	}
}

// An index file that exists locally is neither replaced nor, when the import
// fails, removed; the other index files are imported.
func TestPullKeepsExistingIndexFiles(t *testing.T) {
	t.Run("master", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeMaster)
		id := "a0b1c2d3-0000-4000-8000-00000000b004"
		pullNode(t, s, id, pullContent, "peer")
		local := filepath.Join(uuid2Path(id), "idx", "record.idx")
		mustOK(t, os.WriteFile(local, []byte("LOCAL INDEX"), 0600))
		pullServeZip(t, pullGoodArchive(t, id))
		assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
		assert.Equal(t, "LOCAL INDEX", readData(t, local))
		assert.Equal(t, "chunk index", readData(t, filepath.Join(uuid2Path(id), "idx", "chunkrecord.idx")))
		assert.Equal(t, []string{id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, pullListing(t, uuid2Path(id)))
	})
	t.Run("cache", func(t *testing.T) {
		// an evicted copy: Evict leaves the index files and their links
		s := pullSetup(t, conf.HostModeCache)
		id := "a0b1c2d3-0000-4000-8000-00000000b005"
		pullNode(t, s, id, pullContent, "peer")
		local := filepath.Join(uuid2CachePath(id), "idx", "record.idx")
		mustOK(t, os.MkdirAll(filepath.Dir(local), 0700))
		mustOK(t, os.WriteFile(local, []byte("LOCAL INDEX"), 0600))
		mustOK(t, os.Symlink(local, filepath.Join(uuid2Path(id), "idx", "record.idx")))
		pullServeZip(t, pullGoodArchive(t, id))
		assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
		assert.Equal(t, "LOCAL INDEX", readData(t, filepath.Join(uuid2Path(id), "idx", "record.idx")))
		assert.Equal(t, "chunk index", readData(t, filepath.Join(uuid2Path(id), "idx", "chunkrecord.idx")))
		assert.Equal(t, []string{id + ".data@", "idx/", "idx/chunkrecord.idx@", "idx/record.idx@"}, pullListing(t, uuid2Path(id)))
		assert.Equal(t, []string{id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, pullListing(t, uuid2CachePath(id)))
	})
	t.Run("rollback", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeCache)
		id := "a0b1c2d3-0000-4000-8000-00000000b006"
		n := pullNode(t, s, id, pullContent, "peer")
		local := filepath.Join(uuid2CachePath(id), "idx", "record.idx")
		mustOK(t, os.MkdirAll(filepath.Dir(local), 0700))
		mustOK(t, os.WriteFile(local, []byte("LOCAL INDEX"), 0600))
		// the links cannot be made: fails after the files are in place
		mustOK(t, os.Remove(filepath.Join(uuid2Path(id), "idx")))
		mustOK(t, os.WriteFile(filepath.Join(uuid2Path(id), "idx"), nil, 0600))
		pullServeZip(t, pullGoodArchive(t, id))
		placed := pullRecordPlaced(t, nil)
		err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
		assert.ErrorContains(t, err, "not a directory")
		assert.Contains(t, *placed, filepath.Join(uuid2CachePath(id), "idx", "chunkrecord.idx"), "failed after placing")
		assert.Equal(t, "LOCAL INDEX", readData(t, local))
		assert.Equal(t, []string{"idx/", "idx/record.idx"}, pullListing(t, uuid2CachePath(id)), "only what the import created is gone")
		assert.Equal(t, []string{"idx"}, pullListing(t, uuid2Path(id)))
	})
}

// An index file that appears at the final name just before the import puts
// its own there (a local index build) is left untouched, also when the import
// fails afterwards; the other index files are imported.
func TestPullIdxPlacementNeverReplaces(t *testing.T) {
	for _, c := range []struct {
		name, mode string
		fail       bool
	}{{"master", conf.HostModeMaster, false}, {"cache", conf.HostModeCache, false}, {"rollback", conf.HostModeCache, true}} {
		t.Run(c.name, func(t *testing.T) {
			s := pullSetup(t, c.mode)
			id := "a0b1c2d3-0000-4000-8000-00000000b00e"
			n := pullNode(t, s, id, pullContent, "peer")
			destDir := uuid2Path(id)
			if c.mode == conf.HostModeCache {
				destDir = uuid2CachePath(id)
			}
			if c.fail {
				// the links cannot be made: fails after the files are in place
				mustOK(t, os.Remove(filepath.Join(uuid2Path(id), "idx")))
				mustOK(t, os.WriteFile(filepath.Join(uuid2Path(id), "idx"), nil, 0600))
			}
			local := filepath.Join(destDir, "idx", "record.idx")
			t.Cleanup(func() { shockImportBeforeIdxPlace = nil })
			shockImportBeforeIdxPlace = func(final string) {
				if final == local {
					mustOK(t, os.WriteFile(local, []byte("LOCAL INDEX"), 0600))
				}
			}
			pullServeZip(t, pullGoodArchive(t, id))
			placed := pullRecordPlaced(t, nil)
			err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
			assert.Equal(t, "LOCAL INDEX", readData(t, local))
			assert.NotContains(t, *placed, local)
			if c.fail {
				assert.ErrorContains(t, err, "not a directory")
				assert.Equal(t, []string{"idx/", "idx/record.idx"}, pullListing(t, destDir), "only what the import created is gone")
				return
			}
			mustOK(t, err)
			assert.Equal(t, "chunk index", readData(t, filepath.Join(destDir, "idx", "chunkrecord.idx")))
			assert.Equal(t, []string{id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, pullListing(t, destDir), "no temporary files")
		})
	}
}

// host_mode=cache: if an idx dir is a symlink (handleIdxZipFile links the
// data node's idx to the cache node's), it stays and only the data file is
// imported; nothing is written through it.
func TestPullIdxDirSymlinkCache(t *testing.T) {
	t.Run("data idx", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeCache)
		id := "a0b1c2d3-0000-4000-8000-00000000b007"
		pullNode(t, s, id, pullContent, "peer")
		cacheIdx := filepath.Join(uuid2CachePath(id), "idx")
		mustOK(t, os.MkdirAll(cacheIdx, 0700))
		mustOK(t, os.WriteFile(filepath.Join(cacheIdx, "record.idx"), []byte("S3 INDEX"), 0600))
		mustOK(t, os.Remove(filepath.Join(uuid2Path(id), "idx")))
		mustOK(t, os.Symlink(cacheIdx, filepath.Join(uuid2Path(id), "idx")))
		pullServeZip(t, pullGoodArchive(t, id))
		assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
		assert.True(t, pullIsSymlink(filepath.Join(uuid2Path(id), "idx")), "idx link kept")
		assert.Equal(t, "S3 INDEX", readData(t, filepath.Join(uuid2Path(id), "idx", "record.idx")))
		assert.Equal(t, []string{id + ".data", "idx/", "idx/record.idx"}, pullListing(t, uuid2CachePath(id)), "no index file imported")
	})
	t.Run("cache idx", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeCache)
		id := "a0b1c2d3-0000-4000-8000-00000000b008"
		pullNode(t, s, id, pullContent, "peer")
		outside := t.TempDir()
		mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
		mustOK(t, os.Symlink(outside, filepath.Join(uuid2CachePath(id), "idx")))
		pullServeZip(t, pullGoodArchive(t, id))
		assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
		assert.True(t, pullIsSymlink(filepath.Join(uuid2CachePath(id), "idx")), "idx link kept")
		assert.Nil(t, pullListing(t, outside), "nothing written through the link")
		assert.Equal(t, []string{id + ".data@", "idx/"}, pullListing(t, uuid2Path(id)))
	})
}

// Temporary files that a crashed import of the node left are removed at the
// start of the next import; other files stay.
func TestPullRemovesStaleTemps(t *testing.T) {
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run(mode, func(t *testing.T) {
			s := pullSetup(t, mode)
			id := "a0b1c2d3-0000-4000-8000-00000000b009"
			pullNode(t, s, id, pullContent, "peer")
			other := "a0b1c2d3-0000-4000-8000-00000000b00a"
			dirs := []string{uuid2Path(id)}
			if mode == conf.HostModeCache {
				dirs = append(dirs, uuid2CachePath(id))
			}
			stale := []string{"." + id + ".export-123.zip", "." + id + ".import-456.tmp", "." + id + ".import-.tmp"}
			keep := []string{"." + other + ".import-1.tmp", "." + id + ".import-1.tmp.keep", id + ".export-1.zip", "x." + id + ".export-1.zip"}
			for _, d := range dirs {
				mustOK(t, os.MkdirAll(d, 0700))
				for _, name := range append(append([]string{}, stale...), keep...) {
					mustOK(t, os.WriteFile(filepath.Join(d, name), []byte("x"), 0600))
				}
				mustOK(t, os.Mkdir(filepath.Join(d, "."+id+".import-dir.tmp"), 0700))
			}
			pullServeZip(t, pullGoodArchive(t, id))
			assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
			for _, d := range dirs {
				for _, name := range stale {
					assert.NoFileExists(t, filepath.Join(d, name))
				}
				for _, name := range keep {
					assert.FileExists(t, filepath.Join(d, name))
				}
				assert.DirExists(t, filepath.Join(d, "."+id+".import-dir.tmp"), "not a regular file")
			}
		})
	}
}

// host_mode=cache: if the cache dir gets pinned after the data file was put
// there (Node.Delete handed it over to a copy node), a failing import leaves
// the files in the cache dir.
func TestPullRollbackKeepsPinnedCacheFile(t *testing.T) {
	s := pullSetup(t, conf.HostModeCache)
	id := "a0b1c2d3-0000-4000-8000-00000000b00b"
	n := pullNode(t, s, id, pullContent, "peer")
	// the index links cannot be made: fails after the data file is placed
	mustOK(t, os.Remove(filepath.Join(uuid2Path(id), "idx")))
	mustOK(t, os.WriteFile(filepath.Join(uuid2Path(id), "idx"), nil, 0600))
	pullServeZip(t, pullGoodArchive(t, id))
	pullRecordPlaced(t, func(p string) {
		if p == dataPath(id) {
			mustOK(t, cache.Keep(id))
		}
	})
	err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
	assert.ErrorContains(t, err, "not a directory")
	assert.True(t, cache.Pinned(id))
	assert.True(t, pullIsRegular(cachePath(id)), "pinned cache file kept")
	assert.Equal(t, pullContent, readData(t, cachePath(id)))

	// without the pin, the same failure removes what was placed
	id2 := "a0b1c2d3-0000-4000-8000-00000000b00c"
	n2 := pullNode(t, s, id2, pullContent, "peer")
	mustOK(t, os.Remove(filepath.Join(uuid2Path(id2), "idx")))
	mustOK(t, os.WriteFile(filepath.Join(uuid2Path(id2), "idx"), nil, 0600))
	pullServeZip(t, pullGoodArchive(t, id2))
	shockImportPlaced = nil
	err, _ = ShockImport(id2, n2, conf.LocationsMap["peer"])
	assert.ErrorContains(t, err, "not a directory")
	assert.NoFileExists(t, cachePath(id2))
	assert.NoFileExists(t, dataPath(id2))
}
