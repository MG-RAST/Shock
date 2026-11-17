package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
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

// checkLocalPath returns the path with symlinks resolved if p is a regular file below one entry of local_paths,
// both as given (after Clean) and after resolving symlinks in p and in the entry. Every refusal returns
// errNotInLocalPath (details only in the log), so a client learns nothing about files outside local_paths.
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
	for _, r := range roots {
		if inside(real, r.real) {
			fi, err := os.Lstat(real)
			if err != nil || !fi.Mode().IsRegular() {
				logger.Infof("(checkLocalPath) %s refused: %s is not a regular file", c, real)
				return "", errNotInLocalPath
			}
			return real, nil
		}
	}
	logger.Infof("(checkLocalPath) %s refused: resolves to %s, outside local_paths", c, real)
	return "", errNotInLocalPath
}
