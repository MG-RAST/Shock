package node

import (
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
)

// readAll reads the node's data through FileReader (what GET ?download streams) and through
// ReadAt (the seek/length and index part paths)
func readAll(t *testing.T, n *Node) (string, error) {
	t.Helper()
	r, err := n.FileReader()
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := ioutil.ReadAll(io.NewSectionReader(r, 0, 1<<20))
	if err != nil {
		t.Fatalf("read %s: %v", n.Id, err)
	}
	part := make([]byte, 3)
	if _, err := r.ReadAt(part, 1); err != nil && err != io.EOF {
		t.Fatalf("ReadAt %s: %v", n.Id, err)
	}
	if len(b) >= 4 && string(part) != string(b[1:4]) {
		t.Errorf("ReadAt(1) %q, want %q", part, b[1:4])
	}
	return string(b), nil
}

// the production roots of copy nodes' file.path (neither exists here)
const (
	dpoolRoot     = "/dpool/mgrast/shock/data"
	boristoreRoot = "/boristore/shock/data"
)

func TestShockDataFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for p, owner := range map[string]string{ // owner "": not a Shock data file
		dataFile(testUUID):  testUUID,
		cacheFile(testUUID): testUUID,
		dpoolRoot + "/60/90/b0/" + testUUID + "/" + testUUID + ".data":              testUUID,
		boristoreRoot + "/60/90/b0/" + testUUID + "/" + testUUID + ".data":          testUUID,
		conf.PATH_DATA + "/aa/bb/cc/" + testUUID + "/" + testUUID + ".data":         testUUID, // aa/bb/cc not checked (nor by Load)
		conf.PATH_DATA + "/60/90/b0/./" + testUUID + "/" + testUUID + ".data":       testUUID,
		root + "/local/60/90/b0/" + testUUID + "/" + testUUID + ".data":             testUUID, // any root
		"/" + strings.ToUpper(testUUID) + "/" + strings.ToUpper(testUUID) + ".data": strings.ToUpper(testUUID),
		getPath(testUUID) + "/" + otherUUID + ".data":                               "", // dir and file differ
		getPath(testUUID) + "//" + testUUID + ".data":                               "",
		"/" + testUUID + "/" + strings.ToUpper(testUUID) + ".data":                  "",
		root + "/local/" + testUUID + ".data":                                       "",
		testUUID + "/" + testUUID + ".data":                                         "",
		root + "/local/sample.fastq":                                                "",
		getPath(testUUID) + "/" + testUUID + ".bson":                                "",
		getPath(testUUID) + "/" + testUUID + ".data.tmp":                            "",
		"/boristore/shock/transfer/x/sample.fastq":                                  "",
		conf.PATH_DATA + "/sa/mp/le/sample/sample.data":                             "",
		"": "",
	} {
		o, rebased, ok := shockDataFile(p)
		if ok != (owner != "") || o != owner {
			t.Errorf("shockDataFile(%q) = %q, %v; want %q", p, o, ok, owner)
			continue
		}
		if ok && rebased != getPath(owner)+"/"+owner+".data" {
			t.Errorf("shockDataFile(%q) rebased to %q", p, rebased)
		}
		n := withFile(Node{Id: copyUUID})
		n.File.Path = p
		wantOwner, wantExt := owner, false
		if !ok {
			wantOwner, wantExt = copyUUID, p != ""
		}
		if got, ext := dataOwner(&n); got != wantOwner || ext != wantExt {
			t.Errorf("dataOwner(%q) = %q, %v; want %q, %v", p, got, ext, wantOwner, wantExt)
		}
	}
}

