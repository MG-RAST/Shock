package node

import (
	"encoding/binary"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

var copyAdmin = &user.User{Uuid: "admin", Admin: true}

// openDataCalls counts the downloads through openData (FMOpen) and records
// their paths; before, if set, runs ahead of each download.
type openDataCalls struct {
	mu    sync.Mutex
	paths []string
}

func (c *openDataCalls) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...)
}

func countOpenData(t *testing.T, before func(p string)) *openDataCalls {
	t.Helper()
	c := &openDataCalls{}
	prev := openData
	openData = func(p string) (*os.File, error) {
		c.mu.Lock()
		c.paths = append(c.paths, p)
		c.mu.Unlock()
		if before != nil {
			before(p)
		}
		return FMOpen(p)
	}
	t.Cleanup(func() { openData = prev })
	return c
}

// nodeDirs lists the node directories under the data root.
func nodeDirs(t *testing.T) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(conf.PATH_DATA, "*", "*", "*", "*"))
	mustOK(t, err)
	sort.Strings(dirs)
	return dirs
}

func without(list []string, drop string) (out []string) {
	for _, s := range list {
		if s != drop {
			out = append(out, s)
		}
	}
	return
}

// createCopy creates a copy node of src as an admin.
func createCopy(t *testing.T, src string) (*Node, error) {
	t.Helper()
	n, err := CreateNodeUpload(copyAdmin, map[string]string{"copy_data": src}, file.FormFiles{})
	if err == nil {
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
	}
	return n, err
}

// storedIDs returns the ids of the nodes in the store.
func (s *delStore) storedIDs() (ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return
}

func (s *delStore) setPath(id, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes[id].File.Path = p
}

// blockingStore is a delStore whose answer to the virtual node query of
// Delete waits for onVirtualFind.
type blockingStore struct {
	*delStore
	onVirtualFind func()
}

func (s *blockingStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	if _, ok := q["file.virtual_parts"]; ok && s.onVirtualFind != nil {
		s.onVirtualFind()
	}
	return s.delStore.Find(q, results, order, page)
}

// blockDeleteInFind makes Delete wait in its first database query until the
// returned release is called; entered receives when it got there.
func blockDeleteInFind(t *testing.T, s *delStore) (entered chan struct{}, release func()) {
	t.Helper()
	entered = make(chan struct{}, 1)
	proceed := make(chan struct{})
	var once sync.Once
	store = &blockingStore{delStore: s, onVirtualFind: func() {
		entered <- struct{}{}
		<-proceed
	}}
	release = func() { once.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	return
}

type deleteResult struct {
	deleted bool
	err     error
}

func startDelete(t *testing.T, id string) chan deleteResult {
	t.Helper()
	n, err := Load(id)
	mustOK(t, err)
	done := make(chan deleteResult, 1)
	go func() {
		d, e := n.Delete()
		done <- deleteResult{d, e}
	}()
	return done
}

type createResult struct {
	n   *Node
	err error
}

func startCopy(src string) chan createResult {
	done := make(chan createResult, 1)
	go func() {
		n, err := CreateNodeUpload(copyAdmin, map[string]string{"copy_data": src}, file.FormFiles{})
		done <- createResult{n, err}
	}()
	return done
}

func waitFor[T any](t *testing.T, ch chan T, d time.Duration, what string) T {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(d):
		t.Fatalf("%s did not finish within %s", what, d)
	}
	var zero T
	return zero
}

func assertWaiting[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	select {
	case <-ch:
		t.Fatalf("%s finished, expected it to wait", what)
	default:
	}
}

