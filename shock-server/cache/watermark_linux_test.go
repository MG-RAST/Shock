package cache

import (
	"io/ioutil"
	"path/filepath"
	"syscall"
	"testing"
)

// statfsUsage and these Statfs_t fields exist on Linux only (diskusage_linux.go)
func TestStatfsUsage(t *testing.T) {
	st := syscall.Statfs_t{Bsize: 4096, Blocks: 1000, Bfree: 100, Bavail: 50}
	if got, err := statfsUsage(&st); got != 95 || err != nil {
		t.Errorf("statfsUsage = %d, %v", got, err)
	}
	dir, err := ioutil.TempDir("", "diskusage")
	if err != nil {
		t.Fatal(err)
	}
	if pct, err := DiskUsage(dir); err != nil || pct < 0 || pct > 100 {
		t.Errorf("DiskUsage(%s) = %d, %v", dir, pct, err)
	}
	if _, err := DiskUsage(filepath.Join(dir, "missing")); err == nil {
		t.Error("DiskUsage of a missing path succeeded")
	}
}
