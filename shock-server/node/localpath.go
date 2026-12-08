package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"golang.org/x/sys/unix"
)

var (
	errLocalPathsNotConfigured = errors.New("local files path uploads must be configured. Please contact your Shock administrator")
	errNotInLocalPath          = errors.New("file not in local files path. Please contact your Shock administrator")
)

// localRoot is one usable entry of local_paths: as configured (cleaned) and with symlinks resolved
type localRoot struct {
	clean, real string
}

// localRoots returns the usable entries of the comma-separated local_paths: absolute, non-empty and an
// existing directory. Other entries are ignored.
func localRoots(cfg string) (roots []localRoot) {
	for _, e := range strings.Split(cfg, ",") {
		e = strings.TrimSpace(e)
		if e == "" || !filepath.IsAbs(e) {
			continue
		}
		c := filepath.Clean(e)
		r, err := filepath.EvalSymlinks(c)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(r); err != nil || !fi.IsDir() {
			continue
		}
		roots = append(roots, localRoot{clean: c, real: r})
	}
	return
}

// inside reports whether p lies strictly below dir (both clean and absolute)
func inside(p, dir string) bool {
	if dir == string(filepath.Separator) {
		return p != dir
	}
	return strings.HasPrefix(p, dir+string(filepath.Separator))
}

// shockOwned returns why the resolved path p must not be imported, or "": it lies inside PATH_DATA or
// PATH_CACHE (symlinks resolved; deleting or evicting a node removes files there, and other nodes' data
// is not readable by path).
func shockOwned(p string) string {
	for _, d := range []struct{ name, dir string }{{"data_path", conf.PATH_DATA}, {"cache_path", conf.PATH_CACHE}} {
		if d.dir == "" {
			continue
		}
		r, err := filepath.EvalSymlinks(filepath.Clean(d.dir))
		if err != nil {
			r = filepath.Clean(d.dir)
		}
		if inside(p, r) {
			return "inside " + d.name + " " + r
		}
	}
	return ""
}

// inLocalRoot reports whether the clean path c lies below one entry of local_paths (roots), as configured or
// with symlinks resolved
func inLocalRoot(c string, roots []localRoot) bool {
	for _, r := range roots {
		if inside(c, r.clean) || inside(c, r.real) {
			return true
		}
	}
	return false
}

// checkLocalPath returns the path with symlinks resolved if p is a regular file below one entry of local_paths,
// both as given (after Clean; below the entry as configured or with its symlinks resolved, as keep_file
// stores it) and after resolving symlinks in p and in the entry, and the resolved path is not Shock's own
// (shockOwned). Every refusal returns errNotInLocalPath (details only in the log), so a client learns nothing
// about files outside local_paths.
func checkLocalPath(p string) (string, error) {
	roots := localRoots(conf.PATH_LOCAL)
	if len(roots) == 0 {
		return "", errLocalPathsNotConfigured
	}
	if p == "" || !filepath.IsAbs(p) {
		return "", errNotInLocalPath
	}
	c := filepath.Clean(p)
	if !inLocalRoot(c, roots) {
		return "", errNotInLocalPath
	}
	real, err := filepath.EvalSymlinks(c)
	if err != nil {
		logger.Infof("(checkLocalPath) %s refused: %s", c, err.Error())
		return "", errNotInLocalPath
	}
	if why := localPathRefused(real, roots); why != "" {
		logger.Infof("(checkLocalPath) %s refused: resolves to %s, %s", c, real, why)
		return "", errNotInLocalPath
	}
	fi, err := os.Lstat(real)
	if err != nil || !fi.Mode().IsRegular() {
		logger.Infof("(checkLocalPath) %s refused: %s is not a regular file", c, real)
		return "", errNotInLocalPath
	}
	return real, nil
}

// localPathRefused returns why the resolved path real must not be imported, or "": it is not below an entry
// of local_paths (roots, symlinks resolved), or it is shockOwned
func localPathRefused(real string, roots []localRoot) string {
	for _, r := range roots {
		if inside(real, r.real) {
			return shockOwned(real)
		}
	}
	return "outside local_paths"
}

// openLocalPath opens real, a path checkLocalPath returned, for reading and checks the file it got: the path
// may have changed since the check (a directory component or the file swapped for a symlink, a FIFO or
// another file). The last component is not followed (O_NOFOLLOW), a FIFO or device does not block the open
// (O_NONBLOCK), fstat must show a regular file, and the path of the descriptor (/proc/self/fd/N, symlinks
// resolved by the kernel) must pass checkLocalPath's rules again (localPathRefused) and must not be deleted.
// fi is the descriptor's fstat. Callers read through f, never through the path. A refusal returns
// errNotInLocalPath (details in the log), a failed open (missing file) the open error.
func openLocalPath(real string) (f *os.File, fi os.FileInfo, err error) {
	f, err = os.OpenFile(real, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if pe, ok := err.(*os.PathError); ok && pe.Err == syscall.ELOOP {
			logger.Infof("(openLocalPath) %s refused: it is a symlink now", real)
			return nil, nil, errNotInLocalPath
		}
		return nil, nil, err
	}
	refuse := func(why string) (*os.File, os.FileInfo, error) {
		f.Close()
		logger.Infof("(openLocalPath) %s refused: %s", real, why)
		return nil, nil, errNotInLocalPath
	}
	if fi, err = f.Stat(); err != nil {
		return refuse(err.Error())
	}
	if !fi.Mode().IsRegular() {
		return refuse("not a regular file")
	}
	opened, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return refuse(err.Error())
	}
	if strings.HasSuffix(opened, " (deleted)") {
		return refuse("opened " + opened)
	}
	if why := localPathRefused(opened, localRoots(conf.PATH_LOCAL)); why != "" {
		return refuse("opened " + opened + ", " + why)
	}
	return f, fi, nil
}

