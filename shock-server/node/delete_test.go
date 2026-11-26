package node

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"gopkg.in/mgo.v2"
	"gopkg.in/mgo.v2/bson"
)

const copy2UUID = "8f6e2d3b-1c20-4d4e-8f90-23456789abcd"

// fakeDB stands in for MongoDB, FMOpen and the copy-node locks in the Delete / deleteFiles tests
type fakeDB struct {
	mu       sync.Mutex // the race tests use the fake from several goroutines
	t        *testing.T
	nodes    map[string]Node // what is "in MongoDB"
	order    []string        // insertion order: queries return nodes in it (findCopies then sorts by created_on)
	findErr  error           // returned by the copies (file.path) query
	saveHook func(n *Node) error
	lockErr  map[string]error
	opened   []string
	open     func(path string) (*os.File, error)
	saves    []string
	deleted  []string
	delErr   error  // returned once by the node delete
	findHook func() // runs before every copies query (outside the fake's mutex)
}

func newFakeDB(t *testing.T) *fakeDB {
	f := &fakeDB{t: t, nodes: map[string]Node{}, lockErr: map[string]error{}}
	saved := []interface{}{findNodes, deleteNodes, saveNode, openData, lockNode, unlockNode, loadNode, tryLockNode, copySourceLockWait, findCopyNodes, findVirtualRefs}
	t.Cleanup(func() {
		findCopyNodes = saved[9].(func(string) (Nodes, error))
		findVirtualRefs = saved[10].(func(string) (bool, error))
		findNodes = saved[0].(func(bson.M, *Nodes, string, map[string]int) (int, error))
		deleteNodes = saved[1].(func(bson.M) error)
		saveNode = saved[2].(func(*Node) error)
		openData = saved[3].(func(string) (*os.File, error))
		lockNode = saved[4].(func(string) error)
		unlockNode = saved[5].(func(string))
		loadNode = saved[6].(func(string) (*Node, error))
		tryLockNode = saved[7].(func(string) bool)
		copySourceLockWait = saved[8].(time.Duration)
	})
	findVirtualRefs = func(id string) (bool, error) { return false, nil }
	findNodes = func(q bson.M, results *Nodes, order string, options map[string]int) (int, error) {
		if idq, ok := q["id"].(bson.M); ok {
			if ids, ok := idq["$in"].([]string); ok { // the parts of a virtual node, in creation order
				f.mu.Lock()
				defer f.mu.Unlock()
				seen := map[string]bool{}
				for _, id := range f.order {
					if n, ok := f.nodes[id]; ok && contains(ids, id) && !seen[id] {
						seen[id] = true
						c := n
						*results = append(*results, &c)
					}
				}
				return len(*results), nil
			}
		}
		t.Fatalf("unexpected query %v", q)
		return 0, nil
	}
	// the copies query (findCopiesQuery): dataFileRefQuery as the server applies it, results in the
	// fake's insertion order (findCopies sorts them by created_on)
	findCopyNodes = func(self string) (Nodes, error) {
		if f.findHook != nil {
			f.findHook()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.findErr != nil {
			return nil, f.findErr
		}
		q := dataFileRefQuery(self)
		fp := q["file.path"].(bson.M)
		rx := regexp.MustCompile(fp["$regex"].(string))
		var results Nodes
		for _, id := range f.order {
			n, ok := f.nodes[id]
			if ok && id != q["id"].(bson.M)["$ne"] && n.File.Path > fp["$gt"].(string) && rx.MatchString(n.File.Path) {
				c := n
				results = append(results, &c)
			}
		}
		return results, nil
	}
	deleteNodes = func(q bson.M) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := f.delErr; err != nil {
			f.delErr = nil
			return err
		}
		id := q["id"].(string)
		f.deleted = append(f.deleted, id)
		delete(f.nodes, id)
		return nil
	}
	saveNode = func(n *Node) error {
		if f.saveHook != nil {
			if err := f.saveHook(n); err != nil {
				return err
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.saves = append(f.saves, n.Id+"="+n.File.Path)
		if _, ok := f.nodes[n.Id]; !ok {
			f.order = append(f.order, n.Id)
		}
		f.nodes[n.Id] = *n
		return nil
	}
	openData = func(p string) (*os.File, error) {
		f.mu.Lock()
		f.opened = append(f.opened, p)
		f.mu.Unlock()
		if f.open == nil {
			return nil, errors.New("(FMOpen) returned: (FMOpen) Object not found in any location [anls3_mgrast,]")
		}
		return f.open(p)
	}
	lockNode = func(id string) error { return f.lockErr[id] }
	unlockNode = func(id string) {}
	tryLockNode = func(id string) bool { return f.lockErr[id] == nil }
	f.fakeLoad() // the hand-over reloads the copies
	return f
}

// realOpen makes restores (and the tests) go through the real FMOpen, loading nodes from the fake DB
func (f *fakeDB) realOpen() {
	conf.TransitMap = map[string]bool{}
	f.fakeLoad()
	f.open = FMOpen
}

// fakeLoad makes loadNode read the fake DB
func (f *fakeDB) fakeLoad() {
	loadNode = func(id string) (*Node, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n, ok := f.nodes[id]
		if !ok {
			return nil, mgo.ErrNotFound
		}
		return &n, nil
	}
}

// node returns the node id from the fake DB
func (f *fakeDB) node(id string) (Node, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[id]
	return n, ok
}

func (f *fakeDB) add(n Node) *Node {
	f.nodes[n.Id] = n
	f.order = append(f.order, n.Id)
	if err := os.MkdirAll(getPath(n.Id), 0755); err != nil { // every node has its data node dir
		f.t.Fatal(err)
	}
	c := n
	return &c
}

func dataFile(id string) string  { return getPath(id) + "/" + id + ".data" }
func cacheFile(id string) string { d, _ := cache.NodeDir(id); return filepath.Join(d, id+".data") }
func cacheDir(id string) string  { d, _ := cache.NodeDir(id); return d }

func mustWrite(t *testing.T, p string, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := ioutil.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func mustLink(t *testing.T, target string, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// s3Layout: real data file in the cache node dir, absolute symlink in the data node dir, .bson sidecar
func s3Layout(t *testing.T, id string, body string) {
	mustWrite(t, cacheFile(id), body)
	mustWrite(t, filepath.Join(cacheDir(id), "idx", "record.idx"), "idx")
	mustLink(t, cacheFile(id), dataFile(id))
	mustWrite(t, getPath(id)+"/"+id+".bson", "bson")
}

// masterLayout: real data file in the data node dir
func masterLayout(t *testing.T, id string, body string) {
	mustWrite(t, dataFile(id), body)
	mustWrite(t, getPath(id)+"/"+id+".bson", "bson")
}

func present(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func content(p string) string {
	b, err := ioutil.ReadFile(p)
	if err != nil {
		return "ERR:" + err.Error()
	}
	return string(b)
}

func linkTarget(p string) string {
	s, err := os.Readlink(p)
	if err != nil {
		return "not a link"
	}
	return s
}

// copyOf returns a copy node of src the way copy_data creates it (file.path = src's data file)
func copyOf(id string, src string) Node {
	n := Node{Id: id}
	n.File.Path = dataFile(src)
	return n
}

// withFile gives n a file (size and md5) as an upload or import would
func withFile(n Node) Node {
	n.File.Size = 8
	n.File.Checksum = map[string]string{"md5": "0123456789abcdef0123456789abcdef"}
	return n
}

// noOpen makes any download attempt fail the test
func (f *fakeDB) noOpen() {
	f.open = func(p string) (*os.File, error) {
		f.t.Errorf("unexpected download of %s", p)
		return nil, errors.New("unexpected download")
	}
}

// Delete never downloads: copies of a node with a file whose data file is missing (or a dangling
// symlink) make it refuse with ErrDataFileMissing and change nothing
func TestDeleteMissingDataFileRefused(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, dangling := range []bool{false, true} {
		t.Run(fmt.Sprintf("dangling=%v", dangling), func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			f.noOpen()
			a := f.add(withFile(Node{Id: testUUID}))
			f.add(withFile(copyOf(copyUUID, testUUID)))
			f.add(withFile(copyOf(copy2UUID, testUUID)))
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			if dangling { // the cache copy is gone, the data symlink still points at it
				mustLink(t, cacheFile(testUUID), dataFile(testUUID))
				os.MkdirAll(filepath.Join(cacheDir(testUUID), "idx"), 0755)
			}
			deleted, err := a.Delete()
			if deleted {
				t.Fatal("deleted")
			}
			if !errors.Is(err, ErrDataFileMissing) {
				t.Fatalf("Delete error %v is not ErrDataFileMissing", err)
			}
			wantErr(t, "Delete", err, "node "+testUUID+" not deleted: data file "+dataFile(testUUID)+" missing (evicted?), used by 2 node(s) ["+copyUUID+","+copy2UUID+"]; read it once (GET ?download) and retry")
			if len(f.opened) != 0 {
				t.Errorf("download attempts %v", f.opened)
			}
			if _, ok := f.nodes[testUUID]; !ok || len(f.deleted) != 0 || len(f.saves) != 0 {
				t.Errorf("deleted %v saves %v", f.deleted, f.saves)
			}
			if !present(getPath(testUUID)+"/"+testUUID+".bson") || present(dataFile(copyUUID)) {
				t.Error("data dirs touched")
			}
			if dangling && linkTarget(dataFile(testUUID)) != cacheFile(testUUID) {
				t.Error("dangling symlink touched")
			}
			if dangling && !present(cacheDir(testUUID)) {
				t.Error("cache dir removed")
			}
			if present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
				t.Error("pinned")
			}
		})
	}
}

// a node without a file and without a data file is deleted as before; the copies are not touched
func TestDeleteNoFileNoHandOver(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.noOpen()
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
	deleted, err := a.Delete()
	if err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	if len(f.opened)+len(f.saves) != 0 {
		t.Errorf("opened %v saves %v", f.opened, f.saves)
	}
	if _, ok := f.nodes[testUUID]; ok || present(getPath(testUUID)) {
		t.Error("node not deleted")
	}
	if f.nodes[copyUUID].File.Path != dataFile(testUUID) || present(dataFile(copyUUID)) {
		t.Error("copy changed")
	}
}

func TestDeleteCacheDirOnlyIfOwn(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	cases := []struct {
		name   string
		layout func()
		keep   bool
	}{
		{"data symlink into cache", func() { s3Layout(t, testUUID, "x") }, false},
		{"regular file, cache dir without .data", func() {
			masterLayout(t, testUUID, "x")
			os.MkdirAll(filepath.Join(cacheDir(testUUID), "idx"), 0755)
		}, false},
		{"regular file, cache dir with .data", func() {
			masterLayout(t, testUUID, "x")
			mustWrite(t, cacheFile(testUUID), "other copy")
		}, true},
		{"data file missing, cache dir with .data", func() {
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			mustWrite(t, cacheFile(testUUID), "other copy")
		}, true},
		{"data symlink elsewhere, cache dir with .data", func() {
			mustWrite(t, filepath.Join(root, "elsewhere"), "x")
			mustLink(t, filepath.Join(root, "elsewhere"), dataFile(testUUID))
			mustWrite(t, cacheFile(testUUID), "other copy")
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			a := f.add(Node{Id: testUUID})
			c.layout()
			if deleted, err := a.Delete(); err != nil || !deleted {
				t.Fatalf("Delete = %v, %v", deleted, err)
			}
			if present(getPath(testUUID)) {
				t.Error("data dir not removed")
			}
			if present(cacheDir(testUUID)) != c.keep {
				t.Errorf("cache dir present=%v, want %v", present(cacheDir(testUUID)), c.keep)
			}
			if c.keep && content(cacheFile(testUUID)) != "other copy" {
				t.Error("cache data changed")
			}
		})
	}
}

func TestDeleteSaveFailureUndone(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, failing := range []string{copyUUID, copy2UUID} {
		t.Run("fail "+failing[:8], func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			a := f.add(Node{Id: testUUID})
			f.add(withFile(copyOf(copyUUID, testUUID)))
			f.add(withFile(copyOf(copy2UUID, testUUID)))
			s3Layout(t, testUUID, "x")
			os.MkdirAll(getPath(copyUUID), 0755)
			calls := 0
			f.saveHook = func(n *Node) error {
				calls++
				if n.Id == failing && calls <= 2 { // only the hand-over save fails, not the undo
					return errors.New("no reachable servers")
				}
				return nil
			}
			deleted, err := a.Delete()
			if deleted {
				t.Fatal("deleted")
			}
			wantErr(t, "Delete", err, "cannot save copy node "+failing)
			wantErr(t, "Delete", err, "the hand-over was undone")
			if linkTarget(dataFile(testUUID)) != cacheFile(testUUID) {
				t.Errorf("data symlink not moved back: %s", linkTarget(dataFile(testUUID)))
			}
			if present(dataFile(copyUUID)) {
				t.Error("copy still has the data file")
			}
			for _, id := range []string{copyUUID, copy2UUID} {
				if f.nodes[id].File.Path != dataFile(testUUID) {
					t.Errorf("%s file.path %q", id, f.nodes[id].File.Path)
				}
			}
			if _, ok := f.nodes[testUUID]; !ok || len(f.deleted) != 0 {
				t.Error("node deleted")
			}
			if present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
				t.Error("pin left behind")
			}
			if content(cacheFile(testUUID)) != "x" {
				t.Error("cache data changed")
			}
		})
	}
}

func TestDeleteSaveFailureMoveBackFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(withFile(Node{Id: testUUID}))
	f.add(withFile(copyOf(copyUUID, testUUID)))
	f.add(withFile(copyOf(copy2UUID, testUUID)))
	s3Layout(t, testUUID, "x")
	os.MkdirAll(getPath(copyUUID), 0755)
	f.saveHook = func(n *Node) error {
		if n.Id == copy2UUID {
			os.Chmod(getPath(testUUID), 0555) // the data file cannot be moved back
			return errors.New("no reachable servers")
		}
		return nil
	}
	defer os.Chmod(getPath(testUUID), 0755)
	_, err := a.Delete()
	wantErr(t, "Delete", err, "the copy nodes were restored but the data file could not be moved back")
	os.Chmod(getPath(testUUID), 0755)
	// the copies point at the old path again; the file (symlink) stays with the first copy; the pin stays
	for _, id := range []string{copyUUID, copy2UUID} {
		if f.nodes[id].File.Path != dataFile(testUUID) {
			t.Errorf("%s file.path %q", id, f.nodes[id].File.Path)
		}
	}
	if linkTarget(dataFile(copyUUID)) != cacheFile(testUUID) || content(cacheFile(testUUID)) != "x" {
		t.Errorf("first copy: %s", linkTarget(dataFile(copyUUID)))
	}
	if !present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
		t.Error("pin removed while the moved symlink uses the cache dir")
	}
	if _, ok := f.nodes[testUUID]; !ok {
		t.Error("node deleted")
	}
	// a retried Delete finds the copies and the data file missing, and changes nothing
	f.noOpen()
	f.saveHook = nil
	f.saves = nil
	deleted, err := a.Delete()
	if deleted {
		t.Fatal("deleted")
	}
	if !errors.Is(err, ErrDataFileMissing) {
		t.Errorf("Delete retry: %v is not ErrDataFileMissing", err)
	}
	if len(f.saves)+len(f.deleted) != 0 || content(cacheFile(testUUID)) != "x" {
		t.Errorf("retry changed something: saves %v deleted %v", f.saves, f.deleted)
	}
}

