package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"golang.org/x/sys/unix"
)

// sameDevice refuses a move_file import whose file is not on the device of
// the directory dir it is renamed into, where a rename cannot work.
func (li *localImport) sameDevice(dir string) error {
	var src, dst unix.Stat_t
	if err := unix.Fstat(int(li.f.Fd()), &src); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = unix.Fstat(int(d.Fd()), &dst); err != nil {
		return err
	}
	if src.Dev != dst.Dev {
		return errors.New("Will not be able to rename file because data input file is on a different device than Shock data directory, try copy_file action instead.")
	}
	return nil
}

// renameat2 is unix.Renameat2; replaced in tests.
var renameat2 = unix.Renameat2

// renameNoReplace renames oldpath (relative to olddirfd) to newpath (relative
// to newdirfd) with RENAME_NOREPLACE. Filesystems without RENAME_NOREPLACE
// (the NFS client, ZFS before 2.2, CIFS) answer EINVAL or ENOSYS; then it
// checks that newpath does not exist, without following a symlink and
// relative to newdirfd, and does a plain renameat. moveLocalImport checks
// the inode of what arrived either way.
func renameNoReplace(olddirfd int, oldpath string, newdirfd int, newpath string) error {
	err := renameat2(olddirfd, oldpath, newdirfd, newpath, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	var st unix.Stat_t
	if serr := unix.Fstatat(newdirfd, newpath, &st, unix.AT_SYMLINK_NOFOLLOW); serr == nil {
		return unix.EEXIST
	} else if !errors.Is(serr, unix.ENOENT) {
		return serr
	}
	return unix.Renameat(olddirfd, oldpath, newdirfd, newpath)
}

// moveLocalImport moves the opened file li to dst (a path that must not
// exist yet). It opens the file's parent directory through the root, checks
// that the name there still is the opened file (device and inode, without
// following a symlink) and renames it with renameNoReplace into a fresh
// directory under PATH_DATA/temp. If what arrived there is not that file (it
// was replaced between the check and the rename) it is moved back, again
// without replacing anything, and the import fails; otherwise it is renamed
// to dst. If the move back fails, the file is left where it is and logged.
func moveLocalImport(li *localImport, dst string) (err error) {
	var want unix.Stat_t
	if err = unix.Fstat(int(li.f.Fd()), &want); err != nil {
		return err
	}
	parent, err := li.root.Open(filepath.Dir(li.rel))
	if err != nil {
		return err
	}
	defer parent.Close()
	pfd := int(parent.Fd())
	base := filepath.Base(li.rel)

	var cur unix.Stat_t
	if err = unix.Fstatat(pfd, base, &cur, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if cur.Dev != want.Dev || cur.Ino != want.Ino {
		return fmt.Errorf("%s changed while it was imported", li.resolved)
	}

	tmpDir, err := os.MkdirTemp(filepath.Join(conf.PATH_DATA, "temp"), "move-")
	if err != nil {
		return err
	}
	tmp := filepath.Join(tmpDir, "data")
	defer os.Remove(tmpDir) // fails, and keeps the dir, if a file is left in it

	if localImportMoveHook != nil {
		localImportMoveHook()
	}
	if err = renameNoReplace(pfd, base, unix.AT_FDCWD, tmp); err != nil {
		return err
	}

	moveBack := func(reason error) error {
		if berr := renameNoReplace(unix.AT_FDCWD, tmp, pfd, base); berr != nil {
			logger.Errorf("(moveLocalImport) cannot move %s back to %s (%s), it stays at %s: %s", base, li.resolved, reason.Error(), tmp, berr.Error())
			return fmt.Errorf("%s; moving it back failed, it was left at %s", reason.Error(), tmp)
		}
		return reason
	}

	var got unix.Stat_t
	if err = unix.Lstat(tmp, &got); err != nil {
		return moveBack(err)
	}
	if got.Dev != want.Dev || got.Ino != want.Ino || got.Mode&unix.S_IFMT != unix.S_IFREG {
		return moveBack(fmt.Errorf("%s changed while it was imported", li.resolved))
	}
	if err = renameNoReplace(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dst); err != nil {
		return moveBack(err)
	}
	return nil
}

// moveBackLocalImport moves the data file from, which moveLocalImport moved
// there from li, back to its name in its original directory (opened again
// through the root), without replacing anything. If that fails (the name was
// taken meanwhile), the file stays at from and both paths are logged.
func moveBackLocalImport(li *localImport, from string) error {
	parent, err := li.root.Open(filepath.Dir(li.rel))
	if err == nil {
		err = renameNoReplace(unix.AT_FDCWD, from, int(parent.Fd()), filepath.Base(li.rel))
		parent.Close()
	}
	if err != nil {
		logger.Errorf("(moveBackLocalImport) cannot move %s back to %s, it stays at %s: %s", from, li.resolved, from, err.Error())
	}
	return err
}