// keptOutsideLogged makes openKeptFile log its first unchecked open only (once per process)
var keptOutsideLogged sync.Once

// openKeptFile opens p, the file.path of a keep_file node (stored with symlinks resolved), for reading. A path
// below an entry of local_paths is checked like the import (checkLocalPath, openLocalPath). A path below no
// entry (kept under other local_paths, or with local_paths unset) is opened as before the check existed,
// with the last component not followed, a FIFO not blocking and fstat showing a regular file; the first such
// open is logged as a warning. A missing file returns the open (or lstat) error, e.g. no such file or
// directory; any other refusal errNotInLocalPath.
func openKeptFile(id, p string) (*os.File, error) {
	c := filepath.Clean(p)
	if !inLocalRoot(c, localRoots(conf.PATH_LOCAL)) {
		keptOutsideLogged.Do(func() {
			logger.Errorf("(openKeptFile) warning: node %s: kept file outside local_paths opened without the local_paths check (logged once per process; other nodes may follow)", id)
		})
		f, err := os.OpenFile(c, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			f.Close()
			logger.Infof("(openKeptFile) node %s: %s refused: not a regular file", id, c)
			return nil, errNotInLocalPath
		}
		return f, nil
	}
	real, err := checkLocalPath(c)
	if err != nil {
		if _, lerr := os.Lstat(c); os.IsNotExist(lerr) {
			return nil, lerr
		}
		return nil, err
	}
	f, _, err := openLocalPath(real)
	return f, err
}

// beforeMove runs in moveLocalFile between the check of the source name and the rename; nil in production (a
// test seam)
var beforeMove func()

// renameat2 is unix.Renameat2 (a test seam)
var renameat2 = unix.Renameat2

// renameNoReplace renames oldpath (relative to olddirfd) to newpath (relative to newdirfd), never replacing
// an existing newpath (RENAME_NOREPLACE). A filesystem or kernel without RENAME_NOREPLACE (EINVAL: e.g. NFS,
// ZFS before 2.2; ENOSYS: Linux before 3.15) gets the same check, not atomic: newpath must not exist, then a
// plain rename.
func renameNoReplace(olddirfd int, oldpath string, newdirfd int, newpath string) error {
	err := renameat2(olddirfd, oldpath, newdirfd, newpath, unix.RENAME_NOREPLACE)
	if err == unix.EINVAL || err == unix.ENOSYS {
		var st unix.Stat_t
		if lerr := unix.Fstatat(newdirfd, newpath, &st, unix.AT_SYMLINK_NOFOLLOW); lerr != unix.ENOENT {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EEXIST}
		}
		err = unix.Renameat(olddirfd, oldpath, newdirfd, newpath)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// moveLocalFile renames src, opened and checked by openLocalPath (fi), to dst (move_file). The directory of
// src is opened (its last component not followed) and its descriptor's path (/proc/self/fd/N) must pass
// checkLocalPath's rules for src's name in it; all later steps use that descriptor, so a parent directory
// swapped meanwhile changes nothing. Right before the rename the name in that directory must still be the
// opened file; the rename replaces nothing, and afterwards dst must be that file and regular. Otherwise the
// file at dst is moved back into that directory (replacing nothing; if that fails too it stays at dst and is
// logged) and the move is refused with errNotInLocalPath.
func moveLocalFile(src, dst string, fi os.FileInfo) error {
	base := filepath.Base(src)
	d, err := os.OpenFile(filepath.Dir(src), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		logger.Infof("(moveLocalFile) %s refused: its directory: %s", src, err.Error())
		return errNotInLocalPath
	}
	defer d.Close()
	dirfd := int(d.Fd())
	opened, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dirfd))
	if err != nil || strings.HasSuffix(opened, " (deleted)") {
		logger.Infof("(moveLocalFile) %s refused: its directory opened as %q (%v)", src, opened, err)
		return errNotInLocalPath
	}
	if why := localPathRefused(filepath.Join(opened, base), localRoots(conf.PATH_LOCAL)); why != "" {
		logger.Infof("(moveLocalFile) %s refused: its directory opened as %s, %s", src, opened, why)
		return errNotInLocalPath
	}
	var st unix.Stat_t
	want, ok := fi.Sys().(*syscall.Stat_t)
	if err := unix.Fstatat(dirfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || !ok ||
		uint64(st.Dev) != uint64(want.Dev) || uint64(st.Ino) != uint64(want.Ino) {
		logger.Infof("(moveLocalFile) %s refused: no longer the file that was opened", src)
		return errNotInLocalPath
	}
	if beforeMove != nil {
		beforeMove()
	}
	if err := renameNoReplace(dirfd, base, unix.AT_FDCWD, dst); err != nil {
		if le, isLE := err.(*os.LinkError); isLE {
			le.Old = src
		}
		return err
	}
	if li, err := os.Lstat(dst); err == nil && li.Mode().IsRegular() && os.SameFile(li, fi) {
		return nil
	}
	if err := renameNoReplace(unix.AT_FDCWD, dst, dirfd, base); err != nil {
		logger.Errorf("(moveLocalFile) %s was replaced during the move; the file moved instead cannot be moved back, it stays at %s: %s", src, dst, err.Error())
	} else {
		logger.Errorf("(moveLocalFile) %s was replaced during the move; the file moved instead was moved back", src)
	}
	return errNotInLocalPath
}
