package node

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// addFileless stores a copy node of src made while src had no file: it has
// src's file.path but no file of its own (an empty checksum map, as New gives).
func (s *delStore) addFileless(t *testing.T, id string, src string) {
	t.Helper()
	s.addCopy(t, id, src)
	s.nodes[id].File.Size, s.nodes[id].File.Checksum = 0, map[string]string{}
}

// refQueries returns the number of reference queries answered so far.
func (s *delStore) refQueries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queries
}

// holdLock takes the node lock of id; the returned unlock releases it once.
func holdLock(t *testing.T, id string) (unlock func()) {
	t.Helper()
	mustOK(t, locker.NodeLockMgr.LockNode(id))
	done := false
	unlock = func() {
		if !done {
			done = true
			locker.NodeLockMgr.UnlockNode(id)
		}
	}
	t.Cleanup(unlock)
	return
}

// startDeleteWaitingOn starts Delete of o and checks that it looked up the
// nodes using o's data file and now waits for the lock of a copy node.
func startDeleteWaitingOn(t *testing.T, s *delStore, o string) chan deleteResult {
	t.Helper()
	del := startHandOver(t, o)
	assertWaiting(t, del, "Delete while a copy node is locked")
	assert.Equal(t, 1, s.refQueries(), "Delete looked up the copy nodes before waiting")
	return del
}

func mustDelete(t *testing.T, del chan deleteResult) {
	t.Helper()
	r := waitFor(t, del, 5*time.Second, "Delete")
	mustOK(t, r.err)
	assert.True(t, r.deleted)
}

func upload(t *testing.T, id string, content string) error {
	t.Helper()
	up := filepath.Join(conf.PATH_DATA, "upload-"+id)
	mustOK(t, os.WriteFile(up, []byte(content), 0600))
	n, err := Load(id)
	mustOK(t, err)
	return n.Update(map[string]string{}, file.FormFiles{"upload": {Name: "u.txt", Path: up, Checksum: map[string]string{"md5": md5Of(content)}}}, true)
}

// An upload to a node without a file that still has the file.path of its
// source writes the node's own data file and clears file.path; the source's
// data file is not touched.
func TestUploadToFilelessCopyWritesOwnDataFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x := "c0f1e2-upload-own", "c0f1e2-upload-cpy"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addFileless(t, x, o)

	mustOK(t, upload(t, x, "new upload"))
	assert.Equal(t, "", s.path(x))
	assert.Equal(t, "new upload", readData(t, dataPath(x)))
	assert.Equal(t, delContent, readData(t, dataPath(o)), "data file of the source untouched")
}

// SetFileFromPath (copy_file) and SetFileFromParts write the node's own data
// file too and clear file.path; keep_file still points file.path at the path.
func TestSetFileFromPathAndPartsWriteOwnDataFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x, y, z := "c0f1e2-setf-own", "c0f1e2-setf-path", "c0f1e2-setf-parts", "c0f1e2-setf-keep"
	s.addNode(t, o, "")
	writeRegular(t, o)
	for _, id := range []string{x, y, z} {
		s.addFileless(t, id, o)
	}
	mustOK(t, os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0700))
	localDir := t.TempDir()
	oldLocal := conf.PATH_LOCAL
	conf.PATH_LOCAL = localDir
	t.Cleanup(func() { conf.PATH_LOCAL = oldLocal })
	local := filepath.Join(localDir, "local.txt")
	mustOK(t, os.WriteFile(local, []byte("local content"), 0600))

	n, err := Load(x)
	mustOK(t, err)
	mustOK(t, n.SetFileFromPath(local, "copy_file"))
	assert.Equal(t, "", n.File.Path)
	assert.Equal(t, "local content", readData(t, dataPath(x)))

	n, err = Load(z)
	mustOK(t, err)
	mustOK(t, n.SetFileFromPath(local, "keep_file"))
	assert.Equal(t, local, n.File.Path)

	mustOK(t, os.MkdirAll(filepath.Join(uuid2Path(y), "parts"), 0700))
	mustOK(t, os.WriteFile(filepath.Join(uuid2Path(y), "parts", "1"), []byte("part content"), 0600))
	locker.FileLockMgr.Add(y)
	t.Cleanup(func() { locker.FileLockMgr.Remove(y) })
	SetFileFromParts(y, "", 1, false)
	assert.Nil(t, locker.FileLockMgr.Get(y), "parts closed without error")
	assert.Equal(t, "", s.path(y))
	assert.Equal(t, "part content", readData(t, dataPath(y)))

	assert.Equal(t, delContent, readData(t, dataPath(o)), "data file of the source untouched")
}

