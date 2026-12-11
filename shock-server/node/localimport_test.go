package node

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// importLayout creates below a temp dir
//
//	import/            the configured local_paths entry
//	import/sub/f.txt   "good"
//	secret/f.txt       "secret" (outside of local_paths)
//	secret/sub/f.txt   "secret" (same relative name as import/sub/f.txt)
//
// sets local_paths to import and returns the temp dir.
func importLayout(t *testing.T) (base string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	mustOK(t, err)
	for rel, content := range map[string]string{
		"import/sub/f.txt": "good",
		"secret/f.txt":     "secret",
		"secret/sub/f.txt": "secret",
	} {
		p := filepath.Join(base, rel)
		mustOK(t, os.MkdirAll(filepath.Dir(p), 0o700))
		mustOK(t, os.WriteFile(p, []byte(content), 0o600))
	}
	oldLocal := conf.PATH_LOCAL
	conf.PATH_LOCAL = filepath.Join(base, "import")
	mustOK(t, os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0o700))
	t.Cleanup(func() {
		conf.PATH_LOCAL = oldLocal
		localImportOpenHook = nil
		localImportMoveHook = nil
	})
	return base
}

func readAllClose(t *testing.T, f io.ReadCloser) string {
	t.Helper()
	b, err := io.ReadAll(f)
	f.Close()
	mustOK(t, err)
	return string(b)
}

// needMove skips move_file tests where move_file is not supported.
func needMove(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("move_file needs Linux")
	}
}

// newImportNode returns a node with its directories, not stored anywhere.
func newImportNode(t *testing.T) *Node {
	t.Helper()
	n := New("")
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	return n
}

// tempLeftovers lists what an import left in PATH_DATA/temp.
func tempLeftovers(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(conf.PATH_DATA, "temp"))
	mustOK(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestOpenLocalImportReadsInsideRoot(t *testing.T) {
	base := importLayout(t)
	f, err := openLocalImport(filepath.Join(base, "import/sub/f.txt"), conf.PATH_LOCAL)
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, f))
}

// A directory component replaced by a symlink between the path check and the
// open must not redirect the open out of the configured directory.
func TestOpenLocalImportDirSwappedAfterCheck(t *testing.T) {
	for name, target := range map[string]func(base string) string{
		"absolute symlink": func(base string) string { return filepath.Join(base, "secret") },
		"relative symlink": func(base string) string { return "../secret" },
	} {
		t.Run(name, func(t *testing.T) {
			base := importLayout(t)
			sub := filepath.Join(base, "import/sub")
			localImportOpenHook = func(string) {
				mustOK(t, os.Rename(sub, sub+".orig"))
				mustOK(t, os.Symlink(target(base), sub))
			}
			f, err := openLocalImport(filepath.Join(sub, "f.txt"), conf.PATH_LOCAL)
			if err == nil {
				t.Fatalf("swapped directory followed, read %q", readAllClose(t, f))
			}
		})
	}
}

// The final component replaced by a symlink leading out between the check and
// the open is refused as well.
func TestOpenLocalImportFinalSymlinkSwappedAfterCheck(t *testing.T) {
	base := importLayout(t)
	p := filepath.Join(base, "import/sub/f.txt")
	localImportOpenHook = func(string) {
		mustOK(t, os.Remove(p))
		mustOK(t, os.Symlink(filepath.Join(base, "secret/f.txt"), p))
	}
	f, err := openLocalImport(p, conf.PATH_LOCAL)
	if err == nil {
		t.Fatalf("swapped symlink followed, read %q", readAllClose(t, f))
	}
}

func TestOpenLocalImportEscapingSymlinkRefused(t *testing.T) {
	base := importLayout(t)
	link := filepath.Join(base, "import/out")
	mustOK(t, os.Symlink(filepath.Join(base, "secret/f.txt"), link))
	_, err := openLocalImport(link, conf.PATH_LOCAL)
	assert.Error(t, err)
}