func TestDataOwner(t *testing.T) {
	u, v := "0a1b2c3d-0000-4000-8000-0123456789ab", "0a1b2c3d-0000-4000-8000-0123456789ac"
	for _, c := range []struct {
		path, owner string
		external    bool
	}{
		{"", "self00-node", false},
		{dataPath(u), u, false},
		{"/other/root//ab/cd/ef/" + u + "/" + u + ".data", u, false},
		// legacy absolute paths under the data roots of the 2021 servers
		{"/dpool/mgrast/shock/data/0a/1b/2c/" + u + "/" + u + ".data", u, false},
		{"/boristore/shock/data/0a/1b/2c/" + u + "/" + u + ".data", u, false},
		{"/" + u + "/" + u + ".data", u, false},
		{"/x/" + strings.ToUpper(u) + "/" + strings.ToUpper(u) + ".data", strings.ToUpper(u), false},
		{"/local/files/reads.fastq", "self00-node", true},
		{"/x/" + u + ".data", "self00-node", true},
		{"/x/y/" + u + ".data", "self00-node", true},
		{u + "/" + u + ".data", "self00-node", true},         // no slash before the directory
		{"/x/" + u + "/" + v + ".data", "self00-node", true}, // different uuids
		{"/x/" + u + "/" + u + ".data/", "self00-node", true},
		{"/x/" + u + "/" + u + ".data.bak", "self00-node", true},
		{"/x/" + u + "/" + u + ".dat", "self00-node", true},
		{"/x/" + u + "/./" + u + ".data", "self00-node", true}, // as stored, not cleaned
		{"/x/abcdef-src/abcdef-src.data", "self00-node", true}, // not uuids
		{"/x/abc/abc.data", "self00-node", true},
		{"/x/g0f1e2a0-0000-4000-8000-000000000001/g0f1e2a0-0000-4000-8000-000000000001.data", "self00-node", true},
	} {
		owner, external := dataOwner(&Node{Id: "self00-node", File: file.File{Path: c.path}})
		assert.Equal(t, c.owner, owner, c.path)
		assert.Equal(t, c.external, external, c.path)
	}
}

// D1: copy_data from a node whose cached copy was evicted downloads its data
// file once, under the node lock, before the copy node is saved with its path.
func TestCopyDataRestoresEvictedSource(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a := "c0f1e2-evicted-src"
	s.addNode(t, a, "")
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	var lockedDuringDownload bool
	calls := countOpenData(t, func(string) { lockedDuringDownload = !lockFree(a) })

	b, err := createCopy(t, a)
	mustOK(t, err)
	assert.Equal(t, []string{dataPath(a)}, calls.list(), "one download of the source data file")
	assert.True(t, lockedDuringDownload, "source locked during the download")
	assert.Equal(t, dataPath(a), s.path(b.Id), "copy node saved with the source data path")
	assert.Equal(t, "copy", b.Type)
	assert.Equal(t, delContent, readData(t, dataPath(a)), "data file restored")
	assert.True(t, lockFree(a), "source lock released")
	assert.True(t, lockFree(b.Id))
	assert.Empty(t, conf.TransitMap)

	// a second copy finds the data file and downloads nothing
	_, err = createCopy(t, a)
	mustOK(t, err)
	assert.Len(t, calls.list(), 1)
}

// D2: the download fails, or the cache dir is pinned (a copy node took the
// data over): ErrSourceDataUnavailable (HTTP 503), no copy node is stored and
// its directory is removed.
func TestCopyDataSourceNotRestorable(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		pinned bool
		msg    string
	}{
		{"download fails", http.StatusNotFound, false, "copy not created: data file of c0f1e2-norestore missing locally and not restorable"},
		{"cache dir pinned", http.StatusOK, true, "pinned"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := useDelStore(t, c.status, "gone")
			a := "c0f1e2-norestore"
			s.addNode(t, a, "")
			mustOK(t, os.MkdirAll(uuid2CachePath(a), 0700))
			t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
			if c.pinned {
				mustOK(t, cache.Keep(a))
			}
			calls := countOpenData(t, nil)
			before := nodeDirs(t)

			_, err := createCopy(t, a)
			if assert.ErrorIs(t, err, ErrSourceDataUnavailable) {
				assert.Contains(t, err.Error(), c.msg)
			}
			assert.Len(t, calls.list(), 1)
			assert.Equal(t, []string{a}, s.storedIDs(), "no copy node stored")
			assert.Equal(t, before, nodeDirs(t), "copy node directory removed")
			assert.True(t, lockFree(a))
			assert.Empty(t, conf.TransitMap)
		})
	}
}

// D3: a source without a file, or with a file at an external (keep_file)
// path, is not restored.
func TestCopyDataNoRestoreWithoutOwnFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	a := "c0f1e2-nofile"
	n := s.addNode(t, a, "")
	n.File.Size, n.File.Checksum = 0, nil
	s.nodes[a] = copyNode(n)
	b, err := createCopy(t, a)
	mustOK(t, err)
	assert.Equal(t, dataPath(a), s.path(b.Id))
	assert.True(t, lockFree(a))

	ext := "c0f1e2-external"
	s.addNode(t, ext, "/local/files/reads.fastq")
	b, err = createCopy(t, ext)
	mustOK(t, err)
	assert.Equal(t, "/local/files/reads.fastq", s.path(b.Id))
	assert.True(t, lockFree(ext))
}

