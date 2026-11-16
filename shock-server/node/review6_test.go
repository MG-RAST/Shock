package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// filelessCopyOf is a copy made while src had no file: file.path set, no size, no md5
func filelessCopyOf(id string, src string) Node {
	n := copyOf(id, src)
	n.Indexes = Indexes{}
	n.File.Checksum = map[string]string{}
	return n
}

// savedAs reports whether id was saved (by anyone) since f.saves was last reset
func (f *fakeDB) savedAs(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.saves {
		if strings.HasPrefix(s, id+"=") {
			return true
		}
	}
	return false
}

// signalLock makes lockNode signal ch when it is about to wait on node id (real locks)
func (f *fakeDB) signalLock(id string, ch chan bool) {
	var once sync.Once
	lockNode = func(l string) error {
		if l == id {
			once.Do(func() { ch <- true })
		}
		return locker.NodeLockMgr.LockNode(l)
	}
}

// review 6, finding 1 / decision A: every upload onto a fileless copy X of A writes X's own data
// file and clears file.path; A's data file (used by B too) is not touched
func TestUploadOntoFilelessCopyWritesOwnDataFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	savedLocal := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = savedLocal }()
	conf.PATH_LOCAL = filepath.Join(root, "local")
	for _, c := range []string{"upload", "copy_file", "parts"} {
		t.Run(c, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0755)
			f := newFakeDB(t)
			f.noOpen()
			f.add(withFile(Node{Id: testUUID}))
			masterLayout(t, testUUID, "A bytes")
			x := f.add(filelessCopyOf(copyUUID, testUUID))
			f.add(withFile(copyOf(copy2UUID, testUUID)))
			var err error
			switch c {
			case "upload":
				up := filepath.Join(root, "upload")
				mustWrite(t, up, "X bytes")
				err = x.Update(map[string]string{}, file.FormFiles{"upload": file.FormFile{Name: "x.txt", Path: up}}, true)
			case "copy_file":
				src := filepath.Join(conf.PATH_LOCAL, "x.txt")
				mustWrite(t, src, "X bytes")
				err = x.Update(map[string]string{"path": src, "action": "copy_file"}, file.FormFiles{}, true)
			case "parts":
				mustWrite(t, getPath(copyUUID)+"/parts/1", "X bytes")
				SetFileFromParts(copyUUID, "", 1, false)
			}
			if err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			if got := content(dataFile(testUUID)); got != "A bytes" {
				t.Errorf("A's data file overwritten: %q", got)
			}
			if got := content(dataFile(copyUUID)); got != "X bytes" {
				t.Errorf("X's data file %q", got)
			}
			saved, _ := f.node(copyUUID)
			if saved.File.Path != "" || !saved.HasFile() {
				t.Errorf("X saved with file.path %q, has file %v", saved.File.Path, saved.HasFile())
			}
			if b, _ := f.node(copy2UUID); b.File.Path != dataFile(testUUID) || f.savedAs(copy2UUID) {
				t.Errorf("B changed: file.path %q", b.File.Path)
			}
		})
	}
}

// startDelete runs a.Delete in the background and waits until it waits on the lock of copy id
func startDelete(t *testing.T, f *fakeDB, a *Node, id string) chan error {
	t.Helper()
	waiting := make(chan bool, 1)
	f.signalLock(id, waiting)
	deleted := make(chan error, 1)
	go func() { _, err := a.Delete(); deleted <- err }()
	await(t, waiting, "Delete waiting on "+id)
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-deleted:
		t.Fatalf("Delete did not wait for %s: %v", id, err)
	default:
	}
	return deleted
}

func awaitErr(t *testing.T, ch chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s stalled", what)
	}
	return nil
}

