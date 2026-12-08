package node

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
	"golang.org/x/sys/unix"
)

// local_paths names a directory through a symlink (/data/import with /data -> /mnt/vol1): keep_file stores
// the resolved path, which every read accepts and checks (inside the resolved entry: a directory swapped for
// a symlink out of local_paths afterwards is refused); an import by the resolved path is accepted too
func TestKeepFileUnderSymlinkedLocalPath(t *testing.T) {
	_, real := importEnv(t)
	vol := filepath.Join(real, "vol1", "import")
	mustLink(t, filepath.Join(real, "vol1"), filepath.Join(real, "data_link"))
	mustWrite(t, filepath.Join(real, "outside", "k.fastq"), "secret")
	conf.PATH_LOCAL = filepath.Join(real, "data_link", "import")
	for _, p := range []string{filepath.Join(conf.PATH_LOCAL, "run", "k.fastq"), filepath.Join(vol, "run", "k.fastq")} {
		os.RemoveAll(filepath.Join(vol, "run"))
		mustWrite(t, filepath.Join(vol, "run", "k.fastq"), "kept bytes")
		f := newFakeDB(t)
		f.noOpen()
		n := f.add(emptyNode(testUUID))
		if err := n.Update(map[string]string{"path": p, "action": "keep_file"}, file.FormFiles{}, true); err != nil {
			t.Fatalf("%s: Update: %v", p, err)
		}
		got, _ := f.node(testUUID)
		if got.File.Path != filepath.Join(vol, "run", "k.fastq") {
			t.Errorf("file.path %q", got.File.Path)
		}
		if s, err := readAll(t, &got); err != nil || s != "kept bytes" {
			t.Errorf("%s: FileReader = %q, %v", p, s, err)
		}
		os.RemoveAll(filepath.Join(vol, "run"))
		mustLink(t, filepath.Join(real, "outside"), filepath.Join(vol, "run"))
		s, err := readAll(t, &got)
		wantErr(t, "FileReader after the swap", err, errNotInLocalPath.Error())
		if s != "" {
			t.Errorf("read %q", s)
		}
	}
}