// Absolute symlinks inside the configured directory and a configured
// directory given through a symlink keep working, as before os.Root.
func TestOpenLocalImportAbsoluteSymlinkInsideRoot(t *testing.T) {
	base := importLayout(t)
	link := filepath.Join(base, "import/inlink")
	mustOK(t, os.Symlink(filepath.Join(base, "import/sub/f.txt"), link))
	f, err := openLocalImport(link, conf.PATH_LOCAL)
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, f))

	mustOK(t, os.Symlink(filepath.Join(base, "import"), filepath.Join(base, "alias")))
	conf.PATH_LOCAL = filepath.Join(base, "alias")
	f, err = openLocalImport(filepath.Join(base, "alias/sub/f.txt"), conf.PATH_LOCAL)
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, f))
}

func TestOpenLocalImportFIFORefused(t *testing.T) {
	base := importLayout(t)
	fifo := filepath.Join(base, "import/fifo")
	mustOK(t, syscall.Mkfifo(fifo, 0o600))
	done := make(chan error, 1)
	go func() {
		f, err := openLocalImport(fifo, conf.PATH_LOCAL)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, errNotRegular)
	case <-time.After(10 * time.Second):
		// unblock the open so the goroutine ends
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("opening a FIFO hangs")
	}
}

func TestSetFileFromPathCopyFile(t *testing.T) {
	base := importLayout(t)
	n := newImportNode(t)
	before := tempLeftovers(t)
	src := filepath.Join(base, "import/sub/f.txt")
	mustOK(t, n.SetFileFromPath(src, "copy_file"))
	assert.Equal(t, "", n.File.Path)
	assert.Equal(t, "f.txt", n.File.Name)
	assert.Equal(t, int64(4), n.File.Size)
	assert.NotEmpty(t, n.File.Checksum["md5"])
	got, err := os.ReadFile(n.ownDataPath())
	mustOK(t, err)
	assert.Equal(t, "good", string(got))
	_, err = os.Stat(src)
	assert.NoError(t, err, "copy_file keeps the source")
	assert.Equal(t, before, tempLeftovers(t), "no temporary file left")
}

func TestSetFileFromPathMoveFile(t *testing.T) {
	needMove(t)
	base := importLayout(t)
	n := newImportNode(t)
	before := tempLeftovers(t)
	src := filepath.Join(base, "import/sub/f.txt")
	mustOK(t, n.SetFileFromPath(src, "move_file"))
	assert.Equal(t, "", n.File.Path)
	assert.Equal(t, "f.txt", n.File.Name)
	assert.Equal(t, int64(4), n.File.Size)
	assert.NotEmpty(t, n.File.Checksum["md5"])
	got, err := os.ReadFile(n.ownDataPath())
	mustOK(t, err)
	assert.Equal(t, "good", string(got))
	_, err = os.Lstat(src)
	assert.True(t, errors.Is(err, os.ErrNotExist), "move_file removes the source")
	assert.Equal(t, before, tempLeftovers(t), "no temporary directory left")
}

func TestLocalImportSameDevice(t *testing.T) {
	needMove(t)
	base := importLayout(t)
	li, err := openLocalImportAt(filepath.Join(base, "import/sub/f.txt"), conf.PATH_LOCAL)
	mustOK(t, err)
	defer li.Close()
	assert.NoError(t, li.sameDevice(filepath.Join(base, "import")))
	// /proc is never on the device of a temp dir
	assert.Error(t, li.sameDevice("/proc"))
}

// The name replaced (by another file or a symlink) between the check and the
// rename: what was renamed is moved back and the import fails.
func TestSetFileFromPathMoveFileSwappedBeforeRename(t *testing.T) {
	needMove(t)
	for name, swap := range map[string]func(t *testing.T, base, p string){
		"other file": func(t *testing.T, base, p string) {
			mustOK(t, os.WriteFile(p, []byte("other"), 0o600))
		},
		"symlink": func(t *testing.T, base, p string) {
			mustOK(t, os.Symlink(filepath.Join(base, "secret/f.txt"), p))
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := importLayout(t)
			n := newImportNode(t)
			before := tempLeftovers(t)
			src := filepath.Join(base, "import/sub/f.txt")
			localImportMoveHook = func() {
				mustOK(t, os.Rename(src, src+".orig"))
				swap(t, base, src)
			}
			err := n.SetFileFromPath(src, "move_file")
			assert.Error(t, err)
			_, serr := os.Lstat(n.ownDataPath())
			assert.True(t, errors.Is(serr, os.ErrNotExist), "no data file")
			fi, lerr := os.Lstat(src)
			mustOK(t, lerr) // the swapped-in entry is back in place
			if name == "symlink" {
				assert.True(t, fi.Mode()&os.ModeSymlink != 0)
			} else {
				got, _ := os.ReadFile(src)
				assert.Equal(t, "other", string(got))
			}
			got, _ := os.ReadFile(src + ".orig")
			assert.Equal(t, "good", string(got), "the original file is untouched")
			got, _ = os.ReadFile(filepath.Join(base, "secret/f.txt"))
			assert.Equal(t, "secret", string(got))
			assert.Equal(t, before, tempLeftovers(t), "no temporary directory left")
		})
	}
}

