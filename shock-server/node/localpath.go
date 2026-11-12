package node

import (
	"errors"
	"path/filepath"
	"strings"
)

// checkLocalPath verifies that path lies inside one of the comma separated
// directories in allowed. Empty entries are ignored; if no usable entry is
// configured, path uploads are refused. Paths are cleaned and compared on
// directory boundaries, so "/data" does not allow "/data2/x" or "/data/../etc".
func checkLocalPath(path string, allowed string) error {
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("path upload requires an absolute path")
	}
	cleaned := filepath.Clean(path)
	configured := false
	for _, p := range strings.Split(allowed, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		configured = true
		prefix := filepath.Clean(p)
		if !filepath.IsAbs(prefix) {
			continue
		}
		if prefix == string(filepath.Separator) {
			return nil
		}
		if strings.HasPrefix(cleaned, prefix+string(filepath.Separator)) {
			return nil
		}
	}
	if !configured {
		return errors.New("local files path uploads must be configured. Please contact your Shock administrator")
	}
	return errors.New("file not in local files path. Please contact your Shock administrator")
}