// review 6, finding 2 / decision B: a PUT on copy X that completes while Delete of its owner A waits
// on X keeps its change; the hand-over works on X as reloaded under its lock
func TestDeleteHandOverReloadsCopies(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)

	t.Run("acl change", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		f := newFakeDB(t)
		f.realLocks()
		f.noOpen()
		a := f.add(withFile(Node{Id: testUUID}))
		masterLayout(t, testUUID, "A bytes")
		f.add(withFile(copyOf(copyUUID, testUUID)))
		if err := locker.NodeLockMgr.LockNode(copyUUID); err != nil { // PUT /node/X/acl holds X
			t.Fatal(err)
		}
		deleted := startDelete(t, f, a, copyUUID)
		x, err := loadNode(copyUUID)
		if err != nil {
			t.Fatal(err)
		}
		x.Acl.SetOwner("new owner")
		if err := saveNode(x); err != nil {
			t.Fatal(err)
		}
		locker.NodeLockMgr.UnlockNode(copyUUID)
		if err := awaitErr(t, deleted, "Delete"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		got, ok := f.node(copyUUID)
		if !ok || got.Acl.Owner != "new owner" {
			t.Errorf("the ACL change was undone: owner %q", got.Acl.Owner)
		}
		if got.File.Path != "" || content(dataFile(copyUUID)) != "A bytes" {
			t.Errorf("X not the new owner: file.path %q", got.File.Path)
		}
		if _, ok := f.node(testUUID); ok {
			t.Error("A not deleted")
		}
	})

	t.Run("copy_data", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		f := newFakeDB(t)
		f.realLocks()
		f.noOpen()
		a := f.add(withFile(Node{Id: testUUID}))
		masterLayout(t, testUUID, "A bytes")
		x := f.add(filelessCopyOf(copyUUID, testUUID)) // first by created_on
		f.add(withFile(copyOf(copy2UUID, testUUID)))
		b := withFile(Node{Id: otherUUID})
		b.Acl.SetOwner(testUser.Uuid)
		f.add(b)
		masterLayout(t, otherUUID, "B bytes")
		if err := locker.NodeLockMgr.LockNode(copyUUID); err != nil { // PUT /node/X copy_data=B holds X
			t.Fatal(err)
		}
		deleted := startDelete(t, f, a, copyUUID)
		if err := x.Update(map[string]string{"copy_data": otherUUID}, file.FormFiles{}, true); err != nil {
			t.Fatalf("PUT X copy_data=B: %v", err)
		}
		locker.NodeLockMgr.UnlockNode(copyUUID)
		if err := awaitErr(t, deleted, "Delete"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got, _ := f.node(copyUUID); got.File.Path != dataFile(otherUUID) || present(dataFile(copyUUID)) {
			t.Errorf("X lost its copy of B: file.path %q, own data file present=%v", got.File.Path, present(dataFile(copyUUID)))
		}
		if got, _ := f.node(copy2UUID); got.File.Path != "" || content(dataFile(copy2UUID)) != "A bytes" {
			t.Errorf("Y not the new owner: file.path %q", got.File.Path)
		}
		if content(dataFile(otherUUID)) != "B bytes" {
			t.Error("B's data file changed")
		}
	})

	t.Run("copy deleted", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		f := newFakeDB(t)
		f.realLocks()
		f.noOpen()
		a := f.add(withFile(Node{Id: testUUID}))
		masterLayout(t, testUUID, "A bytes")
		x := f.add(withFile(copyOf(copyUUID, testUUID)))
		f.add(withFile(copyOf(copy2UUID, testUUID)))
		mustWrite(t, getPath(copyUUID)+"/"+copyUUID+".bson", "bson")
		// DELETE X holds X, blocked in its first query
		inQuery := make(chan bool, 1)
		release := make(chan bool)
		var closed sync.Once
		unblock := func() { closed.Do(func() { close(release) }) }
		defer unblock()
		var queries int32
		f.findHook = func() { // not a sync.Once: Delete A's query must not wait for it
			if atomic.AddInt32(&queries, 1) == 1 {
				inQuery <- true
				<-release
			}
		}
		xDeleted := make(chan error, 1)
		go func() { _, err := x.Delete(); xDeleted <- err }()
		await(t, inQuery, "DELETE X holding X")
		deleted := startDelete(t, f, a, copyUUID)
		unblock()
		if err := awaitErr(t, xDeleted, "DELETE X"); err != nil {
			t.Fatalf("DELETE X: %v", err)
		}
		if err := awaitErr(t, deleted, "DELETE A"); err != nil {
			t.Fatalf("DELETE A: %v", err)
		}
		if _, ok := f.node(copyUUID); ok || f.savedAs(copyUUID) || present(getPath(copyUUID)) {
			t.Errorf("X resurrected: saves %v", f.saves)
		}
		if got, _ := f.node(copy2UUID); got.File.Path != "" || content(dataFile(copy2UUID)) != "A bytes" {
			t.Errorf("Y not the new owner: file.path %q", got.File.Path)
		}
	})
}