// Delete hands the data file over to the first copy node with a file of its
// own, not to a copy node without one that comes first; that one is only
// pointed at the new file, and a later upload to it does not overwrite it.
func TestDeleteHandsOverToCopyWithFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x, y := "c0f1e2-owner-own", "c0f1e2-owner-a-nofile", "c0f1e2-owner-b-file"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addFileless(t, x, o)
	s.addCopy(t, y, o)

	ok, err := handOverNode(t, o)
	mustOK(t, err)
	assert.True(t, ok)
	assert.Equal(t, "", s.path(y))
	assert.Equal(t, delContent, readData(t, dataPath(y)))
	assert.Equal(t, dataPath(y), s.path(x))

	mustOK(t, upload(t, x, "new upload"))
	assert.Equal(t, "", s.path(x))
	assert.Equal(t, "new upload", readData(t, dataPath(x)))
	assert.Equal(t, delContent, readData(t, dataPath(y)), "data file of the new owner untouched")
}

// A PUT on copy node X that changes its ACL completes while Delete of X's
// data owner waits for X's lock: the hand-over saves X as loaded under the
// lock, so the change is kept.
func TestDeleteHandOverKeepsACLChangedWhileWaiting(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x := "c0f1e2-acl-own", "c0f1e2-acl-cpy"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addCopy(t, x, o)

	unlock := holdLock(t, x)
	del := startDeleteWaitingOn(t, s, o)
	n, err := Load(x)
	mustOK(t, err)
	n.Acl.Set("reader-uuid", acl.Rights{"read": true})
	mustOK(t, n.Save())
	unlock()
	mustDelete(t, del)

	got, err := Load(x)
	mustOK(t, err)
	assert.Contains(t, got.Acl.Read, "reader-uuid", "ACL change kept")
	assert.Equal(t, "", got.File.Path, "copy node owns the data file now")
	assert.Equal(t, delContent, readData(t, dataPath(x)))
	assert.True(t, lockFree(o) && lockFree(x))
}

// A PUT copy_data=B on copy node X without a file completes while Delete of
// X's data owner waits for X's lock: X keeps B's data file and is not handed
// anything; the data file goes to the next copy node with a file.
func TestDeleteHandOverSkipsCopyRepointedWhileWaiting(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x, y, b := "c0f1e2-rept-own", "c0f1e2-rept-a-cpy", "c0f1e2-rept-b-cpy", "c0f1e2-rept-other"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addFileless(t, x, o)
	s.addCopy(t, y, o)
	s.addNode(t, b, "")
	writeRegular(t, b)

	unlock := holdLock(t, x)
	del := startDeleteWaitingOn(t, s, o)
	n, err := Load(x)
	mustOK(t, err)
	mustOK(t, n.Update(map[string]string{"copy_data": b}, file.FormFiles{}, true))
	unlock()
	mustDelete(t, del)

	assert.False(t, s.has(o))
	assert.Equal(t, dataPath(b), s.path(x), "copy_data kept")
	_, lerr := os.Lstat(dataPath(x))
	assert.True(t, os.IsNotExist(lerr), "nothing handed over to the re-pointed node")
	assert.Equal(t, "", s.path(y))
	assert.Equal(t, delContent, readData(t, dataPath(y)))
	assert.Equal(t, delContent, readData(t, dataPath(b)))
	assert.True(t, lockFree(o) && lockFree(x) && lockFree(b))
}

// blockOneDelete is a delStore whose answer to the virtual node query of
// Delete of node id waits for proceed.
type blockOneDelete struct {
	*delStore
	id      string
	entered chan struct{}
	proceed chan struct{}
}

func (s *blockOneDelete) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	if v, ok := q["file.virtual_parts"]; ok && v == s.id {
		s.entered <- struct{}{}
		<-s.proceed
	}
	return s.delStore.Find(q, results, order, page)
}

