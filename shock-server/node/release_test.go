package node

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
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
	verifies  []string          // ids s3Verify was asked about
	heads     []string          // ids s3Head was asked about
	etags     map[string]string // ETag s3Head reports instead of the md5 of the object
	headErr   error             // s3Head fails with it (no answer)
}

// headCount returns how often s3Head was asked.
func (b *s3pBucket) headCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.heads)
}

func (b *s3pBucket) uploadCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.uploads)
}

// s3pEnv sets up the configuration of auto_upload_release (default_location
// "s3", a persistent S3 location of useEvictionConf), a guardStore and the
// bucket stand-in (s3Verify confirms an object with the node's size; s3Head
// reports its size and md5 as ETag, see s3pBucket), no upload queue and a
// short retry delay, and restores everything when the test ends.
func s3pEnv(t *testing.T) (*guardStore, *s3pBucket) {
	t.Helper()
	useEvictionConf(t)
	mustOK(t, os.MkdirAll(conf.PATH_CACHE, 0700))
	prevUp, prevRel, prevLoc := conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION
	prevUpload, prevDownload, prevLink, prevStore := s3Upload, s3Download, releaseLink, store
	prevVerify, prevQueue, prevDelay, prevAttempts, prevLock := s3Verify, UploadQueue, releaseRetryDelay, releaseAttempts, lockUploadNode
	prevHead, prevHeadTimeout := s3Head, s3HeadTimeout
	cache.CacheMapLock.Lock()
	prevMap := cache.CacheMap
	cache.CacheMap = map[string]*cache.Item{}
	cache.CacheMapLock.Unlock()
	t.Cleanup(func() {
		// first: no retry timer may queue into UploadQueue from here on
		s3pStopRetries()
		uploadsInFlight.Lock()
		uploadsInFlight.m = map[string]int{}
		uploadsInFlight.Unlock()
		conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION = prevUp, prevRel, prevLoc
		s3Upload, s3Download, releaseLink, store = prevUpload, prevDownload, prevLink, prevStore
		s3Verify, UploadQueue, releaseRetryDelay, releaseAttempts, lockUploadNode = prevVerify, prevQueue, prevDelay, prevAttempts, prevLock
		s3Head, s3HeadTimeout = prevHead, prevHeadTimeout
		cache.CacheMapLock.Lock()
		cache.CacheMap = prevMap
		cache.CacheMapLock.Unlock()
	})
	conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_RELEASE, conf.DEFAULT_LOCATION = true, true, "s3"
	UploadQueue, releaseRetryDelay = nil, 10*time.Millisecond

	gs := &guardStore{memStore: &memStore{nodes: map[string]*Node{}}}
	store = gs
	b := &s3pBucket{objects: map[string]string{}, verified: true, etags: map[string]string{}}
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
	s3Verify = func(uuid string, n *Node, loc *conf.LocationConfig) (bool, string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.verifies = append(b.verifies, uuid)
		body, ok := b.objects[uuid]
		if !ok || int64(len(body)) != n.File.Size {
			return false, ""
		}
		return true, md5Of(body)
	}
	s3Head = func(uuid string, loc *conf.LocationConfig) (string, bool, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.heads = append(b.heads, uuid)
		if b.headErr != nil {
			return "", false, b.headErr
		}
		body, ok := b.objects[uuid]
		if !ok {
			return "", false, nil
		}
		etag, set := b.etags[uuid]
		if !set {
			etag = md5Of(body)
		}
		return fmt.Sprintf("%d %s\n", len(body), etag), true, nil
	}
	return gs, b
}

// s3pStopRetries cancels the pending release retries and forgets all
// attempts. A retry timer queues under the releaseTries lock and only while
// it is registered, so none touches UploadQueue once this has returned.
func s3pStopRetries() {
	releaseTries.Lock()
	defer releaseTries.Unlock()
	for id, timer := range releaseTries.timers {
		timer.Stop()
		delete(releaseTries.timers, id)
	}
	releaseTries.m = map[string]int{}
}