// D4: the source is itself a copy of x: x, the owner of the data file, is
// locked and restored, not the source.
func TestCopyDataLocksAndRestoresOwner(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	x, a := "c0f1e200-0000-4000-8000-00000000d404", "c0f1e2-owner-cpy"
	s.addNode(t, x, "")
	s.addCopy(t, a, x)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(x)) })
	var ownerLocked, srcFree bool
	calls := countOpenData(t, func(string) { ownerLocked, srcFree = !lockFree(x), lockFree(a) })

	b, err := createCopy(t, a)
	mustOK(t, err)
	assert.Equal(t, []string{dataPath(x)}, calls.list(), "owner's data file downloaded")
	assert.True(t, ownerLocked, "owner locked")
	assert.True(t, srcFree, "source not locked")
	assert.Equal(t, dataPath(x), s.path(b.Id))
	assert.Equal(t, delContent, readData(t, dataPath(x)))
	assert.True(t, lockFree(x))
}

// D5: a Delete of the owner hands the data file over to the source while the
// copy waits for the owner lock; the copy then locks the source.
func TestCopyDataRetriesWhenOwnerChanges(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	x, a := "c0f1e200-0000-4000-8000-00000000d505", "c0f1e200-0000-4000-8000-00000000d5a5"
	s.addNode(t, x, "")
	s.addCopy(t, a, x)
	writeRegular(t, x)

	mustOK(t, locker.NodeLockMgr.LockNode(x))
	done := startCopy(a)
	assertWaiting(t, done, "copy while the owner is locked")
	// the takeover: a owns the data file now
	mustOK(t, os.Rename(dataPath(x), dataPath(a)))
	s.setPath(a, "")
	mustOK(t, locker.NodeLockMgr.LockNode(a))
	locker.NodeLockMgr.UnlockNode(x)
	assertWaiting(t, done, "copy while the new owner is locked")
	locker.NodeLockMgr.UnlockNode(a)

	r := waitFor(t, done, 5*time.Second, "copy")
	mustOK(t, r.err)
	t.Cleanup(func() { os.RemoveAll(r.n.Path()) })
	assert.Equal(t, dataPath(a), s.path(r.n.Id), "copy node uses the new owner's data file")
	assert.True(t, lockFree(x) && lockFree(a))
}

// D6: PUT copy_data naming the node itself, or a node using its data file,
// fails right away instead of waiting for its own lock.
func TestCopyDataOntoItself(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	b, a := "c0f1e200-0000-4000-8000-00000000d606", "c0f1e2-self-cpy"
	n := &Node{Id: b, Indexes: Indexes{}}
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	s.nodes[b] = copyNode(n)
	s.addCopy(t, a, b) // a copy of b (b has no file)
	s.nodes[a].File.Size, s.nodes[a].File.Checksum = 0, nil

	for _, src := range []string{b, a} {
		// the PUT handler holds the node lock
		mustOK(t, locker.NodeLockMgr.LockNode(b))
		done := make(chan error, 1)
		go func() {
			nb, _ := Load(b)
			done <- nb.Update(map[string]string{"copy_data": src}, file.FormFiles{}, true)
		}()
		err := waitFor(t, done, time.Second, "PUT copy_data="+src)
		locker.NodeLockMgr.UnlockNode(b)
		if assert.Error(t, err, src) {
			assert.Contains(t, err.Error(), "cannot use its own data file", src)
			assert.False(t, errors.Is(err, ErrSourceBusy) || errors.Is(err, ErrSourceDataUnavailable) || errors.Is(err, ErrSourceNotFound), src)
		}
		assert.Equal(t, "", s.path(b), "node unchanged")
		assert.True(t, lockFree(b))
	}
}

