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
// allow "/data2/x" or "/data/../etc". Then symlinks are resolved in both the
// path and the allowed directories and the comparison is repeated on the
// resolved paths, so a symlink inside an allowed directory cannot point
// outside of it. A path that does not exist returns the os.Stat error.
func checkLocalPath(path string, allowed string) (resolved string, err error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", errors.New("path upload requires an absolute path")
	}
	cleaned := filepath.Clean(path)

	var roots []string
	for _, p := range strings.Split(allowed, ",") {
		p = filepath.Clean(strings.TrimSpace(p))
		if filepath.IsAbs(p) {
			roots = append(roots, p)
		}
	}
	if len(roots) == 0 {
		return "", errors.New("local files path uploads must be configured. Please contact your Shock administrator")
	}
	notAllowed := errors.New("file not in local files path. Please contact your Shock administrator")

	if !insideAny(cleaned, roots) {
		return "", notAllowed
	}

	resolved, err = filepath.EvalSymlinks(cleaned)
	if err != nil {
		if _, serr := os.Stat(cleaned); serr != nil {
			return "", serr
		}
		return "", err
	}

	var resolvedRoots []string
	for _, r := range roots {
		if rr, rerr := filepath.EvalSymlinks(r); rerr == nil {
			resolvedRoots = append(resolvedRoots, rr)
		}
	}
	if !insideAny(resolved, resolvedRoots) {
		return "", notAllowed
	}
	return resolved, nil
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
