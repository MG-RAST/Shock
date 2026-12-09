package node

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

const s3pContent = "data that lives in S3 and is only cached locally"

// s3pBucket stands in for the S3 location: s3Upload copies the node's data
// file into it (reporting the outcome set in uploadErr / verified), and
// s3Download serves it back the way S3Download does (temporary file in
// PATH_CACHE, handleDataFile, md5 of what was written).
type s3pBucket struct {
	mu        sync.Mutex
	objects   map[string]string
	uploads   []string
	downloads []string
	uploadErr error
	verified  bool
}

func (b *s3pBucket) uploadCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.uploads)
}

// s3pEnv sets up the configuration of auto_upload_release (default_location
// "s3", a persistent S3 location of useEvictionConf), a guardStore and the
// bucket stand-in, and restores everything when the test ends.
func s3pEnv(t *testing.T) (*guardStore, *s3pBucket) {
	t.Helper()
	useEvictionConf(t)
	mustOK(t, os.MkdirAll(conf.PATH_CACHE, 0700))
	prevUp, prevRel, prevLoc := conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION
	prevUpload, prevDownload, prevLink, prevStore := s3Upload, s3Download, releaseLink, store
	cache.CacheMapLock.Lock()
	prevMap := cache.CacheMap
	cache.CacheMap = map[string]*cache.Item{}
	cache.CacheMapLock.Unlock()
	t.Cleanup(func() {
		conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION = prevUp, prevRel, prevLoc
		s3Upload, s3Download, releaseLink, store = prevUpload, prevDownload, prevLink, prevStore
		cache.CacheMapLock.Lock()
		cache.CacheMap = prevMap
		cache.CacheMapLock.Unlock()
	})
	conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION = true, true, "s3"

	gs := &guardStore{memStore: &memStore{nodes: map[string]*Node{}}}
	store = gs
	b := &s3pBucket{objects: map[string]string{}, verified: true}
	s3Upload = func(uuid string, n *Node, loc *conf.LocationConfig) (error, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.uploads = append(b.uploads, uuid)
		if b.uploadErr != nil {
			return b.uploadErr, false
		}
		f, err := n.OpenLocalData()
		if err != nil {
			return err, false
		}
		defer f.Close()
		body, err := io.ReadAll(f)
		if err != nil {
			return err, false
		}
		b.objects[uuid] = string(body)
		return nil, b.verified
	}
	s3Download = func(uuid string, n *Node, loc *conf.LocationConfig) (error, string) {
		b.mu.Lock()
		body, ok := b.objects[uuid]
		b.downloads = append(b.downloads, uuid)
		b.mu.Unlock()
		if !ok {
			return errors.New("NoSuchKey"), ""
		}
		tmp, err := os.CreateTemp(conf.PATH_CACHE, "")
		if err != nil {
			return err, ""
		}
		tmp.WriteString(body)
		tmp.Close()
		defer os.Remove(tmp.Name())
		return handleDataFile(tmp.Name(), uuid, "s3pDownload"), md5Of(body)
	}
	return gs, b
}

// s3pNode stores node id with its own data file (content s3pContent) in its
// data dir and an index file in idx/.
func s3pNode(t *testing.T, gs *guardStore, id string) *Node {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, "")}
	n.File.Size = int64(len(s3pContent))
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()); os.RemoveAll(uuid2CachePath(id)) })
	mustOK(t, os.WriteFile(dataPath(id), []byte(s3pContent), 0600))
	mustOK(t, os.MkdirAll(n.IndexPath(), 0700))
	mustOK(t, os.WriteFile(filepath.Join(n.IndexPath(), "record.idx"), []byte("idx"), 0600))
	gs.mu.Lock()
	gs.nodes[id] = copyNode(n)
	gs.mu.Unlock()
	return n
}

func s3pLoad(t *testing.T, gs *guardStore, id string) *Node {
	t.Helper()
	n, err := gs.Load(id)
	mustOK(t, err)
	return n
}

func s3pProcess(id string) { (&UploadManager{}).processUpload(id, 0) }

func s3pCached(id string) (*cache.Item, bool) {
	cache.CacheMapLock.RLock()
	defer cache.CacheMapLock.RUnlock()
	it, ok := cache.CacheMap[id]
	return it, ok
}