// keep_file: the kept file is opened through local_paths on every read; a
// directory component swapped for a symlink after the import is refused.
func TestKeepFileReadAfterComponentSwap(t *testing.T) {
	base := importLayout(t)
	n := newImportNode(t)
	src := filepath.Join(base, "import/sub/f.txt")
	mustOK(t, n.SetFileFromPath(src, "keep_file"))
	assert.Equal(t, src, n.File.Path)

	r, err := n.FileReader()
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, r.(io.ReadCloser)))

	sub := filepath.Join(base, "import/sub")
	mustOK(t, os.Rename(sub, sub+".orig"))
	mustOK(t, os.Symlink(filepath.Join(base, "secret"), sub))
	r, err = n.FileReader()
	if err == nil {
		t.Fatalf("kept file read through a swapped directory: %q", readAllClose(t, r.(io.ReadCloser)))
	}
	f, err := n.OpenLocalData()
	if err == nil {
		t.Fatalf("OpenLocalData read through a swapped directory: %q", readAllClose(t, f))
	}
}

// A kept file whose name is not <uuid>.data downloads (FMOpen derived a node
// id from the base name); File.Name is the base name of the requested path.
func TestKeepFileNonUUIDNameReads(t *testing.T) {
	base := importLayout(t)
	n := newImportNode(t)
	target := filepath.Join(base, "import/sub/f.txt")
	alias := filepath.Join(base, "import/foo.txt")
	mustOK(t, os.Symlink(target, alias))
	mustOK(t, n.SetFileFromPath(alias, "keep_file"))
	assert.Equal(t, target, n.File.Path, "the resolved path is kept")
	assert.Equal(t, "foo.txt", n.File.Name)
	mustOK(t, os.Remove(alias))

	r, err := n.FileReader()
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, r.(io.ReadCloser)))

	// imports switched off: the kept file is no longer readable
	conf.PATH_LOCAL = ""
	_, err = n.FileReader()
	assert.Error(t, err)
}

func TestKeepFileRefusesDataFileNames(t *testing.T) {
	base := importLayout(t)
	n := newImportNode(t)
	u := "0123abcd-0000-4000-8000-0123456789ab"
	for _, rel := range []string{
		"import/" + u + ".data",
		"import/" + u + "/" + u + ".data",
	} {
		p := filepath.Join(base, rel)
		mustOK(t, os.MkdirAll(filepath.Dir(p), 0o700))
		mustOK(t, os.WriteFile(p, []byte("x"), 0o600))
		assert.Error(t, n.SetFileFromPath(p, "keep_file"), rel)
		assert.Equal(t, "", n.File.Path)
	}
	// copy_file of such a name is fine
	assert.NoError(t, n.SetFileFromPath(filepath.Join(base, "import/"+u+"/"+u+".data"), "copy_file"))

	// <name>/<name>.data with a name that is not a uuid is not a Shock data
	// file (dataOwner, the rule of the 2021 servers): kept in place and read
	// through local_paths
	k := newImportNode(t)
	p := filepath.Join(base, "import/abcdef/abcdef.data")
	mustOK(t, os.MkdirAll(filepath.Dir(p), 0o700))
	mustOK(t, os.WriteFile(p, []byte("kept"), 0o600))
	mustOK(t, k.SetFileFromPath(p, "keep_file"))
	assert.True(t, k.keptFile())
	assert.Equal(t, p, k.FilePath())
	r, err := k.FileReader()
	mustOK(t, err)
	assert.Equal(t, "kept", readAllClose(t, r.(io.ReadCloser)))
}

