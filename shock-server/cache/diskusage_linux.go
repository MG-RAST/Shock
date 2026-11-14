package cache

import "syscall"

// DiskUsage returns the df "Use%" of the filesystem holding path
func DiskUsage(path string) (pct int, err error) {
	var st syscall.Statfs_t
	if err = syscall.Statfs(path, &st); err != nil {
		return
	}
	return statfsUsage(&st)
}

// statfsUsage computes usagePercent from a statfs result
func statfsUsage(st *syscall.Statfs_t) (int, error) {
	return usagePercent(uint64(st.Blocks), uint64(st.Bfree), uint64(st.Bavail))
}