// a keep_file node (and a copy of it) reads the external file as it is: no node is derived from the
// file name (FMOpen would load otherUUID from the fake DB, where it is not), no node dir is created
func TestKeepFileReader(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	// every read of a kept file is checked like the import
	conf.PATH_LOCAL = filepath.Join(root, "local")
	f := newFakeDB(t) // FMOpen loads nodes through loadNode: from the fake DB
	for _, ext := range []string{
		filepath.Join(root, "local", "transfer", "x", "sample.fastq"),
		filepath.Join(root, "local", otherUUID+".data"),           // looks like a data file name
		filepath.Join(root, "local", testUUID, otherUUID+".data"), // in a uuid dir, other uuid
		filepath.Join(root, "local", "noext"),
	} {
		t.Run(filepath.Base(ext), func(t *testing.T) {
			mustWrite(t, ext, "@r1\nACGT\n+\nIIII\n")
			a := withFile(Node{Id: testUUID})
			a.File.Path = ext
			an := f.add(a)
			got, err := readAll(t, an)
			if err != nil || got != "@r1\nACGT\n+\nIIII\n" {
				t.Fatalf("FileReader = %q, %v", got, err)
			}
			// a copy of a keep_file node gets the same file.path (update.go copy_data)
			b := withFile(Node{Id: copyUUID})
			b.File.Path = an.File.Path
			if got, err := readAll(t, f.add(b)); err != nil || got != "@r1\nACGT\n+\nIIII\n" {
				t.Fatalf("copy: FileReader = %q, %v", got, err)
			}
			if present(getPath(otherUUID)) || present(dataFile(testUUID)) {
				t.Errorf("node dir of %s created %v, data file %v", otherUUID, present(getPath(otherUUID)), present(dataFile(testUUID)))
			}
		})
	}
}

// the node's own data file and a copy pointing at the owner's .data still go through FMOpen: with
// the owner gone from the DB FMOpen refuses although the file is on disk (a direct open would not)
func TestDataTreeFilesUseFMOpen(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	an := f.add(withFile(Node{Id: testUUID}))
	masterLayout(t, testUUID, "A bytes")
	if got, err := readAll(t, an); err != nil || got != "A bytes" {
		t.Fatalf("own data file: %q, %v", got, err)
	}
	if got, err := readAll(t, f.add(withFile(copyOf(copyUUID, testUUID)))); err != nil || got != "A bytes" {
		t.Fatalf("copy of A: %q, %v", got, err)
	}

	// owner X is not in the DB, its data file and cache file are on disk
	masterLayout(t, otherUUID, "X bytes")
	mustWrite(t, cacheFile(otherUUID), "X cached")
	data := conf.PATH_DATA
	defer func() { conf.PATH_DATA = data }()
	for name, setup := range map[string]func(n *Node){
		"copy":                 func(n *Node) { n.File.Path = dataFile(otherUUID) },
		"cache path":           func(n *Node) { n.File.Path = cacheFile(otherUUID) },
		"/dpool path":          func(n *Node) { n.File.Path = dpoolRoot + "/9a/7f/3e/" + otherUUID + "/" + otherUUID + ".data" },
		"PATH_DATA trailing /": func(n *Node) { n.File.Path = dataFile(otherUUID); conf.PATH_DATA = data + "/" },
		"Load-cleaned, trailing /": func(n *Node) {
			conf.PATH_DATA = data + "/"
			n.File.Path = filepath.Join(conf.PATH_DATA, "9a/7f/3e", otherUUID, otherUUID+".data")
		},
		"unclean, PATH_DATA clean": func(n *Node) { n.File.Path = data + "//9a/7f/3e/" + otherUUID + "/" + otherUUID + ".data" },
	} {
		t.Run(name, func(t *testing.T) {
			conf.PATH_DATA = data
			c := withFile(Node{Id: copy2UUID})
			setup(&c)
			if _, _, ok := shockDataFile(c.File.Path); !ok {
				t.Fatalf("%q taken for an external file", c.File.Path)
			}
			_, err := readAll(t, &c)
			wantErr(t, "FileReader", err, "(FMOpen) cannot load node "+otherUUID)
		})
	}
}

// a copy whose file.path names another data root (/dpool, /boristore, as ~300k production nodes do)
// read without Load, as dbFind hands virtual parts to FileReader: the owner's data file under PATH_DATA
func TestOtherRootCopyWithoutLoad(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.add(withFile(Node{Id: testUUID}))
	masterLayout(t, testUUID, "A bytes")
	for _, p := range []string{
		dpoolRoot + "/60/90/b0/" + testUUID + "/" + testUUID + ".data",
		boristoreRoot + "/60/90/b0/" + testUUID + "/" + testUUID + ".data",
		dpoolRoot + "/aa/bb/cc/" + testUUID + "/" + testUUID + ".data", // aa/bb/cc not the id's
	} {
		c := withFile(Node{Id: copyUUID})
		c.File.Path = p
		if got, err := readAll(t, &c); err != nil || got != "A bytes" {
			t.Errorf("%s: FileReader = %q, %v; want the owner's data file", p, got, err)
		}
	}
}