// Copy nodes point file.path at the data file of another node: read through
// FilePath as before, also with path uploads switched off.
func TestFileReaderCopyPathUnchanged(t *testing.T) {
	importLayout(t)
	conf.PATH_LOCAL = ""
	src := newImportNode(t)
	mustOK(t, os.WriteFile(src.ownDataPath(), []byte("data"), 0o600))
	cp := newImportNode(t)
	cp.File.Path = src.ownDataPath()
	assert.False(t, cp.keptFile())
	r, err := cp.FileReader()
	mustOK(t, err)
	assert.Equal(t, "data", readAllClose(t, r.(io.ReadCloser)))
}

// unpack_node of a kept archive unpacks the file opened through local_paths,
// and fails once a directory component leads out of local_paths.
func TestKeepFileArchiveUnpack(t *testing.T) {
	base := importLayout(t)
	useLogger()
	tarPath := filepath.Join(base, "import/sub/a.tar")
	f, err := os.Create(tarPath)
	mustOK(t, err)
	tw := tar.NewWriter(f)
	mustOK(t, tw.WriteHeader(&tar.Header{Name: "in.txt", Mode: 0o600, Size: 6, Typeflag: tar.TypeReg}))
	_, err = tw.Write([]byte("inside"))
	mustOK(t, err)
	mustOK(t, tw.Close())
	mustOK(t, f.Close())

	s, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-0000000keeptar")
	n := newImportNode(t)
	n.Acl.SetOwner("me")
	mustOK(t, n.SetFileFromPath(tarPath, "keep_file"))
	mustOK(t, s.Upsert(n))
	me := &user.User{Uuid: "me"}

	nodes, err := CreateNodesFromArchiveFor(me, nil, map[string]string{"archive_format": "tar"}, nil, n.Id)
	mustOK(t, err)
	if assert.Len(t, nodes, 1) {
		t.Cleanup(func() { os.RemoveAll(nodes[0].Path()) })
		got, rerr := os.ReadFile(nodes[0].ownDataPath())
		mustOK(t, rerr)
		assert.Equal(t, "inside", string(got))
	}

	sub := filepath.Join(base, "import/sub")
	mustOK(t, os.Rename(sub, sub+".orig"))
	mustOK(t, os.Symlink(filepath.Join(base, "secret"), sub))
	mustOK(t, os.Rename(filepath.Join(sub+".orig", "a.tar"), filepath.Join(base, "secret/a.tar")))
	_, err = CreateNodesFromArchiveFor(me, nil, map[string]string{"archive_format": "tar"}, nil, n.Id)
	assert.Error(t, err)
}

// runIndexer runs AsyncIndexer for idxType of node id and returns the error
// it recorded in the index lock ("" on success).
func runIndexer(id, idxType string) string {
	locker.IndexLockMgr.Add(id, idxType)
	AsyncIndexer(idxType, id, 0, nil)
	defer locker.IndexLockMgr.Remove(id, idxType)
	if info := locker.IndexLockMgr.Get(id, idxType); info != nil {
		if info.Error == "" {
			return "not finished"
		}
		return info.Error
	}
	return ""
}

// keep_file through a local_paths entry that is a symlink stores the
// resolved path; the node stays readable, indexable and copyable (the stored
// path used to fail the lexical check against the configured entry).
func TestKeepFileThroughSymlinkedRoot(t *testing.T) {
	base := importLayout(t)
	useLogger()
	mustOK(t, os.Symlink(filepath.Join(base, "import"), filepath.Join(base, "alias")))
	conf.PATH_LOCAL = filepath.Join(base, "alias")
	s, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-00000keeplnk")

	n := newImportNode(t)
	n.Acl.SetOwner("me")
	mustOK(t, n.SetFileFromPath(filepath.Join(base, "alias/sub/f.txt"), "keep_file"))
	assert.Equal(t, filepath.Join(base, "import/sub/f.txt"), n.File.Path)
	mustOK(t, s.Upsert(n))

	r, err := n.FileReader()
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, r.(io.ReadCloser)))
	f, err := n.OpenLocalData()
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, f))

	assert.Equal(t, "", runIndexer(n.Id, "line"))
	_, err = os.Stat(filepath.Join(n.IndexPath(), "line.idx"))
	assert.NoError(t, err, "line index built")

	cp := newImportNode(t)
	mustOK(t, s.Upsert(cp))
	mustOK(t, cp.Update(map[string]string{"copy_data": n.Id}, file.FormFiles{}, true))
	assert.Equal(t, n.File.Path, cp.File.Path)
	r, err = cp.FileReader()
	mustOK(t, err)
	assert.Equal(t, "good", readAllClose(t, r.(io.ReadCloser)))
}