// s3pTries returns the release attempts counted for id and whether it has
// an entry.
func s3pTries(id string) (int, bool) {
	releaseTries.Lock()
	defer releaseTries.Unlock()
	n, ok := releaseTries.m[id]
	return n, ok
}

// s3pNode stores node id with its own data file (content s3pContent) in its
// data dir and an index file in idx/.
func s3pNode(t *testing.T, gs *guardStore, id string) *Node {
	t.Helper()
	return s3pNodeWith(t, gs, id, s3pContent)
}

// s3pNodeWith is s3pNode with the data file content.
func s3pNodeWith(t *testing.T, gs *guardStore, id string, content string) *Node {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(content)}, "")}
	n.File.Size = int64(len(content))
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()); os.RemoveAll(uuid2CachePath(id)) })
	mustOK(t, os.WriteFile(dataPath(id), []byte(content), 0600))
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
// location is not uploaded again if S3Verify confirms the object. If not
// (the stored flag can be set through the locations API, with no object or
// another one there), it is uploaded like any other node and then released.
func TestS3pReleaseWhenAlreadyStored(t *testing.T) {
	gs, b := s3pEnv(t)
	id := uid("s3p-stored")
	s3pNode(t, gs, id)
	gs.nodes[id].Locations = []Location{{ID: "s3", Stored: true}}
	b.objects[id] = s3pContent

	s3pProcess(id)

	assert.Empty(t, b.uploads)
	assert.Equal(t, []string{id, id}, b.verifies, "before skipping the upload and before the release")
	s3pAssertReleased(t, id)

	// flag set, but no object or one of another size: uploaded, then released
	missing := uid("s3p-stored-missing")
	s3pNode(t, gs, missing)
	gs.nodes[missing].Locations = []Location{{ID: "s3", Stored: true}}
	short := uid("s3p-stored-short")
	s3pNode(t, gs, short)
	gs.nodes[short].Locations = []Location{{ID: "s3", Stored: true}}
	b.objects[short] = s3pContent[1:]

	s3pProcess(missing)
	s3pProcess(short)

	assert.Equal(t, []string{missing, short}, b.uploads)
	assert.Equal(t, []string{id, id, missing, missing, short, short}, b.verifies)
	assert.Equal(t, s3pContent, b.objects[missing])
	assert.Equal(t, s3pContent, b.objects[short])
	for _, n := range []string{missing, short} {
		assert.True(t, s3pLoad(t, gs, n).storedAt("s3"), "still stored")
		s3pAssertReleased(t, n)
		_, counted := s3pTries(n)
		assert.False(t, counted, "no retry left behind")
	}
}