// decision B: the new owner is the first copy with a file; fileless copies are only re-pointed;
// with no copy with a file nothing is handed over and the node is deleted
func TestDeleteHandOverOwnerHasFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)

	t.Run("first copy fileless", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		f := newFakeDB(t)
		f.noOpen()
		a := f.add(withFile(Node{Id: testUUID}))
		masterLayout(t, testUUID, "A bytes")
		f.add(filelessCopyOf(copyUUID, testUUID))
		f.add(withFile(copyOf(copy2UUID, testUUID)))
		f.add(filelessCopyOf(otherUUID, testUUID))
		if deleted, err := a.Delete(); err != nil || !deleted {
			t.Fatalf("Delete = %v, %v", deleted, err)
		}
		want := []string{copy2UUID + "=", copyUUID + "=" + dataFile(copy2UUID), otherUUID + "=" + dataFile(copy2UUID)}
		if fmt.Sprint(f.saves) != fmt.Sprint(want) {
			t.Errorf("saves %v, want %v", f.saves, want)
		}
		if content(dataFile(copy2UUID)) != "A bytes" || present(dataFile(copyUUID)) || present(dataFile(otherUUID)) {
			t.Error("data file not with the copy that has a file")
		}
		if n, _ := f.node(copyUUID); n.HasFile() {
			t.Error("fileless copy got a file")
		}
	})

	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("no copy with a file, data file missing=%v", missing), func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			f := newFakeDB(t)
			f.noOpen()
			a := f.add(withFile(Node{Id: testUUID}))
			if missing {
				mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			} else {
				masterLayout(t, testUUID, "A bytes")
			}
			f.add(filelessCopyOf(copyUUID, testUUID))
			if deleted, err := a.Delete(); err != nil || !deleted {
				t.Fatalf("Delete = %v, %v", deleted, err)
			}
			if len(f.saves) != 0 || present(dataFile(copyUUID)) || present(getPath(testUUID)) {
				t.Errorf("saves %v, X data present=%v, A dir present=%v", f.saves, present(dataFile(copyUUID)), present(getPath(testUUID)))
			}
			if n, _ := f.node(copyUUID); n.File.Path != dataFile(testUUID) {
				t.Errorf("X file.path %q", n.File.Path)
			}
		})
	}
}

// review 6, finding 3 / decision C: a node whose data is not its own data file is deleted without a
// hand-over and without 409, even with copies of its (missing) data file
func TestDeleteNotOwnDataFileNoConflict(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	external := filepath.Join(root, "local", "kept.fastq")
	for _, path := range []string{"copy of X", "keep_file"} {
		t.Run(path, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			f := newFakeDB(t)
			f.noOpen()
			a := withFile(Node{Id: testUUID})
			if path == "keep_file" {
				mustWrite(t, external, "kept")
				a.File.Path = external
			} else {
				f.add(withFile(Node{Id: otherUUID}))
				masterLayout(t, otherUUID, "X bytes")
				a.File.Path = dataFile(otherUUID)
			}
			an := f.add(a)
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			f.add(withFile(copyOf(copyUUID, testUUID))) // B copied A while A had no file
			deleted, err := an.Delete()
			if err != nil || !deleted {
				t.Fatalf("Delete = %v, %v", deleted, err)
			}
			if len(f.saves)+len(f.opened) != 0 {
				t.Errorf("saves %v opened %v", f.saves, f.opened)
			}
			if path == "keep_file" && content(external) != "kept" {
				t.Error("kept file changed")
			}
			if path != "keep_file" && content(dataFile(otherUUID)) != "X bytes" {
				t.Error("X's data file changed")
			}
		})
	}
}