// D7: parent_node with an evicted parent: the parent's data file is restored
// before its index file is looked at.
func TestSubsetRestoresEvictedParentFirst(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	p := "c0f1e2-parent"
	s.addNode(t, p, "")
	s.nodes[p].Indexes["record"] = &IdxInfo{Type: "record", TotalUnits: 2, AvgUnitSize: 13, Format: "array"}
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(p)) })
	mustOK(t, os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0700))
	// the index file shows up with the restore
	calls := countOpenData(t, func(string) {
		idx := make([]byte, 32)
		binary.LittleEndian.PutUint64(idx[0:], 0)
		binary.LittleEndian.PutUint64(idx[8:], 10)
		binary.LittleEndian.PutUint64(idx[16:], 10)
		binary.LittleEndian.PutUint64(idx[24:], uint64(len(delContent)-10))
		mustOK(t, os.WriteFile(filepath.Join(getIndexPath(p), "record.idx"), idx, 0600))
	})
	indices := filepath.Join(t.TempDir(), "subset_indices")
	mustOK(t, os.WriteFile(indices, []byte("1\n2\n"), 0600))

	b, err := CreateNodeUpload(copyAdmin, map[string]string{"parent_node": p, "parent_index": "record"},
		file.FormFiles{"subset_indices": {Name: "subset_indices", Path: indices}})
	mustOK(t, err)
	t.Cleanup(func() { os.RemoveAll(b.Path()) })
	assert.Equal(t, []string{dataPath(p)}, calls.list())
	assert.Equal(t, "subset", b.Type)
	assert.Equal(t, dataPath(p), s.path(b.Id))
	assert.Equal(t, int64(len(delContent)), b.File.Size)
	assert.Equal(t, delContent, readData(t, dataPath(p)))
	assert.True(t, lockFree(p))
}

// D10: a request waiting for the node lock gets it as soon as Delete returns,
// whether Delete aborted or deleted the node (it then sees the node gone).
func TestDeleteReleasesLockToWaiter(t *testing.T) {
	for _, aborts := range []bool{true, false} {
		name := "deleted"
		if aborts {
			name = "kept as data holder"
		}
		t.Run(name, func(t *testing.T) {
			s := useDelStore(t, http.StatusOK, delContent)
			noOpenData(t)
			a, b := "c0f1e2-waiter-src", "c0f1e2-waiter-cpy"
			s.addNode(t, a, "")
			if aborts {
				s.addCopy(t, b, a) // a is kept as data holder
			} else {
				writeRegular(t, a)
			}
			entered, release := blockDeleteInFind(t, s)
			del := startDelete(t, a)
			<-entered
			got := make(chan error, 1)
			go func() { got <- locker.NodeLockMgr.LockNode(a) }()
			assertWaiting(t, got, "waiter while Delete holds the lock")
			release()

			r := waitFor(t, del, 5*time.Second, "Delete")
			mustOK(t, waitFor(t, got, time.Second, "waiter"))
			if aborts {
				// kept as data holder: gone for the waiter all the same
				mustOK(t, r.err)
				assert.True(t, r.deleted)
				assert.True(t, isDataHolder(a))
				_, err := Load(a)
				assert.True(t, db.IsNotFound(err), "waiter sees the node gone")
			} else {
				mustOK(t, r.err)
				assert.True(t, r.deleted)
				_, err := Load(a)
				assert.True(t, db.IsNotFound(err), "waiter sees the node gone")
			}
			locker.NodeLockMgr.UnlockNode(a)
			assert.True(t, lockFree(a))
		})
	}
}

// D11a: Delete of the source starts while a copy downloads the source's data
// file. Delete waits for the copy, finds the new copy node and keeps the
// source as its data holder; nothing is moved.
func TestRaceCopyRestoringThenDelete(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a := "c0f1e2-race-src"
	s.addNode(t, a, "")
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	entered := make(chan struct{}, 1)
	proceed := make(chan struct{})
	countOpenData(t, func(string) {
		entered <- struct{}{}
		<-proceed
	})

	cp := startCopy(a)
	waitFor(t, entered, 5*time.Second, "copy reaching the download")
	del := startDelete(t, a)
	assertWaiting(t, del, "Delete while the copy restores the data file")
	close(proceed)

	c := waitFor(t, cp, 10*time.Second, "copy")
	mustOK(t, c.err)
	t.Cleanup(func() { os.RemoveAll(c.n.Path()) })
	r := waitFor(t, del, 10*time.Second, "Delete")
	mustOK(t, r.err)
	assert.True(t, r.deleted)
	assert.True(t, isDataHolder(a), "source kept as data holder")
	assert.Equal(t, dataPath(a), s.path(c.n.Id), "copy node unchanged")
	assert.Equal(t, delContent, readData(t, dataPath(a)))
	assert.False(t, cache.Pinned(a), "no pin")
	assert.True(t, lockFree(c.n.Id))
}

