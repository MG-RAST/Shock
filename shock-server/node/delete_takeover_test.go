package node

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// delStore is a guardStore that also deletes nodes, answers the virtual node
// query of Delete with no nodes, fails the reference query with findErr and
// the save of the nodes in failSave.
type delStore struct {
	*guardStore
	findErr  error
	failSave map[string]error
}

func (s *delStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	if _, ok := q["file.virtual_parts"]; ok {
		*results = Nodes{}
		return 0, nil
	}
	if s.findErr != nil {
		return 0, s.findErr
	}
	count, err := s.guardStore.Find(q, results, order, page)
	sort.Slice(*results, func(i, j int) bool { return (*results)[i].Id < (*results)[j].Id })
	return count, err
}

func (s *delStore) Upsert(n *Node) error {
	if err := s.failSave[n.Id]; err != nil {
		return err
	}
	return s.memStore.Upsert(n)
}

func (s *delStore) Delete(q db.M) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, q["id"].(string))
	return nil
}

func (s *delStore) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.nodes[id]
	return ok
}

func (s *delStore) path(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodes[id].File.Path
}

const delContent = "data shared with copy nodes"

func md5Of(b string) string { return fmt.Sprintf("%x", md5.Sum([]byte(b))) }

// useDelStore sets up the eviction configuration, an empty delStore and a
// "remote" Shock location served by an HTTP server that answers status with
// body for every node.
func useDelStore(t *testing.T, status int, body string) *delStore {
	t.Helper()
	useEvictionConf(t)
	mustOK(t, os.MkdirAll(conf.PATH_CACHE, 0700))
	ms := &memStore{nodes: map[string]*Node{}}
	s := &delStore{guardStore: &guardStore{memStore: ms}, failSave: map[string]error{}}
	prev := store
	store = s
	t.Cleanup(func() { store = prev })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	conf.LocationsMap["remote"] = &conf.LocationConfig{ID: "remote", Type: "Shock", URL: srv.URL, Persistent: true}
	return s
}

// addNode stores node id (with a file of delContent, stored at "remote") and
// creates its data dir; path is its file.path.
func (s *delStore) addNode(t *testing.T, id string, path string) *Node {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}, Locations: []Location{{ID: "remote", Stored: true}},
		File: fileWith(map[string]string{"md5": md5Of(delContent)}, path)}
	n.File.Size = int64(len(delContent))
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	s.nodes[id] = copyNode(n)
	return n
}

// addCopy stores a copy node of src (file.path names src's data file).
func (s *delStore) addCopy(t *testing.T, id string, src string) *Node {
	t.Helper()
	return s.addNode(t, id, dataPath(src))
}

func dataPath(id string) string { return filepath.Join(uuid2Path(id), id+".data") }
func cachePath(id string) string {
	return filepath.Join(uuid2CachePath(id), id+".data")
}

func writeRegular(t *testing.T, id string) {
	t.Helper()
	mustOK(t, os.WriteFile(dataPath(id), []byte(delContent), 0600))
}

func cachedCopyOf(t *testing.T, id string) {
	t.Helper()
	mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
	mustOK(t, os.WriteFile(cachePath(id), []byte(delContent), 0600))
	mustOK(t, os.Symlink(cachePath(id), dataPath(id)))
}

func readData(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "ERR: " + err.Error()
	}
	return string(b)
}

func deleteNode(t *testing.T, id string) (bool, error) {
	t.Helper()
	n, err := Load(id)
	mustOK(t, err)
	return n.Delete()
}