// decision H: a source lookup that fails with a database error is ErrSourceLookup (500), not 404
func TestCopySourceLookupError(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.noOpen()
	src := withFile(copyOf(otherUUID, testUUID)) // its data file belongs to testUUID
	src.Acl.SetOwner(testUser.Uuid)
	f.add(src)
	f.add(withFile(Node{Id: testUUID}))
	fakeLoad := loadNode
	dbErr := errors.New("no reachable servers")
	failing := ""
	loadNode = func(id string) (*Node, error) {
		if id == failing {
			return nil, dbErr
		}
		return fakeLoad(id)
	}
	// POST copy_data / parent_node: the pre-check
	failing = otherUUID
	for _, p := range []string{"copy_data", "parent_node"} {
		_, err := CreateNodeUpload(&user.User{Uuid: testUser.Uuid}, map[string]string{p: otherUUID}, file.FormFiles{})
		if !errors.Is(err, ErrSourceLookup) || errors.Is(err, ErrSourceNotFound) {
			t.Errorf("%s: %v is not ErrSourceLookup", p, err)
		}
	}
	// PUT copy_data: the owner of the source's data file cannot be loaded
	failing = testUUID
	_, _, err := lockCopySource(copy2UUID, otherUUID)
	if !errors.Is(err, ErrSourceLookup) {
		t.Errorf("owner lookup: %v is not ErrSourceLookup", err)
	}
	// a missing source stays ErrSourceNotFound
	failing = ""
	if _, err := copyNode(copy2UUID); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("missing source: %v is not ErrSourceNotFound", err)
	}
}

// review 6 (production), finding 3: the reaper never waits on a locked copy; delete(true) and
// ExpireNodeFiles return errNodeBusy at once and change nothing
func TestReaperSkipsLockedCopy(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := []interface{}{conf.NODE_DATA_REMOVAL, conf.MIN_REPLICA_COUNT, conf.LocationsMap}
	defer func() {
		conf.NODE_DATA_REMOVAL = saved[0].(bool)
		conf.MIN_REPLICA_COUNT = saved[1].(int)
		conf.LocationsMap = saved[2].(map[string]*conf.LocationConfig)
	}()
	conf.NODE_DATA_REMOVAL = true
	conf.MIN_REPLICA_COUNT = 1
	conf.LocationsMap = map[string]*conf.LocationConfig{"anls3_mgrast": {ID: "anls3_mgrast", Type: "S3", Persistent: true}}
	f := newFakeDB(t)
	f.realLocks()
	f.noOpen()
	a := f.add(withFile(Node{Id: testUUID, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}}))
	masterLayout(t, testUUID, "A bytes")
	f.add(withFile(copyOf(copyUUID, testUUID)))
	if err := locker.NodeLockMgr.LockNode(copyUUID); err != nil { // e.g. a copy_data restore under X's lock
		t.Fatal(err)
	}
	for _, c := range []string{"expired node", "expire files"} {
		var err error
		within(t, 2*time.Second, c, func() {
			if c == "expired node" {
				_, err = a.delete(true)
			} else {
				_, err = a.ExpireNodeFiles()
			}
		})
		if err != errNodeBusy {
			t.Errorf("%s: %v is not errNodeBusy", c, err)
		}
	}
	locker.NodeLockMgr.UnlockNode(copyUUID)
	if _, ok := f.node(testUUID); !ok || len(f.saves)+len(f.deleted) != 0 {
		t.Errorf("changed: saves %v deleted %v", f.saves, f.deleted)
	}
	if content(dataFile(testUUID)) != "A bytes" || present(dataFile(copyUUID)) {
		t.Error("data file moved")
	}
	if !lockFree(testUUID) || !lockFree(copyUUID) {
		t.Error("lock still held")
	}
	// once X is free the reaper goes on
	if deleted, err := a.ExpireNodeFiles(); err != nil || !deleted {
		t.Errorf("ExpireNodeFiles after X was released = %v, %v", deleted, err)
	}
	if content(dataFile(copyUUID)) != "A bytes" {
		t.Error("not handed over after X was released")
	}
}