// D11b: a copy of a node being deleted waits for the Delete, then finds the
// source gone: ErrSourceNotFound (HTTP 404) and no copy node.
func TestRaceDeleteThenCopy(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	a := "c0f1e2-race2-src"
	s.addNode(t, a, "")
	writeRegular(t, a)
	entered, release := blockDeleteInFind(t, s)
	del := startDelete(t, a)
	<-entered
	want := without(nodeDirs(t), uuid2Path(a))

	cp := startCopy(a)
	assertWaiting(t, cp, "copy while Delete holds the source lock")
	release()

	r := waitFor(t, del, 5*time.Second, "Delete")
	mustOK(t, r.err)
	assert.True(t, r.deleted)
	c := waitFor(t, cp, 5*time.Second, "copy")
	assert.ErrorIs(t, c.err, ErrSourceNotFound)
	assert.Empty(t, s.storedIDs(), "no copy node stored")
	assert.Equal(t, want, nodeDirs(t), "copy node directory removed")
}

// shortLockWait makes lockCopySource give up on the owner lock after d.
func shortLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	prev := copySourceLockWait
	copySourceLockWait = d
	t.Cleanup(func() { copySourceLockWait = prev })
}

// startUpdate runs Update(params) on node id while holding its lock, like the
// PUT handler; locked is closed once the lock is held.
func startUpdate(t *testing.T, id string, params map[string]string) (locked chan struct{}, done chan error) {
	t.Helper()
	locked, done = make(chan struct{}), make(chan error, 1)
	go func() {
		if err := locker.NodeLockMgr.LockNode(id); err != nil {
			done <- err
			return
		}
		defer locker.NodeLockMgr.UnlockNode(id)
		close(locked)
		n, err := Load(id)
		if err == nil {
			err = n.Update(params, file.FormFiles{}, true)
		}
		done <- err
	}()
	return
}

// addEmpty stores node id without a file.
func (s *delStore) addEmpty(t *testing.T, id string) {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}}
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	s.nodes[id] = copyNode(n)
}

// D12: Delete removes the node while W waits for its lock. W gets the lock;
// a later locker X of the same id waits for W's unlock (the entry is not
// dropped, also not by RemoveOld) and then holds the lock alone.
func TestDeleteWaiterAndNewLocker(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	a := "c0f1e2-stale-waiter"
	s.addNode(t, a, "")
	writeRegular(t, a)
	entered, release := blockDeleteInFind(t, s)
	del := startDelete(t, a)
	<-entered
	gotW := make(chan error, 1)
	go func() { gotW <- locker.NodeLockMgr.LockNode(a) }()
	assertWaiting(t, gotW, "waiter while Delete holds the lock")
	release()

	r := waitFor(t, del, 5*time.Second, "Delete")
	mustOK(t, r.err)
	assert.True(t, r.deleted)
	mustOK(t, waitFor(t, gotW, time.Second, "waiter"))
	locker.NodeLockMgr.RemoveOld(0)

	gotX := make(chan error, 1)
	go func() { gotX <- locker.NodeLockMgr.LockNode(a) }()
	assertWaiting(t, gotX, "new locker while the waiter holds the lock")
	assert.False(t, lockFree(a), "a third locker cannot take it either")
	locker.NodeLockMgr.UnlockNode(a) // W
	mustOK(t, waitFor(t, gotX, time.Second, "new locker"))
	assert.False(t, lockFree(a), "held by the new locker alone")
	locker.NodeLockMgr.UnlockNode(a) // X
	assert.True(t, lockFree(a))
}