// Finding 1: the data file of the deleted node was evicted; it is downloaded
// again and handed over to the copy node before the node is deleted.
func TestDeleteRestoresEvictedDataForCopy(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-restore-src", "d1e2f3-restore-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)
	mustOK(t, os.MkdirAll(uuid2CachePath(a), 0700)) // evicted: empty cache dir
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })

	deleted, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)
	assert.False(t, s.has(a))
	assert.Equal(t, "", s.path(b), "copy node uses its own data path now")
	assert.True(t, cache.LinksInto(dataPath(b), a), "copy node took over the restored link")
	assert.Equal(t, delContent, readData(t, dataPath(b)))
	assert.True(t, cache.Pinned(a), "cache dir pinned for the copy node")
	assert.NoDirExists(t, uuid2Path(a))
}

// Finding 1: if the restore fails the node is not deleted and nothing changes.
func TestDeleteRefusedWhenRestoreFails(t *testing.T) {
	s := useDelStore(t, http.StatusNotFound, "gone")
	a, b := "d1e2f3-norestore-src", "d1e2f3-norestore-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)

	deleted, err := deleteNode(t, a)
	assert.False(t, deleted)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "could not be restored")
	}
	assert.True(t, s.has(a), "node kept")
	assert.Equal(t, dataPath(a), s.path(b), "copy node unchanged")
	assert.DirExists(t, uuid2Path(a))
	assert.False(t, cache.Pinned(a))
	assert.True(t, lockFree(b))
}

// A copy of a node without a file has nothing to restore.
func TestDeleteNodeWithoutFileWithCopy(t *testing.T) {
	s := useDelStore(t, http.StatusNotFound, "")
	a, b := "d1e2f3-nofile-src", "d1e2f3-nofile-cpy"
	n := s.addNode(t, a, "")
	n.File.Size, n.File.Checksum = 0, nil
	s.nodes[a] = copyNode(n)
	s.addCopy(t, b, a)

	deleted, err := deleteNode(t, a)
	assert.NoError(t, err)
	assert.True(t, deleted)
}

// The reference lookup (a suffix regex, a scan of the file.path index) timing
// out gives a clear error and changes nothing.
func TestDeleteReferenceLookupTimeoutChangesNothing(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a := "d1e2f3-timeout-src"
	s.addNode(t, a, "")
	cachedCopyOf(t, a)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	s.findErr = fmt.Errorf("find: %w", context.DeadlineExceeded)

	deleted, err := deleteNode(t, a)
	assert.False(t, deleted)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "left unchanged")
		assert.ErrorContains(t, err, context.DeadlineExceeded.Error())
	}
	assert.True(t, s.has(a))
	assert.True(t, cache.LinksInto(dataPath(a), a), "data link intact")
	assert.FileExists(t, cachePath(a))
	assert.False(t, cache.Pinned(a))

	// deleteFiles too (with a regular file, so that it reaches the lookup)
	b := "d1e2f3-timeout-reg"
	s.addNode(t, b, "")
	writeRegular(t, b)
	n, _ := Load(b)
	err = n.deleteFiles()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "left unchanged")
	}
	assert.Equal(t, delContent, readData(t, dataPath(b)))
}

// Finding 2: deleteFiles leaves a cached copy alone; the copy node keeps
// reading through the node, which stays in the database.
func TestDeleteFilesSkipsCachedCopy(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-df-cached-src", "d1e2f3-df-cached-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)
	cachedCopyOf(t, a)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })

	n, _ := Load(a)
	mustOK(t, n.deleteFiles())
	assert.True(t, cache.LinksInto(dataPath(a), a), "link not moved")
	assert.NoFileExists(t, dataPath(b))
	assert.Equal(t, dataPath(a), s.path(b))
	assert.False(t, cache.Pinned(a))
}

// deleteFiles with no data file changes nothing (FMOpen restores it on the
// next access through the node).
func TestDeleteFilesMissingDataFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-df-missing-src", "d1e2f3-df-missing-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)

	n, _ := Load(a)
	mustOK(t, n.deleteFiles())
	assert.NoFileExists(t, dataPath(b))
	assert.Equal(t, dataPath(a), s.path(b))
	assert.NoDirExists(t, uuid2CachePath(a), "nothing downloaded")
}