// s3pAssertReleased checks the layout FMOpen/handleDataFile leaves after a
// download: the complete file in the cache dir, an absolute symlink to it at
// the data path, the cache entry, the index file untouched in the data dir,
// nothing else left in either dir, nothing locked or in transit.
func s3pAssertReleased(t *testing.T, id string) {
	t.Helper()
	target, err := os.Readlink(dataPath(id))
	if assert.NoError(t, err, "data path is a symlink") {
		assert.Equal(t, cachePath(id), target)
	}
	fi, err := os.Lstat(cachePath(id))
	if assert.NoError(t, err) {
		assert.True(t, fi.Mode().IsRegular(), "cache file is a regular file")
	}
	body, err := os.ReadFile(dataPath(id))
	assert.NoError(t, err)
	assert.Equal(t, s3pContent, string(body))
	assert.True(t, cache.IsCachedCopy(id))
	if it, ok := s3pCached(id); assert.True(t, ok, "registered with cache.Add") {
		assert.Equal(t, int64(len(s3pContent)), it.Size)
	}
	ifi, err := os.Lstat(filepath.Join(uuid2Path(id), "idx", "record.idx"))
	if assert.NoError(t, err, "index file stays") {
		assert.True(t, ifi.Mode().IsRegular())
	}
	assert.ElementsMatch(t, []string{id + ".data"}, s3pNames(t, uuid2CachePath(id)), "cache dir")
	var dataDir []string // the .bson sidecar exists once the node was saved
	for _, name := range s3pNames(t, uuid2Path(id)) {
		if name != id+".bson" {
			dataDir = append(dataDir, name)
		}
	}
	assert.ElementsMatch(t, []string{id + ".data", "idx"}, dataDir, "data dir")
	assert.True(t, lockFree(id))
	assert.Empty(t, conf.TransitMap)
}

// s3pAssertKept checks that the data file of id is still the regular file
// in the data dir and that nothing went to the cache.
func s3pAssertKept(t *testing.T, id string) {
	t.Helper()
	fi, err := os.Lstat(dataPath(id))
	if assert.NoError(t, err) {
		assert.True(t, fi.Mode().IsRegular(), "data file is still a regular file")
	}
	body, _ := os.ReadFile(dataPath(id))
	assert.Equal(t, s3pContent, string(body))
	_, err = os.Lstat(cachePath(id))
	assert.True(t, os.IsNotExist(err), "no cache file")
	_, ok := s3pCached(id)
	assert.False(t, ok, "no cache entry")
	assert.True(t, lockFree(id))
}

func s3pNames(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	mustOK(t, err)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return
}

func TestS3pReleaseAfterUpload(t *testing.T) {
	gs, b := s3pEnv(t)
	id := uid("s3p-release")
	s3pNode(t, gs, id)

	s3pProcess(id)

	assert.Equal(t, []string{id}, b.uploads)
	assert.Equal(t, s3pContent, b.objects[id])
	assert.True(t, s3pLoad(t, gs, id).storedAt("s3"), "stored location saved")
	s3pAssertReleased(t, id)

	// reads go through the link, without a download
	f, err := FMOpen(dataPath(id))
	if assert.NoError(t, err) {
		body, _ := io.ReadAll(f)
		f.Close()
		assert.Equal(t, s3pContent, string(body))
	}
	r, err := s3pLoad(t, gs, id).FileReader()
	if assert.NoError(t, err) {
		buf := make([]byte, len(s3pContent))
		_, err = r.ReadAt(buf, 0)
		assert.NoError(t, err)
		assert.Equal(t, s3pContent, string(buf))
		r.Close()
	}
	assert.Empty(t, b.downloads)

	// a second run (node found stored) leaves the cached copy alone
	s3pProcess(id)
	assert.Len(t, b.uploads, 1)
	s3pAssertReleased(t, id)
}

// TestS3pReleaseExistingLocationEntry: a stored=false entry of the default
// location (added through the locations API) is marked stored by the upload,
// and the file is released.
func TestS3pReleaseExistingLocationEntry(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-entry")
	s3pNode(t, gs, id)
	gs.nodes[id].Locations = []Location{{ID: "s3"}}

	s3pProcess(id)

	assert.True(t, s3pLoad(t, gs, id).storedAt("s3"))
	s3pAssertReleased(t, id)
}