// D13: PUT B copy_data=C and PUT C copy_data=B on two empty nodes at once.
// Each holds its own lock and cannot get the other's: instead of waiting for
// each other, they give up after copySourceLockWait (5 s here; 60 s in production)
// with ErrSourceBusy (HTTP 503). The one giving up first releases its node,
// so the other may still get it in time and succeed; never both.
func TestCrossCopyDataDoesNotHang(t *testing.T) {
	shortLockWait(t, 5*time.Second)
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	b, c := "c0f1e2-cross-b", "c0f1e2-cross-c"
	s.addEmpty(t, b)
	s.addEmpty(t, c)
	// both handlers hold their node lock before either looks at the source
	mustOK(t, locker.NodeLockMgr.LockNode(b))
	mustOK(t, locker.NodeLockMgr.LockNode(c))
	update := func(id, src string) chan error {
		done := make(chan error, 1)
		go func() {
			defer locker.NodeLockMgr.UnlockNode(id)
			n, err := Load(id)
			if err == nil {
				err = n.Update(map[string]string{"copy_data": src}, file.FormFiles{}, true)
			}
			done <- err
		}()
		return done
	}
	begin := time.Now()
	doneB, doneC := update(b, c), update(c, b)
	errB := waitFor(t, doneB, copySourceLockWait+3*time.Second, "PUT "+b+" copy_data="+c)
	errC := waitFor(t, doneC, copySourceLockWait+3*time.Second, "PUT "+c+" copy_data="+b)
	assert.Less(t, time.Since(begin), copySourceLockWait+3*time.Second)
	assert.False(t, errB == nil && errC == nil, "not both copied: each held its node during its copy")
	for _, r := range []struct {
		id, src string
		err     error
	}{{b, c, errB}, {c, b, errC}} {
		if r.err == nil {
			assert.Equal(t, dataPath(r.src), s.path(r.id), "copy saved")
		} else {
			assert.ErrorIs(t, r.err, ErrSourceBusy, r.id)
			assert.Equal(t, "", s.path(r.id), "node unchanged")
		}
	}
	assert.True(t, lockFree(b) && lockFree(c))
}

// D14: X is a copy of O made while O had no file; O got an upload since.
// DELETE O holds O and locks X, the only node using its data file, while PUT
// X copy_data=O holds X and needs O's lock. The PUT gives up after
// copySourceLockWait with ErrSourceBusy, the Delete waits for X meanwhile
// (never both locks with one request each) and then deletes O. X has no file
// of its own, so nothing is handed over to it: a later upload to X must not
// land on bytes that other nodes use.
func TestCopyOntoCopyWhileOwnerDeleted(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	shortLockWait(t, 2*time.Second)
	o, x := "c0f1e2-handover-own", "c0f1e2-handover-cpy"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addCopy(t, x, o)
	s.nodes[x].File.Size, s.nodes[x].File.Checksum = 0, nil // copied while o was empty

	entered, release := blockDeleteInFind(t, s)
	del := startHandOver(t, o)
	<-entered
	locked, put := startUpdate(t, x, map[string]string{"copy_data": o})
	waitFor(t, locked, time.Second, "PUT taking the lock of "+x)
	assertWaiting(t, put, "PUT while Delete holds the owner lock")
	release()
	assertWaiting(t, del, "Delete while the PUT holds the copy node lock")

	err := waitFor(t, put, 5*time.Second, "PUT "+x+" copy_data="+o)
	assert.ErrorIs(t, err, ErrSourceBusy)
	r := waitFor(t, del, 5*time.Second, "Delete")
	mustOK(t, r.err)
	assert.True(t, r.deleted)
	assert.False(t, s.has(o))
	assert.Equal(t, dataPath(o), s.path(x), "copy node without a file left as it was")
	_, lerr := os.Lstat(dataPath(x))
	assert.True(t, os.IsNotExist(lerr), "no data file handed over to a node without a file")
	assert.True(t, lockFree(o) && lockFree(x))
}

// A database error loading the source, or the node owning its data file,
// wraps ErrSourceLookup (HTTP 500), not ErrSourceNotFound.
func TestCopyDataSourceLookupError(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	x, a := "c0f1e200-0000-4000-8000-0000000db0e1", "c0f1e2-dberr-cpy"
	s.addNode(t, x, "")
	s.addCopy(t, a, x)
	for _, failing := range []string{a, x} {
		s.loadErr = failing
		_, _, err := lockCopySource("c0f1e2-dberr-new", a)
		assert.ErrorIs(t, err, ErrSourceLookup, failing)
		assert.False(t, errors.Is(err, ErrSourceNotFound), failing)
		assert.True(t, lockFree(x), failing)
	}
}