// TestS3pVerifyBeforeRelease: after an upload, the object is confirmed again
// right before the release; a node whose object cannot be confirmed (here:
// gone after the upload) keeps its data file.
func TestS3pVerifyBeforeRelease(t *testing.T) {
	gs, b := s3pEnv(t)
	id := uid("s3p-verify-gone")
	s3pNode(t, gs, id)
	upload := s3Upload
	s3Upload = func(uuid string, n *Node, loc *conf.LocationConfig) (error, bool) {
		err, ok := upload(uuid, n, loc)
		b.mu.Lock()
		delete(b.objects, uuid)
		b.mu.Unlock()
		return err, ok
	}

	s3pProcess(id)

	assert.Equal(t, []string{id}, b.uploads)
	assert.Equal(t, []string{id}, b.verifies)
	assert.True(t, s3pLoad(t, gs, id).storedAt("s3"), "the upload itself is recorded")
	s3pAssertKept(t, id)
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
			why, _ := stored.releaseRefusal()
			if c.why != "" {
				assert.Contains(t, why, c.why)
			} else {
				assert.Empty(t, why, "refused outside releaseRefusal")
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
	if released, _, _ := releaseLocalData(c); released {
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

// s3pNext reports whether id is queued in UploadQueue within a second.
// Other ids (queued again by the retries of earlier tests) are skipped.
func s3pNext(t *testing.T, id string) bool {
	t.Helper()
	return s3pNextWithin(id, time.Second)
}

// s3pNoNext checks that id is not queued within 20 retry delays.
func s3pNoNext(t *testing.T, id string) {
	t.Helper()
	if s3pNextWithin(id, 20*releaseRetryDelay) {
		t.Errorf("node %s queued again", id)
	}
}

func s3pNextWithin(id string, d time.Duration) bool {
	timeout := time.After(d)
	for {
		select {
		case got := <-UploadQueue:
			if got == id {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// TestS3pRetryTransientRefusal: a release refused because of a file lock is
// tried again after releaseRetryDelay and succeeds once the lock is gone.
func TestS3pRetryTransientRefusal(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	id := uid("s3p-retry-lock")
	s3pNode(t, gs, id)
	locker.FileLockMgr.Add(id)
	t.Cleanup(func() { locker.FileLockMgr.Remove(id) })

	s3pProcess(id)
	assert.True(t, s3pLoad(t, gs, id).storedAt("s3"))
	s3pAssertKept(t, id)

	assert.True(t, s3pNext(t, id), "queued again")
	locker.FileLockMgr.Remove(id)
	s3pProcess(id)
	assert.Len(t, b.uploads, 1, "not uploaded again")
	s3pAssertReleased(t, id)
	s3pNoNext(t, id)
}

// TestS3pRetryGivesUp: a transient refusal (index lock, object not
// confirmed) is tried releaseAttempts times in all; a permanent one (no md5)
// is not retried.
func TestS3pRetryGivesUp(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)

	id := uid("s3p-retry-giveup")
	s3pNode(t, gs, id)
	gs.nodes[id].Indexes["record"] = &IdxInfo{Type: "record"}
	locker.IndexLockMgr.Add(id, "record")
	t.Cleanup(func() { locker.IndexLockMgr.Remove(id, "record") })
	s3pProcess(id)
	for i := 1; i < releaseAttempts; i++ {
		if !assert.True(t, s3pNext(t, id), "attempt %d", i+1) {
			return
		}
		s3pProcess(id)
	}
	s3pNoNext(t, id)
	s3pAssertKept(t, id)
	assert.Len(t, b.uploads, 1)
	assert.Len(t, b.verifies, releaseAttempts-1, "once per retry, before the upload is skipped; the release is refused before its check")

	noMd5 := uid("s3p-retry-nomd5")
	s3pNode(t, gs, noMd5)
	gs.nodes[noMd5].File.Checksum = map[string]string{}
	s3pProcess(noMd5)
	s3pNoNext(t, noMd5)

	// the check fails (e.g. the network): tried again, then given up
	unconfirmed := uid("s3p-retry-unconfirmed")
	s3pNode(t, gs, unconfirmed)
	var checks int
	s3Verify = func(string, *Node, *conf.LocationConfig) (bool, string) { checks++; return false, "" }
	s3pProcess(unconfirmed)
	for i := 1; i < releaseAttempts; i++ {
		if !assert.True(t, s3pNext(t, unconfirmed), "attempt %d", i+1) {
			return
		}
		s3pProcess(unconfirmed)
	}
	s3pNoNext(t, unconfirmed)
	s3pAssertKept(t, unconfirmed)
	assert.True(t, s3pLoad(t, gs, unconfirmed).storedAt("s3"))
	// per attempt once before the release, and from the second attempt on
	// (node marked stored) once before the upload is skipped or repeated
	assert.Equal(t, 2*releaseAttempts-1, checks)
	_, counted := s3pTries(unconfirmed)
	assert.False(t, counted, "entry removed when giving up")
}

// TestS3pRetryRecoversFromUnconfirmed: an object that cannot be confirmed
// right after the upload (a network error) does not leave the file
// unreleased: the next attempt confirms it and releases, without uploading
// again.
func TestS3pRetryRecoversFromUnconfirmed(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	id := uid("s3p-retry-blip")
	s3pNode(t, gs, id)
	verify := s3Verify
	s3Verify = func(string, *Node, *conf.LocationConfig) (bool, string) { return false, "" }

	s3pProcess(id)
	s3pAssertKept(t, id)
	if !assert.True(t, s3pNext(t, id), "queued again") {
		return
	}
	s3Verify = verify
	s3pProcess(id)

	assert.Len(t, b.uploads, 1, "not uploaded again")
	s3pAssertReleased(t, id)
	s3pNoNext(t, id)
}

// TestS3pRetryEntryRemoved: the attempt count of a node queued again is
// dropped when the next attempt ends without a release or a further retry
// (node deleted, no file, upload failed or not verified), and when the node
// cannot be queued again (queue full).
func TestS3pRetryEntryRemoved(t *testing.T) {
	gs, b := s3pEnv(t)
	realLock := lockUploadNode
	// retried sends id into its second attempt: the first one does not get
	// the node lock
	retried := func(t *testing.T, id string) {
		t.Helper()
		lockUploadNode = func(string) error { return errors.New("Timeout!! Waited 30 mins on lock") }
		s3pProcess(id)
		lockUploadNode = realLock
	}
	for _, c := range []struct {
		name string
		then func(t *testing.T, id string)
	}{
		{"node deleted", func(t *testing.T, id string) {
			gs.mu.Lock()
			delete(gs.nodes, id)
			gs.mu.Unlock()
		}},
		{"no file", func(t *testing.T, id string) { gs.nodes[id].File.Size = 0 }},
		{"upload failed", func(t *testing.T, id string) {
			b.uploadErr = errors.New("exit status 1")
			t.Cleanup(func() { b.uploadErr = nil })
		}},
		{"upload not verified", func(t *testing.T, id string) {
			b.verified = false
			t.Cleanup(func() { b.verified = true })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s3pStopRetries()
			UploadQueue = make(chan string, 10)
			id := uid("s3p-forget-" + c.name)
			s3pNode(t, gs, id)
			retried(t, id)
			if !assert.True(t, s3pNext(t, id), "queued again") {
				return
			}
			tries, _ := s3pTries(id)
			assert.Equal(t, 1, tries, "counted")
			c.then(t, id)
			s3pProcess(id)
			_, counted := s3pTries(id)
			assert.False(t, counted, "entry removed")
		})
	}

	t.Run("queue full", func(t *testing.T) {
		s3pStopRetries()
		UploadQueue = make(chan string, 1)
		UploadQueue <- "another node"
		id := uid("s3p-forget-full")
		s3pNode(t, gs, id)
		retried(t, id)
		time.Sleep(5 * releaseRetryDelay)
		assert.Eventually(t, func() bool { _, counted := s3pTries(id); return !counted },
			time.Second, 5*time.Millisecond, "entry removed when the retry is dropped")
		assert.Equal(t, "another node", <-UploadQueue)
	})
}

// TestS3pRetryQueuedTwice: a node that is in the queue twice and refused
// twice uses one attempt and gets one retry.
func TestS3pRetryQueuedTwice(t *testing.T) {
	gs, _ := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	releaseRetryDelay = 100 * time.Millisecond
	id := uid("s3p-retry-twice")
	s3pNode(t, gs, id)
	locker.FileLockMgr.Add(id)
	t.Cleanup(func() { locker.FileLockMgr.Remove(id) })

	s3pProcess(id)
	s3pProcess(id)

	tries, _ := s3pTries(id)
	assert.Equal(t, 1, tries, "one attempt counted")
	assert.True(t, s3pNext(t, id), "queued again")
	if s3pNextWithin(id, 300*time.Millisecond) {
		t.Errorf("queued twice")
	}
}

// TestS3pRetryNodeLockBusy: a worker that cannot get the node lock queues
// the node again.
func TestS3pRetryNodeLockBusy(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	id := uid("s3p-retry-nodelock")
	s3pNode(t, gs, id)
	real := lockUploadNode
	lockUploadNode = func(string) error { return errors.New("Timeout!! Waited 30 mins on lock") }

	s3pProcess(id)
	assert.Empty(t, b.uploads)
	assert.True(t, s3pNext(t, id), "queued again")

	lockUploadNode = real
	s3pProcess(id)
	s3pAssertReleased(t, id)
	s3pNoNext(t, id)
}

// TestS3pReleaseLeftovers: a crash after the hard link or after the copy was
// renamed to the cache name, before the data file was replaced by the link,
// leaves a complete cache file (and maybe a temporary file of the copy). The
// next attempt removes the temporary file and completes the release with the
// leftover, without linking or copying again.
func TestS3pReleaseLeftovers(t *testing.T) {
	gs, b := s3pEnv(t)
	for _, c := range []struct {
		name     string
		leftover func(t *testing.T, id string)
	}{
		{"linked", func(t *testing.T, id string) { mustOK(t, os.Link(dataPath(id), cachePath(id))) }},
		{"copied", func(t *testing.T, id string) { mustOK(t, os.WriteFile(cachePath(id), []byte(s3pContent), 0600)) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := uid("s3p-leftover-" + c.name)
			s3pNode(t, gs, id)
			gs.nodes[id].Locations = []Location{{ID: "s3", Stored: true}}
			b.objects[id] = s3pContent
			mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
			c.leftover(t, id)
			mustOK(t, os.WriteFile(filepath.Join(uuid2CachePath(id), ".release-4711.tmp"), []byte("part"), 0600))
			before, err := os.Stat(cachePath(id))
			mustOK(t, err)
			releaseLink = func(oldname, newname string) error {
				t.Errorf("linked again")
				return os.Link(oldname, newname)
			}

			s3pProcess(id)

			s3pAssertReleased(t, id) // also: the temporary file is gone
			after, err := os.Stat(cachePath(id))
			if assert.NoError(t, err) {
				assert.True(t, os.SameFile(before, after), "the leftover was used")
			}
		})
	}

	// a file of the right size that is neither the data file nor has its
	// md5 is not a leftover of this release: replaced
	t.Run("other content", func(t *testing.T) {
		id := uid("s3p-leftover-other")
		s3pNode(t, gs, id)
		gs.nodes[id].Locations = []Location{{ID: "s3", Stored: true}}
		b.objects[id] = s3pContent
		mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
		mustOK(t, os.WriteFile(cachePath(id), bytes.Repeat([]byte("x"), len(s3pContent)), 0600))
		var linked int
		releaseLink = func(oldname, newname string) error { linked++; return os.Link(oldname, newname) }

		s3pProcess(id)

		assert.Equal(t, 1, linked, "linked again")
		s3pAssertReleased(t, id) // also: the content is the node's
	})
}

// TestS3pReleaseSetsMtime: the released cache file gets the current mtime
// (a hard link keeps the one of the upload), so that cache.Initialize after
// a restart does not age it from the upload.
func TestS3pReleaseSetsMtime(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-mtime")
	s3pNode(t, gs, id)
	old := time.Now().Add(-72 * time.Hour)
	mustOK(t, os.Chtimes(dataPath(id), old, old))
	start := time.Now().Add(-time.Second)
	dataFile, err := os.Stat(dataPath(id))
	mustOK(t, err)
	var linkErrs []error
	releaseLink = func(oldname, newname string) error {
		lerr := os.Link(oldname, newname)
		linkErrs = append(linkErrs, lerr)
		return lerr
	}

	s3pProcess(id)

	s3pAssertReleased(t, id)
	// the hard-link path, where the cache file inherits the old mtime
	assert.Equal(t, []error{nil}, linkErrs, "hard link made")
	fi, err := os.Stat(cachePath(id))
	if assert.NoError(t, err) {
		assert.True(t, os.SameFile(dataFile, fi), "the cache file is the data file (hard link), not a copy")
		assert.False(t, fi.ModTime().Before(start), "mtime %s", fi.ModTime())
	}
	mustOK(t, cache.Initialize())
	if it, ok := s3pCached(id); assert.True(t, ok) {
		assert.False(t, it.CreatedOn.Before(start), "aged from %s", it.CreatedOn)
	}
}

// s3pEvicted stores node id with content, releases its data file and evicts
// the cached copy as the cache reaper does.
func s3pEvicted(t *testing.T, gs *guardStore, b *s3pBucket, id string, content string) {
	t.Helper()
	s3pNodeWith(t, gs, id, content)
	s3pProcess(id)
	if !assert.True(t, cache.IsCachedCopy(id), "released") {
		t.FailNow()
	}
	evicted, err := cache.Evict(id)
	mustOK(t, err)
	assert.True(t, evicted)
	_, err = os.Lstat(dataPath(id))
	assert.True(t, os.IsNotExist(err), "evicted")
	b.downloads = nil
}

// TestS3pReadsAfterEviction: the readers that do not use FileReader download
// an evicted data file first: index builds (line, bai), OpenData (used by
// download_post), FetchData (samtools) and archive unpacking.
func TestS3pReadsAfterEviction(t *testing.T) {
	gs, b := s3pEnv(t)
	mustOK(t, os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0700))

	t.Run("line index", func(t *testing.T) {
		id := uid("s3p-evicted-line")
		s3pEvicted(t, gs, b, id, "one\ntwo\nthree\n")
		assert.Equal(t, "", runIndexer(id, "line"))
		assert.Equal(t, []string{id}, b.downloads)
		_, err := os.Stat(filepath.Join(uuid2Path(id), "idx", "line.idx"))
		assert.NoError(t, err)
		if info, ok := s3pLoad(t, gs, id).Indexes["line"]; assert.True(t, ok, "index recorded") {
			assert.NotZero(t, info.TotalUnits)
		}
	})

	t.Run("bai index", func(t *testing.T) {
		fakeTool(t, "samtools", `[ -s "$2" ] || exit 1`+"\n"+`cp "$2" "$2.bai"`+"\n")
		id := uid("s3p-evicted-bai")
		s3pEvicted(t, gs, b, id, "BAM\x01")
		assert.Equal(t, "", runIndexer(id, "bai"))
		assert.Equal(t, []string{id}, b.downloads)
		_, err := os.Stat(filepath.Join(uuid2Path(id), "idx", id+".data.bai"))
		assert.NoError(t, err)
	})

	t.Run("OpenData and FetchData", func(t *testing.T) {
		id := uid("s3p-evicted-open")
		s3pEvicted(t, gs, b, id, s3pContent)
		f, err := s3pLoad(t, gs, id).OpenData()
		if assert.NoError(t, err) {
			body, _ := io.ReadAll(f)
			f.Close()
			assert.Equal(t, s3pContent, string(body))
		}
		assert.Equal(t, []string{id}, b.downloads)

		evicted, err := cache.Evict(id)
		mustOK(t, err)
		assert.True(t, evicted)
		assert.NoError(t, s3pLoad(t, gs, id).FetchData())
		body, err := os.ReadFile(dataPath(id))
		assert.NoError(t, err)
		assert.Equal(t, s3pContent, string(body))
		assert.Equal(t, []string{id, id}, b.downloads)
	})

	t.Run("archive unpacking", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		inner := "packed in an archive in S3\n"
		mustOK(t, tw.WriteHeader(&tar.Header{Name: "inner.txt", Mode: 0600, Size: int64(len(inner))}))
		_, err := tw.Write([]byte(inner))
		mustOK(t, err)
		mustOK(t, tw.Close())
		id := uid("s3p-evicted-tar")
		s3pEvicted(t, gs, b, id, buf.String())

		nodes, err := CreateNodesFromArchive(&user.User{Uuid: "admin", Admin: true}, map[string]string{"archive_format": "tar"}, file.FormFiles{}, id)
		for _, n := range nodes {
			p := n.Path()
			t.Cleanup(func() { os.RemoveAll(p) })
		}
		if assert.NoError(t, err) && assert.Len(t, nodes, 1) {
			assert.Equal(t, "inner.txt", nodes[0].File.Name)
			assert.Equal(t, md5Of(inner), nodes[0].File.Checksum["md5"])
		}
		assert.Equal(t, []string{id}, b.downloads)
	})
}