// deleteFiles hands a regular data file over to the copy nodes.
func TestDeleteFilesHandsOverRegularFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b, c := "d1e2f3-df-reg-src", "d1e2f3-df-reg-cpy1", "d1e2f3-df-reg-cpy2"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)
	s.addCopy(t, c, a)
	writeRegular(t, a)

	n, _ := Load(a)
	mustOK(t, n.deleteFiles())
	assert.NoFileExists(t, dataPath(a))
	first, other := b, c
	if s.path(b) != "" {
		first, other = c, b
	}
	assert.Equal(t, "", s.path(first))
	assert.Equal(t, dataPath(first), s.path(other))
	assert.Equal(t, delContent, readData(t, dataPath(first)))
	assert.True(t, s.has(a))
}

// Finding 3: a cache data file the node does not link to (an older takeover
// pointed a copy node at it without a pin) is left with the cache dir.
func TestDeleteLeavesCacheDirItDoesNotOwn(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-legacy-src", "d1e2f3-legacy-cpy"
	s.addNode(t, a, "")
	s.addNode(t, b, "") // took over a's link earlier, file.path cleared
	mustOK(t, os.MkdirAll(uuid2CachePath(a), 0700))
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	mustOK(t, os.WriteFile(cachePath(a), []byte(delContent), 0600))
	mustOK(t, os.Symlink(cachePath(a), dataPath(b)))
	cache.Add(a, 1)

	deleted, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)
	assert.FileExists(t, cachePath(a), "cache data file kept")
	assert.Equal(t, delContent, readData(t, dataPath(b)), "copy node still readable")
	cache.CacheMapLock.RLock()
	_, inMap := cache.CacheMap[a]
	cache.CacheMapLock.RUnlock()
	assert.False(t, inMap, "entry forgotten")
}

// The cache dir is removed when the node linked into it, or it holds no data
// file (host_mode=master: only an empty idx/).
func TestDeleteRemovesOwnedCacheDir(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-owned-link", "d1e2f3-owned-idx"
	s.addNode(t, a, "")
	cachedCopyOf(t, a)
	s.addNode(t, b, "")
	writeRegular(t, b)
	mustOK(t, os.MkdirAll(filepath.Join(uuid2CachePath(b), "idx"), 0700))
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)); os.RemoveAll(uuid2CachePath(b)) })

	for _, id := range []string{a, b} {
		deleted, err := deleteNode(t, id)
		mustOK(t, err)
		assert.True(t, deleted, id)
		assert.NoDirExists(t, uuid2CachePath(id), id)
	}
}

// Finding 4: a failed save of a copy node undoes the hand-over and keeps the
// node: the data file moves back, saved copy nodes get their path back and
// the pin goes.
func TestDeleteSaveFailureUndoesHandOver(t *testing.T) {
	for _, failFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("failFirst=%v", failFirst), func(t *testing.T) {
			s := useDelStore(t, http.StatusOK, delContent)
			a := "d1e2f3-savefail-src"
			b, c := "d1e2f3-savefail-cp1", "d1e2f3-savefail-cp2"
			s.addNode(t, a, "")
			s.addCopy(t, b, a)
			s.addCopy(t, c, a)
			cachedCopyOf(t, a)
			t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
			// delStore returns the copies sorted by id: b takes the file over
			failing := c
			if failFirst {
				failing = b
			}
			s.failSave[failing] = errors.New("write conflict")

			deleted, err := deleteNode(t, a)
			assert.False(t, deleted)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "hand-over undone")
			}
			assert.True(t, s.has(a), "node kept")
			assert.True(t, cache.LinksInto(dataPath(a), a), "data link moved back")
			assert.Equal(t, delContent, readData(t, dataPath(a)))
			for _, id := range []string{b, c} {
				assert.NoFileExists(t, dataPath(id), id)
				if s.failSave[id] == nil {
					assert.Equal(t, dataPath(a), s.path(id), "path restored: "+id)
				}
			}
			assert.False(t, cache.Pinned(a), "pin removed")
			assert.True(t, lockFree(b) && lockFree(c))
		})
	}
}

