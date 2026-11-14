//go:build linux

package cache

import "syscall"

// DiskUsage returns the usage of the filesystem holding path in percent (see
// usagePercent).
func DiskUsage(path string) (int, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return statfsPercent(&st), nil
}

// statfsPercent applies usagePercent to the result of statfs.
func statfsPercent(st *syscall.Statfs_t) int {
	return usagePercent(st.Blocks, st.Bfree, st.Bavail)
}