// review 3, finding 2: when restoring copies[0] fails the file must stay with it (not move back)
func TestDeleteUndoRestoreFailsKeepsFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(withFile(Node{Id: testUUID}))
	f.add(withFile(copyOf(copyUUID, testUUID)))
	f.add(withFile(copyOf(copy2UUID, testUUID)))
	s3Layout(t, testUUID, "x")
	os.MkdirAll(getPath(copyUUID), 0755)
	f.saveHook = func(n *Node) error {
		if n.Id == copy2UUID || n.File.Path == dataFile(testUUID) { // the hand-over of copy2 and every restore fail
			return errors.New("no reachable servers")
		}
		return nil
	}
	_, err := a.Delete()
	wantErr(t, "Delete", err, "copy node "+copyUUID+" could not be restored")
	wantErr(t, "Delete", err, "the data file stays at "+dataFile(copyUUID)+" and the cache dir of "+testUUID+" stays pinned")
	// copies[0] still says "" and still has its data file
	if f.nodes[copyUUID].File.Path != "" || linkTarget(dataFile(copyUUID)) != cacheFile(testUUID) || content(dataFile(copyUUID)) != "x" {
		t.Errorf("first copy: %q %s", f.nodes[copyUUID].File.Path, linkTarget(dataFile(copyUUID)))
	}
	if f.nodes[copy2UUID].File.Path != dataFile(testUUID) || present(dataFile(testUUID)) {
		t.Errorf("second copy %q / data file of A present=%v", f.nodes[copy2UUID].File.Path, present(dataFile(testUUID)))
	}
	if !present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
		t.Error("pin removed")
	}
	// the next Delete finds copy2 only and the data file missing, and aborts
	f.noOpen()
	f.saveHook = nil
	f.saves = nil
	deleted, err := a.Delete()
	if deleted {
		t.Fatal("deleted while a copy points at the missing data file")
	}
	wantErr(t, "Delete retry", err, "used by 1 node(s) ["+copy2UUID+"]")
	if len(f.saves)+len(f.deleted) != 0 || content(dataFile(copyUUID)) != "x" || f.nodes[copyUUID].File.Path != "" {
		t.Errorf("retry changed something: saves %v deleted %v", f.saves, f.deleted)
	}
}

