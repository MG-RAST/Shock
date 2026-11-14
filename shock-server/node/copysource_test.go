package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
)

const otherUUID = "9a7f3e4c-2d31-4e5f-9a01-3456789abcde"

var testUser = &user.User{Uuid: "tester"}

// realLocks makes the copy-source and copy-node locks the real node locks
func (f *fakeDB) realLocks() {
	lockNode = func(id string) error { return locker.NodeLockMgr.LockNode(id) }
	unlockNode = func(id string) { locker.NodeLockMgr.UnlockNode(id) }
}

// restoreS3 makes openData restore like an S3 import: real file in the cache, symlink in data
func (f *fakeDB) restoreS3(id string, body string) {
	f.open = func(p string) (*os.File, error) {
		mustWrite(f.t, cacheFile(id), body)
		mustWrite(f.t, filepath.Join(cacheDir(id), "idx", "record.idx"), "idx")
		mustLink(f.t, cacheFile(id), p)
		mustLink(f.t, filepath.Join(cacheDir(id), "idx", "record.idx"), getPath(id)+"/idx/record.idx")
		return os.Open(p)
	}
}

// evicted is an S3-backed node with a file whose cache copy was evicted: only the .bson is left
func evicted(t *testing.T, f *fakeDB, id string) *Node {
	n := withFile(Node{Id: id, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}})
	n.Acl.SetOwner(testUser.Uuid)
	a := f.add(n)
	os.MkdirAll(getPath(id)+"/idx", 0755)
	mustWrite(t, getPath(id)+"/"+id+".bson", "bson")
	return a
}

// copyNode creates a copy of src through CreateNodeUpload as POST /node copy_data=src does
func copyNode(src string) (*Node, error) {
	return CreateNodeUpload(testUser, map[string]string{"copy_data": src}, file.FormFiles{})
}

// lockFree reports whether node id can be locked now (and leaves it unlocked)
func lockFree(id string) bool {
	if !locker.NodeLockMgr.TryLockNode(id) {
		return false
	}
	locker.NodeLockMgr.UnlockNode(id)
	return true
}

// await fails the test if ch does not deliver within 5s
func await(t *testing.T, ch <-chan bool, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen within 5s", what)
	}
}

// D.1: copy_data from an evicted node restores its data file once, then saves the copy
func TestCopyDataRestoresEvictedSource(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.realLocks()
	evicted(t, f, testUUID)
	f.restoreS3(testUUID, "restored")
	b, err := copyNode(testUUID)
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if len(f.opened) != 1 || f.opened[0] != dataFile(testUUID) {
		t.Errorf("restores %v", f.opened)
	}
	saved, ok := f.node(b.Id)
	if !ok || saved.File.Path != dataFile(testUUID) || saved.Type != "copy" {
		t.Fatalf("copy saved=%v %+v", ok, saved.File)
	}
	if content(saved.File.Path) != "restored" {
		t.Errorf("copy data %q", content(saved.File.Path))
	}
	if !lockFree(testUUID) || !lockFree(b.Id) {
		t.Error("lock still held")
	}
	// a present data file is not downloaded again
	if _, err := copyNode(testUUID); err != nil || len(f.opened) != 1 {
		t.Errorf("second copy: %v, restores %v", err, f.opened)
	}
}

// D.2: an unrestorable source (download fails, or its cache dir is pinned) creates nothing
func TestCopyDataSourceUnavailable(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, c := range []string{"download fails", "pinned"} {
		t.Run(c, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			f.realLocks()
			evicted(t, f, testUUID)
			if c == "pinned" {
				f.realOpen() // the real FMOpen refuses to download into a pinned cache dir
				mustWrite(t, filepath.Join(cacheDir(testUUID), testUUID+".pinned"), "/x/y.data\n")
			} else {
				f.fakeLoad()
			}
			b, err := copyNode(testUUID)
			if !errors.Is(err, ErrSourceDataUnavailable) {
				t.Fatalf("copy error %v is not ErrSourceDataUnavailable", err)
			}
			wantErr(t, "copy", err, "copy not created: data file of "+testUUID+" missing locally and not restorable: ")
			if c == "pinned" {
				wantErr(t, "copy", err, "is pinned")
			}
			if len(f.opened) != 1 {
				t.Errorf("restores %v", f.opened)
			}
			if b == nil {
				t.Fatal("no node returned")
			}
			if _, ok := f.node(b.Id); ok || present(getPath(b.Id)) {
				t.Error("copy saved or its dir left behind")
			}
			if !lockFree(testUUID) {
				t.Error("source lock still held")
			}
		})
	}
}

