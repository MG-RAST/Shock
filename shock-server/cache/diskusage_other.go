//go:build !linux

package cache

import "errors"

// DiskUsage is not implemented on this platform; the reaper disables the
// eviction for space.
func DiskUsage(path string) (int, error) {
	return 0, errors.New("filesystem usage not available on this platform")
}
