//go:build linux

package cache

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStatfsPercent(t *testing.T) {
	// df: used = 1000-100 = 900, available 50 → ceil(100*900/950) = 95
	st := &syscall.Statfs_t{Bsize: 4096, Blocks: 1000, Bfree: 100, Bavail: 50}
	assert.Equal(t, 95, statfsPercent(st))

	pct, err := DiskUsage(t.TempDir())
	assert.NoError(t, err)
	assert.True(t, pct >= 0 && pct <= 100, "%d", pct)
	_, err = DiskUsage("/nonexistent/path/for/statfs")
	assert.Error(t, err)
}