// TestS3pReleaseWhenAlreadyStored: a node already stored at the default
// location is not uploaded again but released.
func TestS3pReleaseWhenAlreadyStored(t *testing.T) {
	gs, b := s3pEnv(t)
	id := uid("s3p-stored")
	s3pNode(t, gs, id)
	gs.nodes[id].Locations = []Location{{ID: "s3", Stored: true}}

	s3pProcess(id)

	assert.Empty(t, b.uploads)
	s3pAssertReleased(t, id)
}

func TestS3pReleaseCrossDevice(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-xdev")
	s3pNode(t, gs, id)
	var linked int
	releaseLink = func(oldname, newname string) error {
		linked++
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}

	s3pProcess(id)

	assert.Equal(t, 1, linked)
	s3pAssertReleased(t, id) // also: no temporary file or link left

	// a leftover cache file from an interrupted attempt is replaced
	id2 := uid("s3p-xdev-leftover")
	s3pNode(t, gs, id2)
	mustOK(t, os.MkdirAll(uuid2CachePath(id2), 0700))
	mustOK(t, os.WriteFile(cachePath(id2), []byte("partial"), 0600))
	s3pProcess(id2)
	s3pAssertReleased(t, id2)
}

// TestS3pReleaseCopyFails: if the copy to the cache dir fails, the data file
// stays where it is and nothing is left in the cache dir.
func TestS3pReleaseCopyFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permissions this test relies on")
	}
	gs, _ := s3pEnv(t)
	id := uid("s3p-copyfail")
	s3pNode(t, gs, id)
	releaseLink = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
	mustOK(t, os.Chmod(uuid2CachePath(id), 0500))
	t.Cleanup(func() { os.Chmod(uuid2CachePath(id), 0700) })

	s3pProcess(id)

	assert.True(t, s3pLoad(t, gs, id).storedAt("s3"), "the upload itself is recorded")
	s3pAssertKept(t, id)
	assert.Empty(t, s3pNames(t, uuid2CachePath(id)))
	assert.Empty(t, conf.TransitMap)
}

func TestS3pNoReleaseWithoutVerifiedUpload(t *testing.T) {
	gs, b := s3pEnv(t)

	unverified := uid("s3p-unverified")
	s3pNode(t, gs, unverified)
	b.verified = false
	s3pProcess(unverified)
	assert.False(t, s3pLoad(t, gs, unverified).storedAt("s3"))
	s3pAssertKept(t, unverified)

	failed := uid("s3p-failed")
	s3pNode(t, gs, failed)
	b.verified, b.uploadErr = true, errors.New("exit status 1")
	s3pProcess(failed)
	assert.False(t, s3pLoad(t, gs, failed).storedAt("s3"))
	s3pAssertKept(t, failed)

	// verified but the node cannot be saved: not released either
	unsaved := uid("s3p-unsaved")
	s3pNode(t, gs, unsaved)
	b.uploadErr = nil
	gs.failUpsert = errors.New("write conflict")
	s3pProcess(unsaved)
	gs.failUpsert = nil
	assert.Equal(t, 3, b.uploadCount())
	assert.False(t, s3pLoad(t, gs, unsaved).storedAt("s3"))
	s3pAssertKept(t, unsaved)
}

