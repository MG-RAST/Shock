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

	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()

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