// review 3, finding 1: the hand-over worked, the node delete failed; A lives on with a pinned cache dir
func TestDeleteDBFailureAfterHandOver(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	s3Layout(t, testUUID, "c0 data")
	os.MkdirAll(getPath(copyUUID), 0755)
	f.delErr = errors.New("no reachable servers")
	deleted, err := a.Delete()
	if deleted {
		t.Fatal("deleted")
	}
	wantErr(t, "Delete", err, "no reachable servers")
	if _, ok := f.nodes[testUUID]; !ok || present(dataFile(testUUID)) || !cache.IsPinned(testUUID) {
		t.Fatal("setup: expected A alive, data file handed over, cache dir pinned")
	}
	// a GET of A must not download into the pinned dir (it would truncate the copy's file in place)
	f.realOpen()
	fh, err := FMOpen(dataFile(testUUID))
	if fh != nil {
		fh.Close()
		t.Error("file handle returned")
	}
	wantErr(t, "FMOpen", err, "is pinned")
	fh, err = GetFileHandle(getPath(testUUID) + "/" + testUUID + ".subset.idx")
	if fh != nil {
		fh.Close()
		t.Error("file handle returned")
	}
	wantErr(t, "GetFileHandle", err, "is pinned")
	if content(dataFile(copyUUID)) != "c0 data" || conf.TransitMap[testUUID] {
		t.Errorf("copy data %q, transit %v", content(dataFile(copyUUID)), conf.TransitMap)
	}
	// a retried Delete finds no copies any more, deletes A and keeps the pinned cache dir
	deleted, err = a.Delete()
	if err != nil || !deleted {
		t.Fatalf("Delete retry = %v, %v", deleted, err)
	}
	if len(f.opened) != 0 { // no restore attempt
		t.Errorf("opened %v", f.opened)
	}
	if content(dataFile(copyUUID)) != "c0 data" || !cache.IsPinned(testUUID) {
		t.Error("copy data or pin lost")
	}
}

