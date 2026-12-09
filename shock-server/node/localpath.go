package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// checkLocalPath verifies that path lies inside one of the comma separated
// directories in allowed and returns the symlink-resolved path that should be
// used for the import.
//
// Only absolute entries count as configured; empty and relative entries are
// ignored, and if no absolute entry remains, path uploads are refused. The
// cleaned path is first compared on directory boundaries, so "/data" does not
// allow "/data2/x" or "/data/../etc"; a path inside the symlink-resolved form
// of an allowed directory passes as well (keep_file stores the resolved path,
// which must stay readable when an entry is or lies below a symlink, e.g.
// /scratch -> /mnt/lustre/scratch). Then symlinks are resolved in both the
// path and the allowed directories and the comparison is repeated on the
// resolved paths, so a symlink inside an allowed directory cannot point
// outside of it. A path that does not exist returns the os.Stat error.
func checkLocalPath(path string, allowed string) (resolved string, err error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", errors.New("path upload requires an absolute path")
	}
	cleaned := filepath.Clean(path)

	roots := localRoots(allowed)
	if len(roots) == 0 {
		return "", errors.New("local files path uploads must be configured. Please contact your Shock administrator")
	}
	notAllowed := errNotLocalPath

	if !insideAny(cleaned, roots) && !insideAny(cleaned, resolvedRoots(roots)) {
		return "", notAllowed
	}

	resolved, err = filepath.EvalSymlinks(cleaned)
	if err != nil {
		if _, serr := os.Stat(cleaned); serr != nil {
			return "", serr
		}
		return "", err
	}

	if !insideAny(resolved, resolvedRoots(roots)) {
		return "", notAllowed
	}
	return resolved, nil
}

var errNotLocalPath = errors.New("file not in local files path. Please contact your Shock administrator")

// localRoots returns the cleaned absolute entries of the comma separated
// list allowed; empty and relative entries are ignored.
func localRoots(allowed string) (roots []string) {
	for _, p := range strings.Split(allowed, ",") {
		p = filepath.Clean(strings.TrimSpace(p))
		if filepath.IsAbs(p) {
			roots = append(roots, p)
		}
	}
	return
}

// resolvedRoots returns roots with symlinks resolved, without the entries
// that cannot be resolved.
func resolvedRoots(roots []string) (resolved []string) {
	for _, r := range roots {
		if rr, err := filepath.EvalSymlinks(r); err == nil {
			resolved = append(resolved, rr)
		}
	}
	return
}

// insideAny reports whether the cleaned absolute path p lies strictly below
// one of the cleaned absolute directories in roots.
func insideAny(p string, roots []string) bool {
	for _, r := range roots {
		if r == string(filepath.Separator) {
			if p != r {
				return true
			}
			continue
		}
		if strings.HasPrefix(p, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