// TestS3pReleaseRefused: each refusal condition leaves the data file (and
// for copy nodes and kept files the file they use) untouched, after a
// successful upload.
func TestS3pReleaseRefused(t *testing.T) {
	gs, b := s3pEnv(t)

	cases := []struct {
		name  string
		why   string // part of releaseRefusal's reason ("" if it is not the one refusing)
		setup func(t *testing.T, n *Node)
	}{
		{"auto_upload_release off", "", func(t *testing.T, n *Node) {
			conf.AUTO_UPLOAD_RELEASE = false
			t.Cleanup(func() { conf.AUTO_UPLOAD_RELEASE = true })
		}},
		{"no md5", "no md5", func(t *testing.T, n *Node) { gs.nodes[n.Id].File.Checksum = map[string]string{} }},
		{"virtual", "virtual", func(t *testing.T, n *Node) { gs.nodes[n.Id].File.Virtual = true }},
		{"file lock", "file lock", func(t *testing.T, n *Node) {
			locker.FileLockMgr.Add(n.Id)
			t.Cleanup(func() { locker.FileLockMgr.Remove(n.Id) })
		}},
		{"index build", "index record", func(t *testing.T, n *Node) {
			gs.nodes[n.Id].Indexes["record"] = &IdxInfo{Type: "record"}
			locker.IndexLockMgr.Add(n.Id, "record")
			t.Cleanup(func() { locker.IndexLockMgr.Remove(n.Id, "record") })
		}},
		{"pinned cache dir", "pinned", func(t *testing.T, n *Node) {
			mustOK(t, os.MkdirAll(uuid2CachePath(n.Id), 0700))
			mustOK(t, cache.Keep(n.Id))
		}},
		{"in transit", "", func(t *testing.T, n *Node) {
			TransitMapMutex.Lock()
			conf.TransitMap[n.Id] = struct{}{}
			TransitMapMutex.Unlock()
			t.Cleanup(func() { n.UnSetInTransitLocked() })
		}},
		{"default location not persistent", "not refetchable", func(t *testing.T, n *Node) {
			conf.DEFAULT_LOCATION = "local"
			t.Cleanup(func() { conf.DEFAULT_LOCATION = "s3" })
		}},
		{"size differs", "bytes", func(t *testing.T, n *Node) { gs.nodes[n.Id].File.Size++ }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := uid("s3p-refused-" + c.name)
			n := s3pNode(t, gs, id)
			c.setup(t, n)
			before := b.uploadCount()
			s3pProcess(id)
			assert.Equal(t, before+1, b.uploadCount(), "uploaded")
			stored := s3pLoad(t, gs, id)
			assert.True(t, stored.storedAt(conf.DEFAULT_LOCATION), "stored")
			if c.why != "" {
				assert.Contains(t, stored.releaseRefusal(), c.why)
			} else {
				assert.Empty(t, stored.releaseRefusal(), "refused outside releaseRefusal")
			}
			fi, err := os.Lstat(dataPath(id))
			if assert.NoError(t, err) {
				assert.True(t, fi.Mode().IsRegular())
			}
			body, _ := os.ReadFile(dataPath(id))
			assert.Equal(t, s3pContent, string(body))
			_, err = os.Lstat(cachePath(id))
			assert.True(t, os.IsNotExist(err), "no cache file")
			_, ok := s3pCached(id)
			assert.False(t, ok, "no cache entry")
			assert.True(t, lockFree(id))
		})
	}

	t.Run("data file is a symlink", func(t *testing.T) {
		id := uid("s3p-refused-symlink")
		n := s3pNode(t, gs, id)
		other := filepath.Join(t.TempDir(), "elsewhere")
		mustOK(t, os.WriteFile(other, []byte(s3pContent), 0600))
		mustOK(t, os.Remove(dataPath(id)))
		mustOK(t, os.Symlink(other, dataPath(id)))
		mustOK(t, releaseLocalDataOf(n))
		target, err := os.Readlink(dataPath(id))
		assert.NoError(t, err)
		assert.Equal(t, other, target)
		_, err = os.Lstat(cachePath(id))
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("copy node", func(t *testing.T) {
		src := uid("s3p-refused-copysrc")
		s3pNode(t, gs, src)
		id := uid("s3p-refused-copy")
		n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
		n.File.Size = int64(len(s3pContent))
		mustOK(t, n.Mkdir())
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		gs.nodes[id] = copyNode(n)
		s3pProcess(id)
		assert.True(t, s3pLoad(t, gs, id).storedAt("s3"), "copy node uploaded")
		s3pAssertKept(t, src)
		_, err := os.Lstat(cachePath(id))
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("kept file", func(t *testing.T) {
		root := t.TempDir()
		prevLocal := conf.PATH_LOCAL
		conf.PATH_LOCAL = root
		t.Cleanup(func() { conf.PATH_LOCAL = prevLocal })
		kept := filepath.Join(root, "kept.fastq")
		mustOK(t, os.WriteFile(kept, []byte(s3pContent), 0600))
		id := uid("s3p-refused-kept")
		n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, kept)}
		n.File.Size = int64(len(s3pContent))
		mustOK(t, n.Mkdir())
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		gs.nodes[id] = copyNode(n)
		s3pProcess(id)
		assert.True(t, s3pLoad(t, gs, id).storedAt("s3"), "kept file uploaded")
		fi, err := os.Lstat(kept)
		if assert.NoError(t, err) {
			assert.True(t, fi.Mode().IsRegular())
		}
		_, err = os.Lstat(cachePath(id))
		assert.True(t, os.IsNotExist(err))
		_, err = os.Lstat(dataPath(id))
		assert.True(t, os.IsNotExist(err), "nothing created at the data path")
	})
}

// releaseLocalDataOf runs releaseLocalData on the stored n (stored at the
// default location) under its lock and fails if it released.
func releaseLocalDataOf(n *Node) error {
	mustLock := locker.NodeLockMgr.LockNode(n.Id)
	if mustLock != nil {
		return mustLock
	}
	defer locker.NodeLockMgr.UnlockNode(n.Id)
	c := copyNode(n)
	c.Locations = []Location{{ID: "s3", Stored: true}}
	if releaseLocalData(c) {
		return errors.New("released")
	}
	return nil
}

// TestS3pCopyNodeReadsReleasedFile: a copy node whose file.path names the
// released data file reads it through the link.
func TestS3pCopyNodeReadsReleasedFile(t *testing.T) {
	gs, b := s3pEnv(t)
	src := uid("s3p-copied")
	s3pNode(t, gs, src)
	s3pProcess(src)
	s3pAssertReleased(t, src)

	cp := &Node{Id: uid("s3p-copy"), Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
	cp.File.Size = int64(len(s3pContent))
	r, err := cp.FileReader()
	if assert.NoError(t, err) {
		body, _ := io.ReadAll(io.NewSectionReader(r, 0, cp.File.Size))
		r.Close()
		assert.Equal(t, s3pContent, string(body))
	}
	assert.Empty(t, b.downloads)
}

// TestS3pEvictAfterRelease: the eviction guard evicts a released file that
// no other node references and keeps it while a copy node does; after the
// eviction a read downloads it again into the cache.
func TestS3pEvictAfterRelease(t *testing.T) {
	gs, b := s3pEnv(t)
	alone := uid("s3p-evict-alone")
	shared := uid("s3p-evict-shared")
	s3pNode(t, gs, alone)
	s3pNode(t, gs, shared)
	s3pProcess(alone)
	s3pProcess(shared)
	s3pAssertReleased(t, alone)
	s3pAssertReleased(t, shared)
	cp := uid("s3p-evict-copy")
	gs.nodes[cp] = &Node{Id: cp, Indexes: Indexes{}, File: fileWith(nil, dataPath(shared))}
	inPass(t, storeIDs(gs.memStore)...)

	d, release := cacheEvictionGuard(shared)
	assert.Equal(t, cache.GuardSkip, d, "referenced by a copy node")
	assert.Nil(t, release)
	assert.True(t, cache.IsCachedCopy(shared))

	d, release = cacheEvictionGuard(alone)
	if !assert.Equal(t, cache.GuardEvict, d) {
		return
	}
	evicted, err := cache.Evict(alone)
	release()
	assert.NoError(t, err)
	assert.True(t, evicted)
	_, err = os.Lstat(dataPath(alone))
	assert.True(t, os.IsNotExist(err), "link gone")
	_, err = os.Lstat(cachePath(alone))
	assert.True(t, os.IsNotExist(err), "cache file gone")
	_, err = os.Lstat(filepath.Join(uuid2Path(alone), "idx", "record.idx"))
	assert.NoError(t, err, "index file stays")

	// a read fetches it again from "S3"
	r, err := s3pLoad(t, gs, alone).FileReader()
	if assert.NoError(t, err) {
		body, _ := io.ReadAll(io.NewSectionReader(r, 0, int64(len(s3pContent))))
		r.Close()
		assert.Equal(t, s3pContent, string(body))
	}
	assert.Equal(t, []string{alone}, b.downloads)
	s3pAssertReleased(t, alone)
}