// review 3, finding 1: a marker that was there before the hand-over is never removed by its undo
func TestDeleteUndoKeepsEarlierPin(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	s3Layout(t, testUUID, "x")
	os.MkdirAll(getPath(copyUUID), 0755)
	marker := filepath.Join(cacheDir(testUUID), testUUID+".pinned")
	mustWrite(t, marker, "/earlier/referrer.data\n")
	f.saveHook = func(n *Node) error {
		if n.File.Path == "" {
			return errors.New("no reachable servers")
		}
		return nil
	}
	_, err := a.Delete()
	wantErr(t, "Delete", err, "the hand-over was undone")
	if linkTarget(dataFile(testUUID)) != cacheFile(testUUID) {
		t.Error("data file not moved back")
	}
	if got := content(marker); got != "/earlier/referrer.data\n"+dataFile(copyUUID)+"\n" {
		t.Errorf("earlier pin removed or changed: %q", got)
	}
}

// review 3, minor: a failed CopyFile fallback leaves no partial file at the first copy
func TestDeleteCopyFallbackFailureCleansUp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	os.MkdirAll(getPath(copyUUID), 0755)
	// the "data file" is a directory: CopyFile creates the target, then the read fails
	os.MkdirAll(dataFile(testUUID), 0755)
	os.Chmod(getPath(testUUID), 0555) // the rename fails
	defer os.Chmod(getPath(testUUID), 0755)
	_, err := a.Delete()
	wantErr(t, "Delete", err, "could not be copied elsewhere")
	if present(dataFile(copyUUID)) {
		t.Error("partial copy left behind")
	}
	if len(f.saves)+len(f.deleted) != 0 {
		t.Errorf("saves %v deleted %v", f.saves, f.deleted)
	}
}

