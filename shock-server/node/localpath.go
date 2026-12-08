package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// checkLocalPath returns the path with symlinks resolved if p is a regular file below one entry of local_paths,
// both as given (after Clean) and after resolving symlinks in p and in the entry, and the resolved path is not
// Shock's own (shockOwned). Every refusal returns errNotInLocalPath (details only in the log), so a client
// learns nothing about files outside local_paths.
func checkLocalPath(p string) (string, error) {
	roots := localRoots(conf.PATH_LOCAL)
	if len(roots) == 0 {
		return "", errLocalPathsNotConfigured
	}
	if p == "" || !filepath.IsAbs(p) {
		return "", errNotInLocalPath
	}
	c := filepath.Clean(p)
	lexical := false
	for _, r := range roots {
		if inside(c, r.clean) {
			lexical = true
			break
		}
	}
	if !lexical {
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

// beforeMove runs in moveLocalFile between the check of the source name and the rename; nil in production (a
// test seam)
var beforeMove func()

// renameat2 is unix.Renameat2 (a test seam)
var renameat2 = unix.Renameat2

// renameNoReplace renames oldpath to newpath, never replacing an existing newpath (RENAME_NOREPLACE). A
// filesystem or kernel without RENAME_NOREPLACE (EINVAL: e.g. NFS, ZFS before 2.2; ENOSYS: Linux before
// 3.15) gets the same check, not atomic: newpath must not exist, then a plain rename.
func renameNoReplace(oldpath, newpath string) error {
	err := renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	if err == unix.EINVAL || err == unix.ENOSYS {
		if _, lerr := os.Lstat(newpath); !os.IsNotExist(lerr) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EEXIST}
		}
		return os.Rename(oldpath, newpath)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// moveLocalFile renames src, opened and checked by openLocalPath (fi), to dst (move_file). Right before the
// rename the name src must still be that file; the rename replaces nothing, and afterwards dst must be that
// file and regular. Otherwise the file at dst is moved back to src (replacing nothing; if that fails too it
// stays at dst and is logged) and the move is refused with errNotInLocalPath.
func moveLocalFile(src, dst string, fi os.FileInfo) error {
	if li, err := os.Lstat(src); err != nil || !os.SameFile(li, fi) {
		logger.Infof("(moveLocalFile) %s refused: no longer the file that was opened", src)
		return errNotInLocalPath
	}
	if beforeMove != nil {
		beforeMove()
	}
	if err := renameNoReplace(src, dst); err != nil {
		return err
	}
	if li, err := os.Lstat(dst); err == nil && li.Mode().IsRegular() && os.SameFile(li, fi) {
		return nil
	}
	if err := renameNoReplace(dst, src); err != nil {
		logger.Errorf("(moveLocalFile) %s was replaced during the move; the file moved instead cannot be moved back, it stays at %s: %s", src, dst, err.Error())
	} else {
		logger.Errorf("(moveLocalFile) %s was replaced during the move; the file moved instead was moved back", src)
	}
	return errNotInLocalPath
}