// Finding 5: the pin is written only after the copy node is locked, and is
// removed when the data file can neither be moved nor copied.
func TestDeletePinsAfterLockingAndUnpinsOnFailure(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-pinorder-src", "d1e2f3-pinorder-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)
	cachedCopyOf(t, a)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })

	mustOK(t, locker.NodeLockMgr.LockNode(b))
	done := make(chan error, 1)
	go func() {
		n, _ := Load(a)
		_, err := n.Delete()
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	assert.False(t, cache.Pinned(a), "not pinned while waiting for the copy node lock")
	locker.NodeLockMgr.UnlockNode(b)
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Delete did not finish")
	}
	assert.True(t, cache.Pinned(a))

	// move and copy fail: the copy node's data dir is missing
	c, d := "d1e2f3-pinfail-src", "d1e2f3-pinfail-cpy"
	s.addNode(t, c, "")
	s.addCopy(t, d, c)
	mustOK(t, os.RemoveAll(uuid2Path(d)))
	cachedCopyOf(t, c)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(c)) })
	deleted, err := deleteNode(t, c)
	assert.False(t, deleted)
	assert.Error(t, err)
	assert.False(t, cache.Pinned(c), "no pin leaked")
	assert.True(t, s.has(c))
	assert.True(t, cache.LinksInto(dataPath(c), c))
}

// A pin that was there before the hand-over survives its undo.
func TestHandOverKeepsExistingPin(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := "d1e2f3-prepin-src", "d1e2f3-prepin-cpy"
	s.addNode(t, a, "")
	s.addCopy(t, b, a)
	cachedCopyOf(t, a)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	mustOK(t, cache.Keep(a))
	s.failSave[b] = errors.New("write conflict")

	_, err := deleteNode(t, a)
	assert.Error(t, err)
	assert.True(t, cache.Pinned(a))
}

// Finding 6: FMOpen returns the load error instead of crashing on a nil node.
func TestFMOpenLoadError(t *testing.T) {
	useDelStore(t, http.StatusOK, delContent)
	f, err := FMOpen(dataPath("d1e2f3-nosuchnode"))
	assert.Nil(t, f)
	assert.Error(t, err)
}

// An md5 mismatch does not crash FMOpen, and the bad download is not left in
// place to be served later.
func TestFMOpenMd5MismatchDiscardsDownload(t *testing.T) {
	s := useDelStore(t, http.StatusOK, "corrupt")
	a := "d1e2f3-badmd5"
	s.addNode(t, a, "")
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })

	f, err := FMOpen(dataPath(a))
	assert.Nil(t, f)
	assert.Error(t, err)
	_, lerr := os.Lstat(dataPath(a))
	assert.True(t, os.IsNotExist(lerr), "no link to the bad download")
	assert.NoFileExists(t, cachePath(a))
	assert.Empty(t, conf.TransitMap)
}

// A download never replaces the data file in a pinned cache dir.
func TestHandleDataFileRefusesPinnedDir(t *testing.T) {
	useDelStore(t, http.StatusOK, delContent)
	a := "d1e2f3-pinned-dl"
	mustOK(t, os.MkdirAll(uuid2CachePath(a), 0700))
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	mustOK(t, os.WriteFile(cachePath(a), []byte(delContent), 0600))
	mustOK(t, cache.Keep(a))
	tmp := filepath.Join(conf.PATH_CACHE, "tmpdl")
	mustOK(t, os.WriteFile(tmp, []byte("new"), 0600))

	assert.Error(t, handleDataFile(tmp, a, "test"))
	assert.Equal(t, delContent, readData(t, cachePath(a)))
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if !assert.NoError(t, err) {
		t.FailNow()
	}
}