// DELETE of copy node X completes while Delete of X's data owner waits for
// X's lock: X is not saved again (no resurrection in the database or on
// disk), and the data file goes to the next copy node.
func TestDeleteHandOverDoesNotResurrectDeletedCopy(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	o, x, y := "c0f1e2-resu-own", "c0f1e2-resu-a-cpy", "c0f1e2-resu-b-cpy"
	s.addNode(t, o, "")
	writeRegular(t, o)
	s.addCopy(t, x, o)
	s.addCopy(t, y, o)
	bs := &blockOneDelete{delStore: s, id: x, entered: make(chan struct{}, 1), proceed: make(chan struct{})}
	store = bs

	delX := startHandOver(t, x)
	waitFor(t, bs.entered, time.Second, "Delete of "+x+" holding its lock")
	delO := startDeleteWaitingOn(t, s, o)
	close(bs.proceed)
	mustDelete(t, delX)
	mustDelete(t, delO)

	assert.Equal(t, []string{y}, s.storedIDs())
	_, serr := os.Stat(uuid2Path(x))
	assert.True(t, os.IsNotExist(serr), "data dir of the deleted copy node not recreated")
	assert.Equal(t, "", s.path(y))
	assert.Equal(t, delContent, readData(t, dataPath(y)))
	assert.True(t, lockFree(o) && lockFree(x) && lockFree(y))
}

// A node that does not own its data file (a copy of X) is deleted without a
// hand-over, also if a node copied from it earlier names its data file,
// which is missing: no 409, X's data file untouched.
func TestDeleteNodeNotOwningDataFile(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	x, a, b := "c0f1e2-nown-src", "c0f1e2-nown-cpy", "c0f1e2-nown-old"
	s.addNode(t, x, "")
	writeRegular(t, x)
	s.addCopy(t, a, x)     // A got copy_data=X ...
	s.addFileless(t, b, a) // ... after B had copied A without a file

	ok, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, ok)
	assert.False(t, s.has(a))
	assert.Equal(t, dataPath(a), s.path(b), "nothing handed over")
	assert.Equal(t, delContent, readData(t, dataPath(x)))
	assert.True(t, lockFree(a) && lockFree(b))
}

// Every reaper pass drops lock entries that are free and older than an hour,
// also when no node expired; held and recent entries stay.
func TestReaperPassRemovesOldLockEntries(t *testing.T) {
	useLogger()
	prev := store
	store = &memStore{nodes: map[string]*Node{}} // no expired nodes (Find fails)
	t.Cleanup(func() { store = prev })
	old, fresh, held := "c0f1e2-lock-old", "c0f1e2-lock-fresh", "c0f1e2-lock-held"
	for _, id := range []string{old, fresh, held} {
		assert.True(t, locker.NodeLockMgr.TryLockNode(id), id)
	}
	locker.NodeLockMgr.UnlockNode(old)
	locker.NodeLockMgr.UnlockNode(fresh)
	t.Cleanup(func() { locker.NodeLockMgr.UnlockNode(held) })
	all := locker.NodeLockMgr.GetAll()
	locker.NodeLockMgr.Lock()
	for _, n := range all {
		if n.Id == old || n.Id == held {
			n.Updated = time.Now().Add(-2 * time.Hour)
		}
	}
	locker.NodeLockMgr.Unlock()

	NewNodeReaper().pass()
	ids := map[string]bool{}
	for _, n := range locker.NodeLockMgr.GetAll() {
		ids[n.Id] = true
	}
	assert.False(t, ids[old], "old free entry dropped")
	assert.True(t, ids[fresh], "recent entry kept")
	assert.True(t, ids[held], "held entry kept")
}

// POST copy_data or parent_node with an unknown source wraps
// ErrSourceNotFound (404), a database error ErrSourceLookup (500).
func TestCreateWithSourceLookupErrors(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	noOpenData(t)
	a := "c0f1e2-post-src"
	s.addNode(t, a, "")
	writeRegular(t, a)
	for _, param := range []string{"copy_data", "parent_node"} {
		_, err := CreateNodeUpload(copyAdmin, map[string]string{param: "c0f1e2-post-none"}, file.FormFiles{})
		assert.ErrorIs(t, err, ErrSourceNotFound, param)
		s.loadErr = a
		_, err = CreateNodeUpload(copyAdmin, map[string]string{param: a}, file.FormFiles{})
		assert.ErrorIs(t, err, ErrSourceLookup, param)
		assert.False(t, errors.Is(err, ErrSourceNotFound), param)
		s.loadErr = ""
	}
}