// D.3: a source without a file is not restored
func TestCopyDataSourceWithoutFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.noOpen()
	n := Node{Id: testUUID}
	n.Acl.SetOwner(testUser.Uuid)
	f.add(n)
	b, err := copyNode(testUUID)
	if err != nil {
		t.Fatal(err)
	}
	if saved, _ := f.node(b.Id); saved.File.Path != dataFile(testUUID) {
		t.Errorf("copy file.path %q", saved.File.Path)
	}
}

// D.4: the source is a copy of X: X is locked and restored, not the source
func TestCopyDataLocksOwnerOfFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.realLocks()
	evicted(t, f, otherUUID) // X
	a := copyOf(testUUID, otherUUID)
	a.Acl.SetOwner(testUser.Uuid)
	f.add(withFile(a))
	f.restoreS3(otherUUID, "x data")
	restore := f.open
	f.open = func(p string) (*os.File, error) {
		if lockFree(otherUUID) {
			t.Error("X not locked during the restore")
		}
		if !lockFree(testUUID) {
			t.Error("the source (a copy) is locked")
		}
		return restore(p)
	}
	b, err := copyNode(testUUID)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.opened) != 1 || f.opened[0] != dataFile(otherUUID) {
		t.Errorf("restores %v", f.opened)
	}
	if saved, _ := f.node(b.Id); saved.File.Path != dataFile(otherUUID) || content(saved.File.Path) != "x data" {
		t.Errorf("copy file.path %q", saved.File.Path)
	}
	if !lockFree(otherUUID) {
		t.Error("X lock still held")
	}
}

// D.5: a hand-over between the unlocked read and the lock makes lockCopySource lock the new owner
func TestCopySourceOwnerChanges(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.noOpen()
	var locked []string
	lockNode = func(id string) error { locked = append(locked, id); return nil }
	unlockNode = func(id string) {}
	masterLayout(t, testUUID, "x")
	loads := 0
	loadNode = func(id string) (*Node, error) {
		loads++
		n := withFile(Node{Id: testUUID})
		if loads == 1 { // read before the lock: a copy of X; then A took the file over
			n.File.Path = dataFile(otherUUID)
		}
		return &n, nil
	}
	src, unlock, err := lockCopySource(copyUUID, testUUID)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if len(locked) != 2 || locked[0] != otherUUID || locked[1] != testUUID || src.File.Path != "" {
		t.Errorf("locked %v, file.path %q", locked, src.File.Path)
	}

	// an owner that keeps changing: 503 after copySourceAttempts locks
	locked = nil
	loads = 0
	loadNode = func(id string) (*Node, error) {
		loads++
		n := withFile(Node{Id: testUUID})
		if loads%2 == 1 {
			n.File.Path = dataFile(otherUUID)
		}
		return &n, nil
	}
	_, _, err = lockCopySource(copyUUID, testUUID)
	if !errors.Is(err, ErrSourceBusy) || len(locked) != copySourceAttempts {
		t.Errorf("err %v, locked %v", err, locked)
	}
}

// D.6: PUT /node/B copy_data=B (or a source whose file belongs to B) fails at once with ErrCopyOfSelf
func TestCopyDataOntoItself(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.realLocks()
	f.noOpen()
	b := f.add(Node{Id: copyUUID})
	f.add(copyOf(testUUID, copyUUID)) // A refers to B's data path
	for _, src := range []string{copyUUID, testUUID} {
		if err := locker.NodeLockMgr.LockNode(copyUUID); err != nil { // as the PUT controller does
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- b.Update(map[string]string{"copy_data": src}, file.FormFiles{}, true) }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrCopyOfSelf) {
				t.Errorf("copy_data=%s: %v is not ErrCopyOfSelf", src, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("copy_data=%s blocked", src)
		}
		locker.NodeLockMgr.UnlockNode(copyUUID)
	}
}

