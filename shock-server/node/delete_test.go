package node

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"gopkg.in/mgo.v2"
	"gopkg.in/mgo.v2/bson"
)

const copy2UUID = "8f6e2d3b-1c20-4d4e-8f90-23456789abcd"

// fakeDB stands in for MongoDB, FMOpen and the copy-node locks in the Delete / deleteFiles tests
type fakeDB struct {
	t        *testing.T
	nodes    map[string]Node // what is "in MongoDB"
	order    []string        // creation order (dbFind sorts by created_on)
	findErr  error           // returned by the file.path query
	saveHook func(n *Node) error
	lockErr  map[string]error
	opened   []string
	open     func(path string) (*os.File, error)
	saves    []string
	deleted  []string
}

func newFakeDB(t *testing.T) *fakeDB {
	f := &fakeDB{t: t, nodes: map[string]Node{}, lockErr: map[string]error{}}
	saved := []interface{}{findNodes, deleteNodes, saveNode, openData, lockNode, unlockNode, loadNode}
	t.Cleanup(func() {
		findNodes = saved[0].(func(bson.M, *Nodes, string, map[string]int) (int, error))
		deleteNodes = saved[1].(func(bson.M) error)
		saveNode = saved[2].(func(*Node) error)
		openData = saved[3].(func(string) (*os.File, error))
		lockNode = saved[4].(func(string) error)
		unlockNode = saved[5].(func(string))
		loadNode = saved[6].(func(string) (*Node, error))
	})
	findNodes = func(q bson.M, results *Nodes, order string, options map[string]int) (int, error) {
		if _, ok := q["file.virtual_parts"]; ok {
			return 0, nil
		}
		re, ok := q["file.path"].(bson.RegEx)
		if !ok {
			t.Fatalf("unexpected query %v", q)
		}
		if f.findErr != nil {
			return 0, f.findErr
		}
		self := q["id"].(bson.M)["$ne"]
		rx := regexp.MustCompile(re.Pattern)
		for _, id := range f.order {
			n, ok := f.nodes[id]
			if ok && id != self && rx.MatchString(n.File.Path) {
				c := n
				*results = append(*results, &c)
			}
		}
		return len(*results), nil
	}
	deleteNodes = func(q bson.M) error {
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
		f.saves = append(f.saves, n.Id+"="+n.File.Path)
		f.nodes[n.Id] = *n
		return nil
	}
	openData = func(p string) (*os.File, error) {
		f.opened = append(f.opened, p)
		if f.open == nil {
			return nil, errors.New("(FMOpen) returned: (FMOpen) Object not found in any location [anls3_mgrast,]")
		}
		return f.open(p)
	}
	lockNode = func(id string) error { return f.lockErr[id] }
	unlockNode = func(id string) {}
	return f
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

func TestDeleteRestoresMissingDataFileS3(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	os.MkdirAll(getPath(testUUID), 0755)
	mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
	// the restore (S3 import) writes the real file into the cache and links it
	f.open = func(p string) (*os.File, error) {
		mustWrite(t, cacheFile(testUUID), "restored")
		mustLink(t, cacheFile(testUUID), p)
		return os.Open(p)
	}
	deleted, err := a.Delete()
	if err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	if len(f.opened) != 1 || f.opened[0] != dataFile(testUUID) {
		t.Errorf("restore opened %v", f.opened)
	}
	if got := content(dataFile(copyUUID)); got != "restored" {
		t.Errorf("copy data file %q", got)
	}
	if linkTarget(dataFile(copyUUID)) != cacheFile(testUUID) {
		t.Errorf("copy data file is not the moved symlink: %s", linkTarget(dataFile(copyUUID)))
	}
	if b := content(filepath.Join(cacheDir(testUUID), testUUID+".pinned")); b != dataFile(copyUUID)+"\n" {
		t.Errorf("pin %q", b)
	}
	if f.nodes[copyUUID].File.Path != "" {
		t.Errorf("copy file.path %q", f.nodes[copyUUID].File.Path)
	}
	if _, ok := f.nodes[testUUID]; ok || present(getPath(testUUID)) {
		t.Error("node not deleted")
	}
}

func TestDeleteRestoresMissingDataFileMaster(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	f.add(copyOf(copy2UUID, testUUID))
	os.MkdirAll(getPath(testUUID), 0755)
	// ShockImport in master mode: real file in data, empty cache idx dir
	f.open = func(p string) (*os.File, error) {
		mustWrite(t, p, "restored")
		os.MkdirAll(filepath.Join(cacheDir(testUUID), "idx"), 0755)
		return os.Open(p)
	}
	if deleted, err := a.Delete(); err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	if fi, err := os.Lstat(dataFile(copyUUID)); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("first copy has no regular data file: %v", err)
	}
	if f.nodes[copyUUID].File.Path != "" || f.nodes[copy2UUID].File.Path != dataFile(copyUUID) {
		t.Errorf("file.path %q %q", f.nodes[copyUUID].File.Path, f.nodes[copy2UUID].File.Path)
	}
	if present(cacheDir(testUUID)) {
		t.Error("cache dir without .data not removed")
	}
}