// review 3, finding 3: ExpireNodeFiles holds the node lock; deleteFiles must not lock it again
func TestExpireNodeFilesNoSelfDeadlock(t *testing.T) {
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
	a := f.add(Node{Id: testUUID, Locations: []Location{{ID: "anls3_mgrast", Stored: true}}})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	masterLayout(t, testUUID, "x")
	os.MkdirAll(getPath(copyUUID), 0755)
	type result struct {
		deleted bool
		err     error
	}
	done := make(chan result, 1)
	go func() { d, err := a.ExpireNodeFiles(); done <- result{d, err} }()
	select {
	case r := <-done:
		if r.err != nil || !r.deleted {
			t.Fatalf("ExpireNodeFiles = %v, %v", r.deleted, r.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("ExpireNodeFiles blocked on its own node lock")
	}
	if content(dataFile(copyUUID)) != "x" || f.nodes[copyUUID].File.Path != "" {
		t.Errorf("data file not handed over: saves %v", f.saves)
	}
	if !locker.NodeLockMgr.TryLockNode(testUUID) {
		t.Error("node lock still held")
	}
	locker.NodeLockMgr.UnlockNode(testUUID)
}

func TestDeletePinAfterCopyLock(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	f.add(withFile(copyOf(copy2UUID, testUUID)))
	s3Layout(t, testUUID, "x")
	f.lockErr[copy2UUID] = errors.New("Timeout!! Waited 30 mins on lock")
	_, err := a.Delete()
	wantErr(t, "Delete", err, "could not be locked during data file copy")
	if present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
		t.Error("pinned although the copy node could not be locked")
	}
	if linkTarget(dataFile(testUUID)) != cacheFile(testUUID) || present(dataFile(copyUUID)) || len(f.saves) != 0 {
		t.Error("data file moved or copies saved")
	}
	if _, ok := f.nodes[testUUID]; !ok {
		t.Error("node deleted")
	}
}

func TestDeleteRefQueryTimeout(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	s3Layout(t, testUUID, "x")
	f.findErr = errors.New("read tcp 127.0.0.1:41234->127.0.0.1:27017: i/o timeout")
	deleted, err := a.Delete()
	if deleted {
		t.Fatal("deleted")
	}
	wantErr(t, "Delete", err, "(Node->Delete) cannot check which nodes use the data file of "+testUUID+" (file.path query): read tcp")
	wantErr(t, "Delete", err, "i/o timeout; nothing was changed")
	if len(f.opened)+len(f.saves)+len(f.deleted) != 0 {
		t.Errorf("opened %v saves %v deleted %v", f.opened, f.saves, f.deleted)
	}
	if linkTarget(dataFile(testUUID)) != cacheFile(testUUID) || !present(cacheFile(testUUID)) || present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
		t.Error("files changed")
	}
	// deleteFiles reports it the same way
	err = a.deleteFiles()
	wantErr(t, "deleteFiles", err, "(Node->DeleteFiles) cannot check which nodes use the data file")
}