// a virtual node whose parts are a /dpool copy (as dbFind returns it, file.path not rewritten) and a
// node with its own data file reads both data files from PATH_DATA
func TestVirtualNodeWithOtherRootPart(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	f.add(withFile(Node{Id: testUUID}))
	masterLayout(t, testUUID, "A bytes")
	part := withFile(Node{Id: copyUUID})
	part.File.Path = dpoolRoot + "/60/90/b0/" + testUUID + "/" + testUUID + ".data"
	f.add(part)
	f.add(withFile(Node{Id: otherUUID}))
	masterLayout(t, otherUUID, "X bytes")
	v := Node{Id: copy2UUID, File: file.File{Virtual: true, VirtualParts: []string{copyUUID, otherUUID}}}
	if got, err := readAll(t, &v); err != nil || got != "A bytesX bytes" {
		t.Fatalf("virtual node: FileReader = %q, %v", got, err)
	}
}

// a virtual node whose part cannot be opened: FileReader returns a nil interface with the error.
// The controllers (single.go Read, preauth streamDownload) used to call Close on that reader before
// checking err and crashed; they now check err first. Read loads the node through node.Load
// (MongoDB), so this tests the pattern, not the controller.
func TestVirtualNodeReaderFails(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	part := withFile(Node{Id: copyUUID}) // owner otherUUID is not in the DB
	part.File.Path = dpoolRoot + "/9a/7f/3e/" + otherUUID + "/" + otherUUID + ".data"
	f.add(part)
	v := Node{Id: copy2UUID, File: file.File{Virtual: true, VirtualParts: []string{copyUUID}}}

	// the controllers' pattern: check err, then defer Close
	read := func(n *Node) (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		r, err := n.FileReader()
		if err != nil {
			return err
		}
		defer r.Close()
		return nil
	}
	wantErr(t, "virtual FileReader", read(&v), "(FMOpen) cannot load node "+otherUUID)

	r, err := v.FileReader()
	if err == nil || r != nil {
		t.Fatalf("FileReader = %v, %v; want a nil reader and an error", r, err)
	}
	// the old pattern (defer r.Close() before the err check) panics on this reader
	func() {
		defer func() {
			if recover() == nil {
				t.Errorf("Close on the nil reader did not panic: the test does not show the old crash")
			}
		}()
		r.Close()
	}()
}

// a missing external file is a clean error: a nil reader, no download attempt for a node named like
// the file (no node dir for it), and the path is not in the message, only "no such file or directory":
// inside local_paths (checked), outside it and with local_paths unset (opened unchecked)
func TestKeepFileMissing(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	if err := os.MkdirAll(filepath.Join(root, "local"), 0755); err != nil {
		t.Fatal(err)
	}
	f := newFakeDB(t)
	// a node named like the file, with a location: the old FMOpen would try to restore it
	x := withFile(Node{Id: otherUUID})
	x.Locations = []Location{{ID: "nowhere"}}
	f.nodes[otherUUID] = x
	for _, localPaths := range []string{filepath.Join(root, "local"), filepath.Join(root, "data"), ""} {
		conf.PATH_LOCAL = localPaths
		for _, ext := range []string{
			filepath.Join(root, "local", "gone.fastq"),
			filepath.Join(root, "local", otherUUID+".data"),
			filepath.Join(root, "local", "gone", "dir", "f.fastq"),
		} {
			a := withFile(Node{Id: testUUID})
			a.File.Path = ext
			r, err := a.FileReader()
			wantErr(t, "FileReader (local_paths "+localPaths+")", err, "cannot open the external file of node "+testUUID+": no such file or directory")
			if strings.Contains(err.Error(), ext) {
				t.Errorf("error shows file.path: %v", err)
			}
			if r != nil {
				t.Errorf("reader %#v, want nil", r)
			}
			if present(ext) || present(getPath(otherUUID)) {
				t.Errorf("%s: file created %v, node dir of %s created %v", ext, present(ext), otherUUID, present(getPath(otherUUID)))
			}
		}
	}
}