// D.7: parent_node with an evicted parent restores the parent before its index is checked
func TestSubsetRestoresEvictedParent(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.realLocks()
	a := withFile(Node{Id: testUUID, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}})
	a.Acl.SetOwner(testUser.Uuid)
	a.Indexes = Indexes{"record": &IdxInfo{Type: "record", TotalUnits: 1, Format: "array"}}
	f.add(a)
	os.MkdirAll(getPath(testUUID)+"/idx", 0755)
	f.restoreS3(testUUID, "parent")
	sub := filepath.Join(root, "subset")
	mustWrite(t, sub, "1\n")
	files := file.FormFiles{"subset_indices": file.FormFile{Name: "subset", Path: sub}}
	_, err := CreateNodeUpload(testUser, map[string]string{"parent_node": testUUID, "parent_index": "record"}, files)
	if len(f.opened) != 1 || f.opened[0] != dataFile(testUUID) {
		t.Errorf("restores %v", f.opened)
	}
	// the subset index itself is beyond this test (no temp dir); the parent index was found
	if err != nil {
		if strings.Contains(err.Error(), "Could not stat index file") {
			t.Errorf("parent index not restored before the check: %v", err)
		}
	}
	if !present(getPath(testUUID) + "/idx/record.idx") {
		t.Error("index link not restored")
	}
	if !lockFree(testUUID) {
		t.Error("parent lock still held")
	}

	// an unrestorable parent: 503, before the index check
	os.Remove(getPath(testUUID) + "/" + testUUID + ".data")
	os.Remove(getPath(testUUID) + "/idx/record.idx")
	os.RemoveAll(cacheDir(testUUID))
	f.open = nil
	_, err = CreateNodeUpload(testUser, map[string]string{"parent_node": testUUID, "parent_index": "record"}, files)
	if !errors.Is(err, ErrSourceDataUnavailable) {
		t.Errorf("subset of an unrestorable parent: %v", err)
	}
}

// external keep_file paths and owners that are gone
func TestCopySourceExternalAndMissingOwner(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.fakeLoad()
	f.noOpen()
	var locked []string
	lockNode = func(id string) error { locked = append(locked, id); return nil }
	ext := filepath.Join(root, "local", "reads.fq")
	a := withFile(Node{Id: testUUID})
	a.File.Path = ext // keep_file: missing or not, nothing is restored
	f.add(a)
	if _, unlock, err := lockCopySource(copyUUID, testUUID); err != nil {
		t.Errorf("external path: %v", err)
	} else {
		unlock()
	}
	if len(locked) != 1 || locked[0] != testUUID {
		t.Errorf("locked %v", locked)
	}
	// file.path into the dir of a deleted node: fine while the file is there, 503 when not
	f.add(withFile(copyOf(copy2UUID, otherUUID)))
	if _, _, err := lockCopySource(copyUUID, copy2UUID); !errors.Is(err, ErrSourceDataUnavailable) {
		t.Errorf("missing owner, missing file: %v", err)
	}
	mustWrite(t, dataFile(otherUUID), "left over")
	if _, unlock, err := lockCopySource(copyUUID, copy2UUID); err != nil {
		t.Errorf("missing owner, file present: %v", err)
	} else {
		unlock()
	}
	// a source that does not exist
	if _, _, err := lockCopySource(copyUUID, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("missing source: %v", err)
	}
	if _, err := copyNode("00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("missing source via CreateNodeUpload: %v", err)
	}
}

func TestDataOwner(t *testing.T) {
	for path, want := range map[string]string{
		"": testUUID,
		"/d/60/90/b0/" + otherUUID + "/" + otherUUID + ".data": otherUUID,
		"rel/" + otherUUID + "/" + otherUUID + ".data":         otherUUID,
		"/d/" + copyUUID + "/" + otherUUID + ".data":           testUUID, // dir and file differ: external
		"/var/tmp/reads.fq": testUUID,
	} {
		n := &Node{Id: testUUID}
		n.File.Path = path
		if got, ext := dataOwner(n); got != want || ext != (path != "" && want == testUUID) {
			t.Errorf("dataOwner(%q) = %s, %v", path, got, ext)
		}
	}
}

// D.10: the node lock is released when Delete aborts and when it succeeds; also by ExpireNodeFiles
func TestDeleteReleasesNodeLock(t *testing.T) {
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

	for _, c := range []string{"delete aborts", "delete succeeds", "expire files"} {
		t.Run(c, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			f := newFakeDB(t)
			f.fakeLoad()
			f.realLocks()
			f.noOpen()
			a := f.add(withFile(Node{Id: testUUID, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}}))
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			if c != "delete succeeds" {
				f.add(copyOf(copyUUID, testUUID)) // with the data file missing: Delete aborts, deleteFiles frees nothing
			}
			inQuery := make(chan bool, 1)
			release := make(chan bool)
			var once, closed sync.Once
			unblock := func() { closed.Do(func() { close(release) }) }
			defer unblock()
			f.findHook = func() { once.Do(func() { inQuery <- true; <-release }) }
			result := make(chan error, 1)
			go func() {
				var err error
				if c == "expire files" {
					_, err = a.ExpireNodeFiles()
				} else {
					_, err = a.Delete()
				}
				result <- err
			}()
			await(t, inQuery, "the file.path query")
			waiter := make(chan error, 1)
			go func() { waiter <- locker.NodeLockMgr.LockNode(testUUID) }()
			time.Sleep(50 * time.Millisecond)
			unblock()
			var err error
			select {
			case err = <-result:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s stalled", c)
			}
			switch c {
			case "delete aborts":
				if !errors.Is(err, ErrDataFileMissing) {
					t.Errorf("Delete: %v", err)
				}
			default:
				if err != nil {
					t.Errorf("%s: %v", c, err)
				}
			}
			select {
			case lerr := <-waiter:
				if lerr != nil {
					t.Fatal(lerr)
				}
			case <-time.After(time.Second):
				t.Fatal("waiter did not get the node lock within 1s")
			}
			_, lerr := loadNode(testUUID)
			if (c == "delete succeeds") != (lerr != nil) {
				t.Errorf("waiter load after %s: %v", c, lerr)
			}
			locker.NodeLockMgr.UnlockNode(testUUID)
		})
	}
}

