package node

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"golang.org/x/sys/unix"
)

// importEnv: PATH_DATA, PATH_CACHE and local_paths (root/local) in a fresh root, the node dir of testUUID
// and data_path/temp present; real is root with symlinks resolved. The cleanup restores local_paths and
// the test seams.
func importEnv(t *testing.T) (root, real string) {
	root = tempPaths(t)
	saved := conf.PATH_LOCAL
	t.Cleanup(func() {
		conf.PATH_LOCAL = saved
		beforeMove = nil
		renameat2 = unix.Renameat2
		os.RemoveAll(root)
	})
	conf.PATH_LOCAL = filepath.Join(root, "local")
	for _, d := range []string{conf.PATH_LOCAL, getPath(testUUID), filepath.Join(conf.PATH_DATA, "temp")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, real
}

func emptyNode(id string) Node {
	return Node{Id: id, Indexes: Indexes{}, File: file.File{Checksum: map[string]string{}}}
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

// a path that passed checkLocalPath and changed before the open is refused by openLocalPath (and so by
// every import action): a directory component swapped for a symlink out of local_paths or into data_path,
// the file swapped for a symlink (even to a file inside local_paths), or for a FIFO, which must not block
func TestOpenLocalPathSwapAfterCheck(t *testing.T) {
	_, real := importEnv(t)
	local := filepath.Join(real, "local")
	outside := filepath.Join(real, "outside")
	mustWrite(t, filepath.Join(outside, "f.txt"), "secret")
	mustWrite(t, filepath.Join(getPath(otherUUID), "f.txt"), "other node")
	mustWrite(t, filepath.Join(local, "inside.txt"), "inside")

	swaps := map[string]struct {
		name string
		swap func(p string)
	}{
		"directory to outside": {"dir/f.txt", func(p string) {
			mustRename(t, filepath.Dir(p), filepath.Dir(p)+".orig")
			mustLink(t, outside, filepath.Dir(p))
		}},
		"directory into data_path": {"dir/f.txt", func(p string) {
			mustRename(t, filepath.Dir(p), filepath.Dir(p)+".orig")
			mustLink(t, getPath(otherUUID), filepath.Dir(p))
		}},
		"file to symlink outside": {"f.txt", func(p string) {
			mustRename(t, p, p+".orig")
			mustLink(t, filepath.Join(outside, "f.txt"), p)
		}},
		"file to symlink inside": {"f.txt", func(p string) {
			mustRename(t, p, p+".orig")
			mustLink(t, filepath.Join(local, "inside.txt"), p)
		}},
		"file to fifo": {"f.txt", func(p string) {
			mustRename(t, p, p+".orig")
			if err := syscall.Mkfifo(p, 0644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for name, c := range swaps {
		t.Run(name, func(t *testing.T) {
			for _, action := range []string{"open", "copy_file", "move_file", "keep_file"} {
				dir := filepath.Join(local, "case")
				os.RemoveAll(dir)
				os.RemoveAll(dir + ".orig")
				p := filepath.Join(dir, c.name)
				mustWrite(t, p, "checked")
				checked, err := checkLocalPath(p)
				if err != nil || checked != p {
					t.Fatalf("check: %q, %v", checked, err)
				}
				c.swap(p)
				done := make(chan error, 1)
				go func() {
					if action == "open" {
						f, _, err := openLocalPath(checked)
						if f != nil {
							f.Close()
						}
						done <- err
						return
					}
					n := emptyNode(testUUID)
					done <- n.SetFileFromPath(checked, action)
				}()
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					t.Fatalf("%s: blocked", action)
				}
				if err != errNotInLocalPath {
					t.Errorf("%s: err %v, want %v", action, err, errNotInLocalPath)
				}
				if present(dataFile(testUUID)) {
					t.Errorf("%s: data file written: %q", action, content(dataFile(testUUID)))
				}
				if content(filepath.Join(outside, "f.txt")) != "secret" || content(filepath.Join(local, "inside.txt")) != "inside" ||
					content(filepath.Join(getPath(otherUUID), "f.txt")) != "other node" {
					t.Errorf("%s: a swapped-in file changed", action)
				}
				os.Remove(dataFile(testUUID))
			}
		})
	}
}

// copy_file and move_file import a plain file and a file through a symlinked directory inside local_paths
// (accepted by the check before this change) as before; keep_file of such a path reads the file
func TestPathImportActionsStillWork(t *testing.T) {
	_, real := importEnv(t)
	local := conf.PATH_LOCAL // as configured, not resolved
	store := filepath.Join(real, "local", ".store", "run1")
	mustLink(t, store, filepath.Join(local, "linked"))
	for _, c := range []struct{ action, path, src string }{
		{"copy_file", filepath.Join(local, "plain.fastq"), filepath.Join(real, "local", "plain.fastq")},
		{"move_file", filepath.Join(local, "plain.fastq"), filepath.Join(real, "local", "plain.fastq")},
		{"keep_file", filepath.Join(local, "plain.fastq"), filepath.Join(real, "local", "plain.fastq")},
		{"copy_file", filepath.Join(local, "linked", "r.fastq"), filepath.Join(store, "r.fastq")},
		{"move_file", filepath.Join(local, "linked", "r.fastq"), filepath.Join(store, "r.fastq")},
		{"keep_file", filepath.Join(local, "linked", "r.fastq"), filepath.Join(store, "r.fastq")},
	} {
		t.Run(c.action+" "+filepath.Base(c.path), func(t *testing.T) {
			os.Remove(dataFile(testUUID))
			body := "@r1\nACGT\n+\nIIII\n" + c.action
			mustWrite(t, c.src, body)
			f := newFakeDB(t)
			f.noOpen()
			n := f.add(emptyNode(testUUID))
			if err := n.Update(map[string]string{"path": c.path, "action": c.action}, file.FormFiles{}, true); err != nil {
				t.Fatalf("Update: %v", err)
			}
			got, _ := f.node(testUUID)
			if got.File.Name != filepath.Base(c.path) || got.File.Size != int64(len(body)) || got.File.Checksum["md5"] != md5hex(body) {
				t.Errorf("saved file %+v", got.File)
			}
			switch c.action {
			case "copy_file":
				if content(dataFile(testUUID)) != body || content(c.src) != body || got.File.Path != "" {
					t.Errorf("data %q, source %q, file.path %q", content(dataFile(testUUID)), content(c.src), got.File.Path)
				}
			case "move_file":
				if content(dataFile(testUUID)) != body || present(c.src) || got.File.Path != "" {
					t.Errorf("data %q, source present %v, file.path %q", content(dataFile(testUUID)), present(c.src), got.File.Path)
				}
			case "keep_file":
				if present(dataFile(testUUID)) || got.File.Path != c.src {
					t.Errorf("data file present %v, file.path %q, want %q", present(dataFile(testUUID)), got.File.Path, c.src)
				}
				if s, err := readAll(t, &got); err != nil || s != body {
					t.Errorf("FileReader = %q, %v", s, err)
				}
			}
		})
	}
}

// move_file: the source name swapped for another file right before the rename (beforeMove): the rename moves
// that file, the check after the rename finds a different file at the destination and moves it back; the
// swapped-in file ends where it was, unchanged, the moved-away original too, no data file, nothing saved
func TestMoveFileSwapBeforeRename(t *testing.T) {
	_, real := importEnv(t)
	src := filepath.Join(real, "local", "m.txt")
	mustWrite(t, src, "checked")
	var swappedIno uint64
	beforeMove = func() {
		mustRename(t, src, src+".orig")
		mustWrite(t, src, "swapped in")
		swappedIno = inode(t, src)
	}
	f := newFakeDB(t)
	f.noOpen()
	n := f.add(emptyNode(testUUID))
	err := n.Update(map[string]string{"path": src, "action": "move_file"}, file.FormFiles{}, true)
	wantErr(t, "Update", err, errNotInLocalPath.Error())
	if content(src) != "swapped in" || inode(t, src) != swappedIno || content(src+".orig") != "checked" {
		t.Errorf("source %q (inode changed %v), original %q", content(src), inode(t, src) != swappedIno, content(src+".orig"))
	}
	if present(dataFile(testUUID)) || f.savedAs(testUUID) {
		t.Errorf("data file present %v, saved %v", present(dataFile(testUUID)), f.savedAs(testUUID))
	}
}

// the move back never replaces a file that appeared at the source name meanwhile: the swapped-in file stays
// at the destination (logged), the new file at the source is untouched, the move fails
func TestMoveFileMoveBackReplacesNothing(t *testing.T) {
	_, real := importEnv(t)
	src := filepath.Join(real, "local", "m.txt")
	mustWrite(t, src, "checked")
	beforeMove = func() {
		mustRename(t, src, src+".orig")
		mustWrite(t, src, "swapped in")
	}
	calls := 0
	renameat2 = func(od int, op string, nd int, np string, flags uint) error {
		calls++
		err := unix.Renameat2(od, op, nd, np, flags)
		if calls == 1 && err == nil {
			mustWrite(t, src, "third")
		}
		return err
	}
	n := emptyNode(testUUID)
	if err := n.SetFileFromPath(src, "move_file"); err != errNotInLocalPath {
		t.Fatalf("err %v, want %v", err, errNotInLocalPath)
	}
	if content(src) != "third" || content(dataFile(testUUID)) != "swapped in" || content(src+".orig") != "checked" {
		t.Errorf("source %q, data file %q, original %q", content(src), content(dataFile(testUUID)), content(src+".orig"))
	}
}

// the name is checked against the opened file right before the rename: another file there is not moved
func TestMoveLocalFileNameChanged(t *testing.T) {
	_, real := importEnv(t)
	src := filepath.Join(real, "local", "m.txt")
	mustWrite(t, src, "opened")
	f, fi, err := openLocalPath(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	mustRename(t, src, src+".orig")
	mustWrite(t, src, "swapped in")
	renames := 0
	renameat2 = func(od int, op string, nd int, np string, flags uint) error {
		renames++
		return unix.Renameat2(od, op, nd, np, flags)
	}
	if err := moveLocalFile(src, dataFile(testUUID), fi); err != errNotInLocalPath {
		t.Errorf("err %v, want %v", err, errNotInLocalPath)
	}
	if content(src) != "swapped in" || present(dataFile(testUUID)) || renames != 0 {
		t.Errorf("source %q, data file present %v, renames %d", content(src), present(dataFile(testUUID)), renames)
	}
}

// renameNoReplace never replaces the destination, natively and on a filesystem without RENAME_NOREPLACE
// (EINVAL: a plain rename after a check), where a free destination still works
func TestRenameNoReplace(t *testing.T) {
	_, real := importEnv(t)
	a, b, c := filepath.Join(real, "local", "a"), filepath.Join(real, "local", "b"), filepath.Join(real, "local", "c")
	for _, name := range []string{"native", "EINVAL"} {
		t.Run(name, func(t *testing.T) {
			os.Remove(b)
			mustWrite(t, a, "a")
			mustWrite(t, c, "c")
			if name == "EINVAL" {
				renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
			} else if err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, c, unix.RENAME_NOREPLACE); err != unix.EEXIST {
				t.Skipf("no RENAME_NOREPLACE here: %v", err)
			}
			if err := renameNoReplace(unix.AT_FDCWD, a, unix.AT_FDCWD, c); err == nil || content(c) != "c" || content(a) != "a" {
				t.Errorf("onto existing: err %v, c %q, a %q", err, content(c), content(a))
			}
			if err := renameNoReplace(unix.AT_FDCWD, a, unix.AT_FDCWD, b); err != nil || content(b) != "a" || present(a) {
				t.Errorf("onto free name: err %v, b %q, a present %v", err, content(b), present(a))
			}
		})
	}
	// move_file works on such a filesystem
	renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	src := filepath.Join(real, "local", "m.txt")
	mustWrite(t, src, "move me")
	n := emptyNode(testUUID)
	if err := n.SetFileFromPath(src, "move_file"); err != nil || content(dataFile(testUUID)) != "move me" || present(src) {
		t.Errorf("move_file: %v, data %q, source present %v", err, content(dataFile(testUUID)), present(src))
	}
}

// keep_file: every read opens the file through the checks again; a directory component or the file swapped
// for a symlink out of local_paths after the import is refused, nothing of the swapped-in file is read
func TestKeepFileReadAfterSwap(t *testing.T) {
	_, real := importEnv(t)
	local := filepath.Join(real, "local")
	outside := filepath.Join(real, "outside")
	mustWrite(t, filepath.Join(outside, "k.txt"), "secret")
	for name, swap := range map[string]func(p string){
		"directory": func(p string) {
			mustRename(t, filepath.Dir(p), filepath.Dir(p)+".orig")
			mustLink(t, outside, filepath.Dir(p))
		},
		"file": func(p string) {
			mustRename(t, p, p+".orig")
			mustLink(t, filepath.Join(outside, "k.txt"), p)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(local, "kept")
			os.RemoveAll(dir)
			os.RemoveAll(dir + ".orig")
			p := filepath.Join(dir, "k.txt")
			mustWrite(t, p, "kept bytes")
			f := newFakeDB(t)
			f.noOpen()
			n := f.add(emptyNode(testUUID))
			if err := n.Update(map[string]string{"path": p, "action": "keep_file"}, file.FormFiles{}, true); err != nil {
				t.Fatalf("Update: %v", err)
			}
			got, _ := f.node(testUUID)
			if s, err := readAll(t, &got); err != nil || s != "kept bytes" {
				t.Fatalf("before the swap: %q, %v", s, err)
			}
			swap(p)
			s, err := readAll(t, &got)
			wantErr(t, "FileReader after the swap", err, errNotInLocalPath.Error())
			if s != "" {
				t.Errorf("read %q", s)
			}
		})
	}
}