// keep_file (only) refuses a file named like a Shock data file (<uuid>/<uuid>.data, e.g. a backup of a data
// tree): FileReader, dataOwner and Load would take it for that node's data file. A file in data_path
// (local_paths overlapping it) is refused too. Nothing is saved.
func TestKeepFileDataFileNameRefused(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	conf.PATH_LOCAL = root
	backup := filepath.Join(root, "local", "backup", "9a", "7f", "3e", otherUUID, otherUUID+".data")
	mustWrite(t, backup, "X bytes")
	inData := filepath.Join(getPath(otherUUID), "idx", "record.idx")
	mustWrite(t, inData, "idx")
	// named <uuid>.data anywhere: Delete and the reaper would take the node for a copy of that uuid
	bare := filepath.Join(root, "local", "transfer", otherUUID+".data")
	mustWrite(t, bare, "export")
	odd := filepath.Join(root, "local", "odd", testUUID, otherUUID+".data")
	mustWrite(t, odd, "odd")
	f := newFakeDB(t)
	f.noOpen()
	for _, p := range []string{backup, inData, bare, odd} {
		n := f.add(Node{Id: testUUID, Indexes: Indexes{}, File: file.File{Checksum: map[string]string{}}})
		f.saves = nil
		err := n.Update(map[string]string{"path": p, "action": "keep_file"}, file.FormFiles{}, true)
		if err != errNotInLocalPath || f.savedAs(testUUID) {
			t.Errorf("%s: err %v, saved %v; want %v, not saved", p, err, f.savedAs(testUUID), errNotInLocalPath)
		}
	}
	// copy_file of the backup stores its bytes in the node's own dir: allowed
	n := f.add(Node{Id: testUUID, Indexes: Indexes{}, File: file.File{Checksum: map[string]string{}}})
	f.saves = nil
	for _, d := range []string{getPath(testUUID), filepath.Join(conf.PATH_DATA, "temp")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Update(map[string]string{"path": backup, "action": "copy_file"}, file.FormFiles{}, true); err != nil {
		t.Fatalf("copy_file of the backup: %v", err)
	}
	if got, _ := f.node(testUUID); got.File.Path != "" || content(dataFile(testUUID)) != "X bytes" {
		t.Errorf("copy_file: file.path %q, data %q", got.File.Path, content(dataFile(testUUID)))
	}
}

// deleting a keep_file node (and the reaper's deleteFiles) never touches the external file, whatever
// its name; the node's own dir goes
func TestDeleteKeepFileKeepsExternal(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	for _, name := range []string{"sample.fastq", testUUID + ".data"} {
		t.Run(name, func(t *testing.T) {
			os.RemoveAll(conf.PATH_DATA)
			ext := filepath.Join(root, "local", name)
			mustWrite(t, ext, "kept bytes")
			f := newFakeDB(t)
			f.noOpen()
			a := withFile(Node{Id: testUUID})
			a.File.Path = ext
			an := f.add(a)
			mustWrite(t, getPath(testUUID)+"/"+testUUID+".bson", "bson")
			mustWrite(t, getPath(testUUID)+"/idx/record.idx", "idx")

			if err := an.deleteFiles(); err != nil {
				t.Fatalf("deleteFiles: %v", err)
			}
			if content(ext) != "kept bytes" {
				t.Fatalf("deleteFiles changed the external file: %q", content(ext))
			}
			deleted, err := an.Delete()
			if err != nil || !deleted {
				t.Fatalf("Delete = %v, %v", deleted, err)
			}
			if content(ext) != "kept bytes" {
				t.Errorf("external file after Delete: %q", content(ext))
			}
			if present(getPath(testUUID)) || len(f.opened)+len(f.saves) != 0 {
				t.Errorf("node dir present %v, opened %v, saves %v", present(getPath(testUUID)), f.opened, f.saves)
			}
		})
	}
}
