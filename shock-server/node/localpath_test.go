package node

import (
	"crypto/md5"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
)

func TestCheckLocalPath(t *testing.T) {
	root, err := ioutil.TempDir("", "localpath")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.EvalSymlinks(root)
	in := filepath.Join(root, "transfer")
	sib := filepath.Join(root, "transfer2")
	out := filepath.Join(root, "data")
	for _, d := range []string{in, sib, out, filepath.Join(in, "sub")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := ioutil.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(in, "ok.txt"))
	write(filepath.Join(in, "sub", "ok2.txt"))
	write(filepath.Join(sib, "s.txt"))
	write(filepath.Join(out, "secret.data"))
	linkedRoot := filepath.Join(root, "linked")
	for _, l := range [][2]string{{filepath.Join(out, "secret.data"), filepath.Join(in, "link-out")},
		{out, filepath.Join(in, "dir-out")}, {filepath.Join(in, "ok.txt"), filepath.Join(in, "link-in")},
		{in, linkedRoot}} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(in, "fifo"), 0644); err != nil {
		t.Fatal(err)
	}

	// Shock's own trees inside local_paths: data_path spelled unclean, cache_path through a symlink; the
	// files in the trees are not named like data files, so only the tree check can refuse them
	shockData := filepath.Join(in, "shockdata")
	shockCache := filepath.Join(in, "shockcache")
	write(filepath.Join(in, testUUID+".data"))
	for _, p := range []string{filepath.Join(shockData, "60", "90", "b0", testUUID, "idx", "record.idx"),
		filepath.Join(shockCache, "60", "90", "b0", testUUID, "x.txt"),
		filepath.Join(in, "backup", "60", "90", "b0", testUUID, testUUID+".data"),
		filepath.Join(in, "odd", testUUID, otherUUID+".data")} {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		write(p)
	}
	cacheLink := filepath.Join(root, "cachelink")
	for _, l := range [][2]string{{shockCache, cacheLink},
		{filepath.Join(shockData, "60", "90", "b0", testUUID, "idx", "record.idx"), filepath.Join(in, "link-data")},
		{filepath.Join(in, "backup", "60", "90", "b0", testUUID, testUUID+".data"), filepath.Join(in, "innocent.fastq")}} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}

	saved := []string{conf.PATH_LOCAL, conf.PATH_DATA, conf.PATH_CACHE}
	defer func() { conf.PATH_LOCAL, conf.PATH_DATA, conf.PATH_CACHE = saved[0], saved[1], saved[2] }()
	conf.PATH_DATA = in + "//shockdata/"
	conf.PATH_CACHE = cacheLink

	cases := []struct {
		name, cfg, path, want string
		err                   error // nil: want must match
	}{
		{"plain", in, in + "/ok.txt", in + "/ok.txt", nil},
		{"nested", in, in + "/sub/ok2.txt", in + "/sub/ok2.txt", nil},
		{"trailing slash in config", in + "/", in + "/ok.txt", in + "/ok.txt", nil},
		{"spaces and empty entries", " , " + in + " ,", in + "/ok.txt", in + "/ok.txt", nil},
		{"dot dot", in, in + "/../data/secret.data", "", errNotInLocalPath},
		{"dot dot inside", in, in + "/sub/../ok.txt", in + "/ok.txt", nil},
		{"sibling prefix", in, sib + "/s.txt", "", errNotInLocalPath},
		{"root itself", in, in, "", errNotInLocalPath},
		{"relative", in, "transfer/ok.txt", "", errNotInLocalPath},
		{"empty path", in, "", "", errNotInLocalPath},
		{"symlink to file outside", in, in + "/link-out", "", errNotInLocalPath},
		{"symlinked dir outside", in, in + "/dir-out/secret.data", "", errNotInLocalPath},
		{"symlink inside", in, in + "/link-in", in + "/ok.txt", nil},
		{"symlinked config root", linkedRoot, linkedRoot + "/ok.txt", in + "/ok.txt", nil},
		{"missing file", in, in + "/nope", "", errNotInLocalPath},
		{"dangling through outside link", in, in + "/dir-out/nope", "", errNotInLocalPath},
		{"directory", in, in + "/sub", "", errNotInLocalPath},
		{"fifo", in, in + "/fifo", "", errNotInLocalPath},
		{"missing root", root + "/none", root + "/none/x", "", errLocalPathsNotConfigured},
		{"empty config", "", in + "/ok.txt", "", errLocalPathsNotConfigured},
		{"only empty entries", " , ,", "/ok.txt", "", errLocalPathsNotConfigured},
		{"relative config entry", "transfer", in + "/ok.txt", "", errLocalPathsNotConfigured},
		{"file as root", in + "/ok.txt", in + "/ok.txt/x", "", errLocalPathsNotConfigured},
		{"disabled", "/proc/shock-no-import", "/proc/shock-no-import/x", "", errLocalPathsNotConfigured},
		{"second entry", out + "/none," + in, in + "/ok.txt", in + "/ok.txt", nil},
		{"inside data_path", in, shockData + "/60/90/b0/" + testUUID + "/idx/record.idx", "", errNotInLocalPath},
		{"inside symlinked cache_path", in, shockCache + "/60/90/b0/" + testUUID + "/x.txt", "", errNotInLocalPath},
		{"symlink into data_path", in, in + "/link-data", "", errNotInLocalPath},
		{"data file layout (refused for keep_file only, in Update)", in, in + "/backup/60/90/b0/" + testUUID + "/" + testUUID + ".data", in + "/backup/60/90/b0/" + testUUID + "/" + testUUID + ".data", nil},
		{"symlink to a data file layout", in, in + "/innocent.fastq", in + "/backup/60/90/b0/" + testUUID + "/" + testUUID + ".data", nil},
		{"uuid.data name only", in, in + "/" + testUUID + ".data", in + "/" + testUUID + ".data", nil},
		{"dir and file uuids differ", in, in + "/odd/" + testUUID + "/" + otherUUID + ".data", in + "/odd/" + testUUID + "/" + otherUUID + ".data", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conf.PATH_LOCAL = c.cfg
			got, err := checkLocalPath(c.path)
			switch {
			case c.err != nil:
				if err != c.err {
					t.Errorf("got %q, %v; want %v", got, err, c.err)
				}
			default:
				if err != nil || got != c.want {
					t.Errorf("got %q, %v; want %q", got, err, c.want)
				}
			}
		})
	}

	// an empty cache_path refuses nothing
	conf.PATH_LOCAL = in
	conf.PATH_CACHE = ""
	p := shockCache + "/60/90/b0/" + testUUID + "/x.txt"
	if got, err := checkLocalPath(p); err != nil || got != p {
		t.Errorf("empty cache_path: got %q, %v; want %q", got, err, p)
	}
}

