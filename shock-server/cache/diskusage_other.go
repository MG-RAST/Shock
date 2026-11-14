// +build !linux

package cache

// DiskUsage is not supported on this platform; eviction for space is disabled
func DiskUsage(path string) (pct int, err error) {
	return 0, errDiskUsageUnsupported
}