// D.11: concurrent copy_data=A and DELETE A
func TestCopyDataDeleteRace(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)

	t.Run("copy first", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		os.RemoveAll(conf.PATH_CACHE)
		f := newFakeDB(t)
		f.fakeLoad()
		f.realLocks()
		a := evicted(t, f, testUUID)
		f.restoreS3(testUUID, "A bytes")
		restore := f.open
		inOpen := make(chan bool, 1)
		release := make(chan bool)
		var closed sync.Once
		unblock := func() { closed.Do(func() { close(release) }) }
		defer unblock()
		f.open = func(p string) (*os.File, error) {
			inOpen <- true
			<-release
			return restore(p)
		}
		type res struct {
			n   *Node
			err error
		}
		copied := make(chan res, 1)
		go func() { n, err := copyNode(testUUID); copied <- res{n, err} }()
		await(t, inOpen, "the restore of A")
		deleted := make(chan error, 1)
		go func() { _, err := a.Delete(); deleted <- err }()
		select {
		case err := <-deleted:
			t.Fatalf("Delete did not wait for the copy: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		unblock()
		var r res
		select {
		case r = <-copied:
		case <-time.After(5 * time.Second):
			t.Fatal("copy stalled")
		}
		if r.err != nil {
			t.Fatalf("copy: %v", r.err)
		}
		select {
		case err := <-deleted:
			if err != nil {
				t.Fatalf("Delete: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Delete stalled")
		}
		b, ok := f.node(r.n.Id)
		if !ok || b.File.Path != "" {
			t.Fatalf("copy after the delete: saved=%v file.path %q", ok, b.File.Path)
		}
		if got := content(dataFile(b.Id)); got != "A bytes" {
			t.Errorf("copy data %q", got)
		}
		if _, ok := f.node(testUUID); ok {
			t.Error("A not deleted")
		}
	})

	t.Run("delete first", func(t *testing.T) {
		os.RemoveAll(conf.PATH_DATA)
		os.RemoveAll(conf.PATH_CACHE)
		f := newFakeDB(t)
		f.fakeLoad()
		f.realLocks()
		f.noOpen()
		n := Node{Id: testUUID}
		n.Acl.SetOwner(testUser.Uuid)
		a := f.add(withFile(n))
		masterLayout(t, testUUID, "A bytes")
		inQuery := make(chan bool, 1)
		release := make(chan bool)
		var once, closed sync.Once
		unblock := func() { closed.Do(func() { close(release) }) }
		defer unblock()
		f.findHook = func() { once.Do(func() { inQuery <- true; <-release }) }
		deleted := make(chan error, 1)
		go func() { _, err := a.Delete(); deleted <- err }()
		await(t, inQuery, "the file.path query of Delete")
		type res struct {
			n   *Node
			err error
		}
		copied := make(chan res, 1)
		go func() { n, err := copyNode(testUUID); copied <- res{n, err} }()
		select {
		case r := <-copied:
			t.Fatalf("copy did not wait for the delete: %v", r.err)
		case <-time.After(100 * time.Millisecond):
		}
		unblock()
		select {
		case err := <-deleted:
			if err != nil {
				t.Fatalf("Delete: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Delete stalled")
		}
		var r res
		select {
		case r = <-copied:
		case <-time.After(5 * time.Second):
			t.Fatal("copy stalled after the delete")
		}
		if !errors.Is(r.err, ErrSourceNotFound) {
			t.Fatalf("copy error %v is not ErrSourceNotFound", r.err)
		}
		if r.n != nil {
			if _, ok := f.node(r.n.Id); ok || present(getPath(r.n.Id)) {
				t.Error("dangling copy created")
			}
		}
	})
}