func TestDeleteRestoreFailsChangesNothing(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, dangling := range []bool{false, true} {
		t.Run(fmt.Sprintf("dangling=%v", dangling), func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			a := f.add(Node{Id: testUUID})
			f.add(copyOf(copyUUID, testUUID))
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			if dangling { // the cache copy is gone, the data symlink still points at it
				mustLink(t, cacheFile(testUUID), dataFile(testUUID))
				os.MkdirAll(filepath.Join(cacheDir(testUUID), "idx"), 0755)
			}
			deleted, err := a.Delete()
			if deleted {
				t.Fatal("deleted")
			}
			wantErr(t, "Delete", err, "is missing, 1 other node(s) use it and it could not be restored: (FMOpen) returned")
			wantErr(t, "Delete", err, "nothing was changed")
			if len(f.opened) != 1 {
				t.Errorf("restore attempts %v", f.opened)
			}
			if _, ok := f.nodes[testUUID]; !ok || len(f.deleted) != 0 || len(f.saves) != 0 {
				t.Errorf("deleted %v saves %v", f.deleted, f.saves)
			}
			if !present(getPath(testUUID) + "/" + testUUID + ".bson") {
				t.Error("data dir touched")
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
			f.add(copyOf(copyUUID, testUUID))
			f.add(copyOf(copy2UUID, testUUID))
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
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	f.add(copyOf(copy2UUID, testUUID))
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
	wantErr(t, "Delete", err, "could not be moved back")
	// the first copy keeps the file and its saved file.path; the pin stays
	if linkTarget(dataFile(copyUUID)) != cacheFile(testUUID) || f.nodes[copyUUID].File.Path != "" {
		t.Errorf("first copy: %s %q", linkTarget(dataFile(copyUUID)), f.nodes[copyUUID].File.Path)
	}
	if !present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
		t.Error("pin removed while the copy uses the cache dir")
	}
	if _, ok := f.nodes[testUUID]; !ok {
		t.Error("node deleted")
	}
}

func TestDeletePinAfterCopyLock(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	f.add(copyOf(copy2UUID, testUUID))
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
	for _, c := range []string{"symlink", "dangling", "restored into cache"} {
		t.Run(c, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			os.RemoveAll(conf.PATH_CACHE)
			f := newFakeDB(t)
			a := f.add(Node{Id: testUUID})
			f.add(copyOf(copyUUID, testUUID))
			switch c {
			case "symlink":
				s3Layout(t, testUUID, "x")
			case "dangling":
				s3Layout(t, testUUID, "x")
				os.Remove(cacheFile(testUUID))
			case "restored into cache":
				os.MkdirAll(getPath(testUUID), 0755)
				f.open = func(p string) (*os.File, error) {
					mustWrite(t, cacheFile(testUUID), "x")
					mustLink(t, cacheFile(testUUID), p)
					return os.Open(p)
				}
			}
			if err := a.deleteFiles(); err != nil {
				t.Fatal(err)
			}
			if linkTarget(dataFile(testUUID)) != cacheFile(testUUID) {
				t.Errorf("data symlink moved: %s", linkTarget(dataFile(testUUID)))
			}
			if present(dataFile(copyUUID)) || len(f.saves) != 0 {
				t.Errorf("taken over: saves %v", f.saves)
			}
			if present(filepath.Join(cacheDir(testUUID), testUUID+".pinned")) {
				t.Error("pinned")
			}
			if (c == "restored into cache") != (len(f.opened) == 1) {
				t.Errorf("restore attempts %v", f.opened)
			}
		})
	}
}

func TestDeleteFilesTakeoverAndRestore(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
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

	// missing data file and the restore fails: error, nothing changed
	os.RemoveAll(conf.PATH_DATA)
	f = newFakeDB(t)
	a = f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	os.MkdirAll(getPath(testUUID), 0755)
	err := a.deleteFiles()
	wantErr(t, "deleteFiles", err, "could not be restored")
	if len(f.saves) != 0 || f.nodes[copyUUID].File.Path != dataFile(testUUID) {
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