// a path import through a symlink inside local_paths: keep_file stores the resolved path, the node keeps the
// requested name; a path outside is refused with the generic error and nothing is saved
func TestPathImportThroughUpdate(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	conf.PATH_LOCAL = filepath.Join(root, "local")
	real, _ := filepath.EvalSymlinks(root)
	src := filepath.Join(real, "local", ".store", "ab12")
	mustWrite(t, src, "bytes")
	link := filepath.Join(conf.PATH_LOCAL, "sample.fastq")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "outside.txt"), "secret")

	f := newFakeDB(t)
	f.noOpen()
	empty := func(id string) Node {
		return Node{Id: id, Indexes: Indexes{}, File: file.File{Checksum: map[string]string{}}}
	}
	n := f.add(empty(testUUID))
	if err := n.Update(map[string]string{"path": link, "action": "keep_file"}, file.FormFiles{}, true); err != nil {
		t.Fatal(err)
	}
	got, _ := f.node(testUUID)
	if got.File.Path != src || got.File.Name != "sample.fastq" {
		t.Errorf("file.path %q, file.name %q; want %q, sample.fastq", got.File.Path, got.File.Name, src)
	}

	n2 := f.add(empty(copyUUID))
	err := n2.Update(map[string]string{"path": conf.PATH_LOCAL + "/../outside.txt", "action": "keep_file"},
		file.FormFiles{}, true)
	if err != errNotInLocalPath || f.savedAs(copyUUID) {
		t.Errorf("outside path: err %v, saved %v", err, f.savedAs(copyUUID))
	}
}

// move_file renames the source into the node's own data file (it used to panic: the device check opened a temp
// path that never exists and dereferenced the nil result)
func TestPathImportMoveFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	conf.PATH_LOCAL = filepath.Join(root, "local")
	src := filepath.Join(conf.PATH_LOCAL, "m.txt")
	mustWrite(t, src, "move me")
	f := newFakeDB(t)
	f.noOpen()
	n := f.add(Node{Id: testUUID, Indexes: Indexes{}, File: file.File{Checksum: map[string]string{}}})
	if err := os.MkdirAll(getPath(testUUID), 0755); err != nil {
		t.Fatal(err)
	}
	if err := n.Update(map[string]string{"path": src, "action": "move_file"}, file.FormFiles{}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Errorf("source still there: %v", err)
	}
	if got := content(dataFile(testUUID)); got != "move me" {
		t.Errorf("data file %q", got)
	}
	got, _ := f.node(testUUID)
	if got.File.Path != "" || got.File.Name != "m.txt" || got.File.Size != 7 ||
		got.File.Checksum["md5"] != md5hex("move me") {
		t.Errorf("saved file %+v", got.File)
	}
}

func md5hex(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
