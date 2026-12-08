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
// the node's data dir dir, where a rename cannot work.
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

// moveLocalImport moves the opened file li to dst (a path that must not
// exist yet). It opens the file's parent directory through the root, checks
// that the name there still is the opened file (device and inode, without
// following a symlink) and renames it with RENAME_NOREPLACE into a fresh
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
	if err = unix.Renameat2(pfd, base, unix.AT_FDCWD, tmp, unix.RENAME_NOREPLACE); err != nil {
		return err
	}

	moveBack := func(reason error) error {
		if berr := unix.Renameat2(unix.AT_FDCWD, tmp, pfd, base, unix.RENAME_NOREPLACE); berr != nil {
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
	if err = unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE); err != nil {
		return moveBack(err)
	}
	return nil
}