// a kept file in no entry of today's local_paths (kept under other local_paths, or local_paths unset) stays
// readable, unchecked; but a symlink or a FIFO as the file itself is refused, and the FIFO does not block
func TestKeepFileOutsideLocalPathsReadable(t *testing.T) {
	_, real := importEnv(t)
	old := filepath.Join(real, "old_import")
	mustWrite(t, filepath.Join(old, "k.fastq"), "kept bytes")
	mustLink(t, filepath.Join(old, "k.fastq"), filepath.Join(old, "link.fastq"))
	if err := syscall.Mkfifo(filepath.Join(old, "fifo"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, localPaths := range []string{conf.PATH_LOCAL, ""} {
		conf.PATH_LOCAL = localPaths
		n := withFile(Node{Id: testUUID})
		n.File.Path = filepath.Join(old, "k.fastq")
		if s, err := readAll(t, &n); err != nil || s != "kept bytes" {
			t.Errorf("local_paths %q: FileReader = %q, %v", localPaths, s, err)
		}
		for _, name := range []string{"link.fastq", "fifo"} {
			n.File.Path = filepath.Join(old, name)
			done := make(chan error, 1)
			go func() { _, err := readAll(t, &n); done <- err }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("local_paths %q: %s read", localPaths, name)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("local_paths %q: %s blocked", localPaths, name)
			}
		}
	}
}

// move_file: a parent directory of the source swapped, after the check and before the rename, for a symlink
// to another node's dir holding a file of the same name: the foreign file is not moved, the file that was
// opened and hashed is. A parent swapped before moveLocalFile opens the directory: refused, nothing moved.
func TestMoveFileParentSwapped(t *testing.T) {
	_, real := importEnv(t)
	dir := filepath.Join(real, "local", "run")
	src := filepath.Join(dir, otherUUID+".data")
	foreign := dataFile(otherUUID)
	swap := func() {
		mustRename(t, dir, dir+".orig")
		mustLink(t, getPath(otherUUID), dir)
	}
	setup := func() uint64 {
		os.RemoveAll(dir)
		os.RemoveAll(dir + ".orig")
		os.Remove(dataFile(testUUID))
		mustWrite(t, src, "checked")
		mustWrite(t, foreign, "other node")
		return inode(t, foreign)
	}

	t.Run("before the rename", func(t *testing.T) {
		ino := setup()
		beforeMove = swap
		defer func() { beforeMove = nil }()
		foreignMoved := false
		renameat2 = func(od int, op string, nd int, np string, flags uint) error {
			err := unix.Renameat2(od, op, nd, np, flags)
			if err == nil && content(dataFile(testUUID)) == "other node" {
				foreignMoved = true
			}
			return err
		}
		f := newFakeDB(t)
		f.noOpen()
		n := f.add(emptyNode(testUUID))
		if err := n.Update(map[string]string{"path": src, "action": "move_file"}, file.FormFiles{}, true); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if foreignMoved || content(foreign) != "other node" || inode(t, foreign) != ino {
			t.Errorf("foreign file moved %v, now %q", foreignMoved, content(foreign))
		}
		if content(dataFile(testUUID)) != "checked" || present(filepath.Join(dir+".orig", otherUUID+".data")) {
			t.Errorf("data file %q, original still present %v", content(dataFile(testUUID)), present(filepath.Join(dir+".orig", otherUUID+".data")))
		}
	})

	t.Run("before the directory is opened", func(t *testing.T) {
		ino := setup()
		fh, fi, err := openLocalPath(src)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		swap()
		if err := moveLocalFile(src, dataFile(testUUID), fi); err != errNotInLocalPath {
			t.Errorf("err %v, want %v", err, errNotInLocalPath)
		}
		if content(foreign) != "other node" || inode(t, foreign) != ino || present(dataFile(testUUID)) ||
			content(filepath.Join(dir+".orig", otherUUID+".data")) != "checked" {
			t.Errorf("foreign %q, data file present %v", content(foreign), present(dataFile(testUUID)))
		}
	})

	// the file is replaced and the parent swapped: the file moved instead goes back into the directory it
	// came from (the opened one), not through the swapped path into the other node's dir
	t.Run("file replaced too: moved back", func(t *testing.T) {
		ino := setup()
		beforeMove = func() {
			mustRename(t, src, src+".orig")
			mustWrite(t, src, "swapped in")
			swap()
		}
		defer func() { beforeMove = nil }()
		n := emptyNode(testUUID)
		if err := n.SetFileFromPath(src, "move_file"); err != errNotInLocalPath {
			t.Fatalf("err %v, want %v", err, errNotInLocalPath)
		}
		if content(foreign) != "other node" || inode(t, foreign) != ino || present(dataFile(testUUID)) ||
			content(filepath.Join(dir+".orig", otherUUID+".data")) != "swapped in" {
			t.Errorf("foreign %q, data file present %v, moved back %q", content(foreign), present(dataFile(testUUID)),
				content(filepath.Join(dir+".orig", otherUUID+".data")))
		}
	})

	// the directory itself is still a directory, but a component above it now leads out of local_paths:
	// only the path of the opened descriptor shows that
	t.Run("directory moved out of local_paths", func(t *testing.T) {
		os.Remove(dataFile(testUUID))
		g := filepath.Join(real, "local", "g")
		moved := filepath.Join(real, "moved_g")
		gsrc := filepath.Join(g, "run", "m.txt")
		mustWrite(t, gsrc, "checked")
		fh, fi, err := openLocalPath(gsrc)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		mustRename(t, g, moved)
		mustLink(t, moved, g)
		if err := moveLocalFile(gsrc, dataFile(testUUID), fi); err != errNotInLocalPath {
			t.Errorf("err %v, want %v", err, errNotInLocalPath)
		}
		if present(dataFile(testUUID)) || content(filepath.Join(moved, "run", "m.txt")) != "checked" {
			t.Errorf("data file present %v, source %q", present(dataFile(testUUID)), content(filepath.Join(moved, "run", "m.txt")))
		}
	})
}

// keptSwapped: a keep_file node of local/<sub>/<name>, whose directory is then swapped for a symlink to
// outside/, which holds a file <name> with body
func keptSwapped(t *testing.T, f *fakeDB, real, sub, name, body string) *Node {
	outside := filepath.Join(real, "outside")
	mustWrite(t, filepath.Join(outside, name), body)
	dir := filepath.Join(real, "local", sub)
	mustWrite(t, filepath.Join(dir, name), "kept bytes")
	n := withFile(Node{Id: testUUID, Indexes: Indexes{}})
	n.File.Path = filepath.Join(dir, name)
	an := f.add(n)
	mustRename(t, dir, dir+".orig")
	mustLink(t, outside, dir)
	return an
}

// index creation on a kept file opens it through the checks (OpenFile): a swapped directory is refused,
// the file outside local_paths is not indexed
func TestIndexKeptFileChecked(t *testing.T) {
	_, real := importEnv(t)
	f := newFakeDB(t)
	f.noOpen()
	f.fakeLoad()
	keptSwapped(t, f, real, "kidx", "k.txt", "a\tb\n")
	for _, idx := range []struct{ typ, name string }{{"line", "line"}, {"column", "column1"}} {
		locker.IndexLockMgr.Add(testUUID, idx.name)
		defer locker.IndexLockMgr.Remove(testUUID, idx.name)
		AsyncIndexer(idx.typ, testUUID, 1, nil)
		info := locker.IndexLockMgr.Get(testUUID, idx.name)
		if info == nil || info.Error != fmt.Sprintf("(FileReader) cannot open the external file of node %s: %s", testUUID, errNotInLocalPath.Error()) {
			t.Errorf("%s: index lock %+v", idx.name, info)
		}
		if present(filepath.Join(getIndexPath(testUUID), idx.name+".idx")) {
			t.Errorf("%s: index written", idx.name)
		}
	}
}

// archive unpack of a kept file opens it through the checks: a swapped directory is refused; an unchanged
// kept tar is unpacked from the descriptor's name
func TestArchiveKeptFileChecked(t *testing.T) {
	_, real := importEnv(t)
	f := newFakeDB(t)
	f.noOpen()
	f.fakeLoad()
	keptSwapped(t, f, real, "karc", "a.tar", "not a tar")
	u := &user.User{Uuid: "u", Admin: true}
	_, err := CreateNodesFromArchive(u, map[string]string{"archive_format": "tar"}, file.FormFiles{}, testUUID)
	wantErr(t, "CreateNodesFromArchive", err, errNotInLocalPath.Error())

	// the descriptor's name works for the archive readers
	n := withFile(Node{Id: testUUID})
	n.File.Path = filepath.Join(real, "outside", "a.tar")
	conf.PATH_LOCAL = filepath.Join(real, "outside")
	mustWrite(t, n.File.Path, tarOf(t, "x.txt", "x bytes"))
	af, err := n.OpenFile()
	if err != nil {
		t.Fatal(err)
	}
	defer af.Close()
	files, dir, err := archive.FilesFromArchive("tar", fmt.Sprintf("/proc/self/fd/%d", af.Fd()))
	defer os.RemoveAll(dir)
	if err != nil || len(files) != 1 || content(files[0].Path) != "x bytes" {
		t.Errorf("FilesFromArchive = %+v, %v", files, err)
	}
}

// tarOf returns a tar holding one file name with body
func tarOf(t *testing.T, name, body string) string {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}