// fakeTool puts an executable shell script named name with body on PATH.
func fakeTool(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// swapSub replaces import/sub by a symlink to secret, so that
// import/sub/<name> leads to secret/<name>.
func swapSub(t *testing.T, base string) {
	t.Helper()
	sub := filepath.Join(base, "import/sub")
	mustOK(t, os.Rename(sub, sub+".orig"))
	mustOK(t, os.Symlink(filepath.Join(base, "secret"), sub))
}

// keepNode imports import/sub/<name> with keep_file into a stored node.
func keepNode(t *testing.T, s *memStore, base, name, content string) *Node {
	t.Helper()
	p := filepath.Join(base, "import/sub", name)
	mustOK(t, os.WriteFile(p, []byte(content), 0o600))
	mustOK(t, os.WriteFile(filepath.Join(base, "secret", name), []byte("secret"), 0o600))
	n := newImportNode(t)
	mustOK(t, n.SetFileFromPath(p, "keep_file"))
	mustOK(t, s.Upsert(n))
	return n
}

// S3Upload hands a kept file to the upload script as descriptor 3 opened
// through local_paths; after a directory component is swapped for a symlink
// leading out, nothing is uploaded.
func TestS3UploadKeptFile(t *testing.T) {
	base := importLayout(t)
	useLogger()
	s, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-00000keeps3u")
	out := filepath.Join(t.TempDir(), "uploaded")
	t.Setenv("FAKE_S3_OUT", out)
	fakeTool(t, "boto-s3-upload.py", `for a in "$@"; do case "$a" in --filepath=*) f="${a#--filepath=}";; esac; done
echo "$f" > "$FAKE_S3_OUT.arg"
cat "$f" > "$FAKE_S3_OUT" || exit 1
printf '%d %s\n' $(wc -c < "$FAKE_S3_OUT") $(md5sum < "$FAKE_S3_OUT" | cut -d' ' -f1)
`)
	n := keepNode(t, s, base, "up.txt", "kept")
	loc := &conf.LocationConfig{ID: "s3", Bucket: "b", Region: "r", URL: "http://s3"}

	err, verified := S3Upload(n.Id, n, loc)
	mustOK(t, err)
	assert.True(t, verified)
	got, _ := os.ReadFile(out)
	assert.Equal(t, "kept", string(got))
	arg, _ := os.ReadFile(out + ".arg")
	assert.Equal(t, "/dev/fd/3\n", string(arg))

	mustOK(t, os.Remove(out))
	swapSub(t, base)
	err, verified = S3Upload(n.Id, n, loc)
	assert.Error(t, err)
	assert.False(t, verified)
	got, _ = os.ReadFile(out)
	assert.NotContains(t, string(got), "secret")
}

// A bai index of a kept file is refused without running samtools on the path.
func TestBamIndexKeptFileRefused(t *testing.T) {
	base := importLayout(t)
	useLogger()
	s, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-00000keepbai")
	ran := filepath.Join(t.TempDir(), "ran")
	t.Setenv("FAKE_SAMTOOLS_RAN", ran)
	fakeTool(t, "samtools", `echo "$@" >> "$FAKE_SAMTOOLS_RAN"`+"\n")
	n := keepNode(t, s, base, "a.bam", "bam")
	assert.Equal(t, ErrKeptFileBam.Error(), runIndexer(n.Id, "bai"))
	_, err := os.Stat(ran)
	assert.True(t, os.IsNotExist(err), "samtools not run")
}

// StatLocalData (versions upgrade) stats a kept file through local_paths
// and fails once a directory component leads out of it.
func TestStatLocalDataKeptFile(t *testing.T) {
	base := importLayout(t)
	s, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-00000keepsta")
	n := keepNode(t, s, base, "st.txt", "sixsix")
	fi, err := n.StatLocalData()
	mustOK(t, err)
	assert.Equal(t, int64(6), fi.Size())
	swapSub(t, base)
	fi, err = n.StatLocalData()
	if err == nil {
		t.Fatalf("stat through a swapped directory: size %d", fi.Size())
	}
}
