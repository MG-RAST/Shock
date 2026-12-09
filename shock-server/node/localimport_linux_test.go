package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

// useRenameat2 replaces renameat2 for the test; calls records the flags of
// each call.
func useRenameat2(t *testing.T, fn func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error) {
	prev := renameat2
	renameat2 = fn
	t.Cleanup(func() { renameat2 = prev })
}

// unsupportedRenameat2 answers like a filesystem without RENAME_NOREPLACE.
func unsupportedRenameat2(errno error, calls *int) func(int, string, int, string, uint) error {
	return func(int, string, int, string, uint) error {
		*calls++
		return errno
	}
}

// Where RENAME_NOREPLACE works, both renames of move_file use it.
func TestMoveFileNativeNoReplace(t *testing.T) {
	base := importLayout(t)
	var flags []uint
	useRenameat2(t, func(od int, op string, nd int, np string, f uint) error {
		flags = append(flags, f)
		return unix.Renameat2(od, op, nd, np, f)
	})
	n := newImportNode(t)
	before := tempLeftovers(t)
	src := filepath.Join(base, "import/sub/f.txt")
	mustOK(t, n.SetFileFromPath(src, "move_file"))
	assert.Equal(t, []uint{unix.RENAME_NOREPLACE, unix.RENAME_NOREPLACE}, flags)
	got, err := os.ReadFile(n.ownDataPath())
	mustOK(t, err)
	assert.Equal(t, "good", string(got))
	_, err = os.Lstat(src)
	assert.True(t, errors.Is(err, os.ErrNotExist))
	assert.Equal(t, before, tempLeftovers(t))
}

// On a filesystem answering EINVAL or ENOSYS to RENAME_NOREPLACE (NFS, ZFS
// before 2.2, CIFS) move_file falls back to a checked plain rename.
func TestMoveFileNoReplaceUnsupported(t *testing.T) {
	for name, errno := range map[string]error{"EINVAL": unix.EINVAL, "ENOSYS": unix.ENOSYS} {
		t.Run(name, func(t *testing.T) {
			base := importLayout(t)
			calls := 0
			useRenameat2(t, unsupportedRenameat2(errno, &calls))
			n := newImportNode(t)
			before := tempLeftovers(t)
			src := filepath.Join(base, "import/sub/f.txt")
			mustOK(t, n.SetFileFromPath(src, "move_file"))
			assert.Equal(t, 2, calls)
			got, err := os.ReadFile(n.ownDataPath())
			mustOK(t, err)
			assert.Equal(t, "good", string(got))
			_, err = os.Lstat(src)
			assert.True(t, errors.Is(err, os.ErrNotExist))
			assert.Equal(t, before, tempLeftovers(t))
		})
	}
}

// The fallback does not replace an existing destination (also a dangling
// symlink), looked up relative to the destination directory descriptor.
func TestRenameNoReplaceFallbackExisting(t *testing.T) {
	calls := 0
	useRenameat2(t, unsupportedRenameat2(unix.EINVAL, &calls))
	dir := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o600))
	mustOK(t, os.WriteFile(filepath.Join(dir, "b"), []byte("b"), 0o600))
	mustOK(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "dangling")))
	d, err := os.Open(dir)
	mustOK(t, err)
	defer d.Close()
	fd := int(d.Fd())

	for _, dst := range []string{"b", "dangling"} {
		assert.ErrorIs(t, renameNoReplace(fd, "a", fd, dst), unix.EEXIST, dst)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	assert.Equal(t, "a", string(got))
	got, _ = os.ReadFile(filepath.Join(dir, "b"))
	assert.Equal(t, "b", string(got))
	_, err = os.Lstat(filepath.Join(dir, "missing"))
	assert.True(t, errors.Is(err, os.ErrNotExist))

	mustOK(t, renameNoReplace(fd, "a", fd, "c"))
	got, _ = os.ReadFile(filepath.Join(dir, "c"))
	assert.Equal(t, "a", string(got))

	// other errors are returned without a plain rename
	useRenameat2(t, unsupportedRenameat2(unix.EXDEV, &calls))
	assert.ErrorIs(t, renameNoReplace(fd, "c", fd, "d"), unix.EXDEV)
	_, err = os.Lstat(filepath.Join(dir, "c"))
	assert.NoError(t, err)
}

// With the fallback, the name swapped before the rename is still detected by
// the inode checks and moved back.
func TestMoveFileNoReplaceUnsupportedSwapped(t *testing.T) {
	base := importLayout(t)
	calls := 0
	useRenameat2(t, unsupportedRenameat2(unix.EINVAL, &calls))
	n := newImportNode(t)
	before := tempLeftovers(t)
	src := filepath.Join(base, "import/sub/f.txt")
	localImportMoveHook = func() {
		mustOK(t, os.Rename(src, src+".orig"))
		mustOK(t, os.Symlink(filepath.Join(base, "secret/f.txt"), src))
	}
	assert.Error(t, n.SetFileFromPath(src, "move_file"))
	_, err := os.Lstat(n.ownDataPath())
	assert.True(t, errors.Is(err, os.ErrNotExist), "no data file")
	fi, err := os.Lstat(src)
	mustOK(t, err)
	assert.True(t, fi.Mode()&os.ModeSymlink != 0, "the swapped-in symlink is back")
	got, _ := os.ReadFile(src + ".orig")
	assert.Equal(t, "good", string(got))
	assert.Equal(t, before, tempLeftovers(t))
}

// move_file is refused with the device message when PATH_DATA/temp, which
// the first rename targets, is on another device than the file, even if the
// node's dir is on the same one.
func TestMoveFileTempOnOtherDevice(t *testing.T) {
	base := importLayout(t)
	var want unix.Stat_t
	mustOK(t, unix.Stat(base, &want))
	other := ""
	for _, cand := range []string{"/dev/shm", "/var/tmp", os.Getenv("HOME")} {
		var st unix.Stat_t
		if cand == "" || unix.Stat(cand, &st) != nil || st.Dev == want.Dev {
			continue
		}
		if d, err := os.MkdirTemp(cand, "shock-move-"); err == nil {
			other = d
			break
		}
	}
	if other == "" {
		t.Skip("no writable directory on another device")
	}
	t.Cleanup(func() { os.RemoveAll(other) })

	oldData := conf.PATH_DATA
	conf.PATH_DATA = filepath.Join(base, "data")
	t.Cleanup(func() { conf.PATH_DATA = oldData })
	mustOK(t, os.MkdirAll(conf.PATH_DATA, 0o700))
	mustOK(t, os.Symlink(other, filepath.Join(conf.PATH_DATA, "temp")))

	n := newImportNode(t)
	src := filepath.Join(base, "import/sub/f.txt")
	err := n.SetFileFromPath(src, "move_file")
	assert.ErrorContains(t, err, "different device")
	got, _ := os.ReadFile(src)
	assert.Equal(t, "good", string(got), "the file stays")
}