func TestDeleteFilesSkipsOwnCacheSymlink(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, c := range []string{"symlink", "dangling", "missing"} {
		t.Run(c, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			f.noOpen()
			a := f.add(withFile(Node{Id: testUUID}))
			f.add(copyOf(copyUUID, testUUID))
			switch c {
			case "symlink":
				s3Layout(t, testUUID, "x")
			case "dangling":
				s3Layout(t, testUUID, "x")
				os.Remove(cacheFile(testUUID))
			case "missing":
				os.MkdirAll(getPath(testUUID), 0755)
			}
			if err := a.deleteFiles(); err != nil {
				t.Fatal(err)
			}
			if c != "missing" && linkTarget(dataFile(testUUID)) != cacheFile(testUUID) {
				t.Errorf("data symlink moved: %s", linkTarget(dataFile(testUUID)))
			}
			if present(dataFile(copyUUID)) || len(f.saves) != 0 {
				t.Errorf("taken over: saves %v", f.saves)
			}
			if present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
				t.Error("pinned")
			}
			if len(f.opened) != 0 {
				t.Errorf("download attempts %v", f.opened)
			}
		})
	}
}

func TestDeleteFilesTakeoverMissingFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(withFile(copyOf(copyUUID, testUUID)))
	masterLayout(t, testUUID, "x")
	os.MkdirAll(getPath(copyUUID), 0755)
	if err := a.deleteFiles(); err != nil {
		t.Fatal(err)
	}
	if content(dataFile(copyUUID)) != "x" || present(dataFile(testUUID)) || f.nodes[copyUUID].File.Path != "" {
		t.Errorf("regular data file not handed over: saves %v", f.saves)
	}
	if _, ok := f.nodes[testUUID]; !ok {
		t.Error("deleteFiles deleted the node")
	}

	// missing data file: nothing to free, no download, nothing changed
	os.RemoveAll(conf.PATH_DATA)
	f = newFakeDB(t)
	f.noOpen()
	a = f.add(withFile(Node{Id: testUUID}))
	f.add(withFile(copyOf(copyUUID, testUUID)))
	os.MkdirAll(getPath(testUUID), 0755)
	if err := a.deleteFiles(); err != nil {
		t.Errorf("deleteFiles with a missing data file: %v", err)
	}
	if len(f.saves)+len(f.opened) != 0 || f.nodes[copyUUID].File.Path != dataFile(testUUID) {
		t.Error("copy changed")
	}
}

