package cache

import "errors"

// errDiskUsageUnsupported is the error of DiskUsage on platforms without
// statfs; the reaper then disables the eviction for space.
var errDiskUsageUnsupported = errors.New("filesystem usage not available on this platform")

// usagePercent returns the usage of a filesystem in percent the way df shows
// it: ceil(100 * used / (used + available to unprivileged users)), with used =
// blocks - bfree. It reaches 100 when unprivileged writes fail, also when the
// blocks reserved for root are still free.
func usagePercent(blocks, bfree, bavail uint64) int {
	if bfree > blocks {
		bfree = blocks
	}
	used := blocks - bfree
	total := used + bavail
	if total == 0 {
		return 0
	}
	return int((used*100 + total - 1) / total)
}