func TestFMOpenMissingNode(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	newFakeDB(t)
	loadNode = func(id string) (*Node, error) { return nil, mgo.ErrNotFound }
	masterLayout(t, testUUID, "x") // even a file on disk is not opened for a node that is gone
	f, err := FMOpen(dataFile(testUUID))
	if f != nil {
		f.Close()
		t.Error("file handle returned")
	}
	wantErr(t, "FMOpen", err, "(FMOpen) cannot load node "+testUUID+" for "+dataFile(testUUID)+": not found")

	f, err = GetFileHandle(getPath(testUUID) + "/" + testUUID + ".subset.idx")
	if f != nil {
		t.Error("file handle returned")
	}
	wantErr(t, "GetFileHandle", err, "(GetFileHandle) cannot load node "+testUUID)
}

func TestS3ImportNoMD5(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0755)
	// shockS3 "succeeds" without writing anything
	mustWrite(t, filepath.Join(bin, "shockS3"), "#!/bin/sh\nexit 0\n")
	os.Chmod(filepath.Join(bin, "shockS3"), 0755)
	oldPath := os.Getenv("PATH")
	defer os.Setenv("PATH", oldPath)
	os.Setenv("PATH", bin+":"+oldPath)
	loc := &conf.LocationConfig{ID: "anls3_mgrast", Type: "S3", Bucket: "b"}
	n := &Node{Id: testUUID}

	// md5sum of a missing file prints nothing
	err, sum := S3Import(testUUID, n, loc, dataFile(testUUID))
	wantErr(t, "S3Import missing file", err, "(S3Import) no md5 sum for "+testUUID)
	if sum != "" {
		t.Errorf("md5 %q", sum)
	}
	// short md5sum output
	mustWrite(t, filepath.Join(bin, "md5sum"), "#!/bin/sh\necho abc\n")
	os.Chmod(filepath.Join(bin, "md5sum"), 0755)
	err, _ = S3Import(testUUID, n, loc, dataFile(testUUID))
	wantErr(t, "S3Import short output", err, "no md5 sum")
	// a real sum is still returned
	os.Remove(filepath.Join(bin, "md5sum"))
	masterLayout(t, testUUID, "x")
	err, sum = S3Import(testUUID, n, loc, dataFile(testUUID))
	if err != nil || sum != "9dd4e461268c8034f5c8564e155c67a6" {
		t.Errorf("S3Import = %v, %q", err, sum)
	}
	if present(conf.PATH_CACHE + "/" + testUUID + ".s3.import") {
		t.Error("lock file left behind")
	}
}

// review 3, finding 5: the lock-file branch waited on the wrong variable and returned success without an md5
func TestS3ImportWaitsForLockFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	oldInterval, oldWaits := s3ImportLockInterval, s3ImportLockWaits
	defer func() { s3ImportLockInterval, s3ImportLockWaits = oldInterval, oldWaits }()
	s3ImportLockInterval, s3ImportLockWaits = 20*time.Millisecond, 5
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0755)
	mustWrite(t, filepath.Join(bin, "shockS3"), "#!/bin/sh\necho must not run >&2\nexit 1\n")
	os.Chmod(filepath.Join(bin, "shockS3"), 0755)
	oldPath := os.Getenv("PATH")
	defer os.Setenv("PATH", oldPath)
	os.Setenv("PATH", bin+":"+oldPath)
	loc := &conf.LocationConfig{ID: "anls3_mgrast", Type: "S3", Bucket: "b"}
	n := &Node{Id: testUUID}
	lock := conf.PATH_CACHE + "/" + testUUID + ".s3.import"

	// the lock never goes away: an error after the waits, not (nil, "")
	mustWrite(t, lock, "")
	start := time.Now()
	err, sum := S3Import(testUUID, n, loc, dataFile(testUUID))
	wantErr(t, "S3Import stuck lock", err, "another import holds "+lock)
	if sum != "" || time.Since(start) > 5*time.Second {
		t.Errorf("md5 %q after %v", sum, time.Since(start))
	}

	// the other import finishes: what it left is md5-checked (FMOpen compares it with the node's md5)
	masterLayout(t, testUUID, "x")
	go func() { time.Sleep(50 * time.Millisecond); os.Remove(lock) }()
	err, sum = S3Import(testUUID, n, loc, dataFile(testUUID))
	if err != nil || sum != "9dd4e461268c8034f5c8564e155c67a6" {
		t.Errorf("S3Import after the lock = %v, %q", err, sum)
	}

	// the other import failed and left nothing: an error
	os.Remove(dataFile(testUUID))
	mustWrite(t, lock, "")
	go func() { time.Sleep(50 * time.Millisecond); os.Remove(lock) }()
	err, _ = S3Import(testUUID, n, loc, dataFile(testUUID))
	wantErr(t, "S3Import nothing imported", err, "no md5 sum for "+testUUID)
}
