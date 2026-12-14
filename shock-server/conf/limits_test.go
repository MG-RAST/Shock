package conf_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// TestUnpackLimitSettings checks the defaults of [Runtime] max_unpack_entries
// and max_unpack_bytes, that both are read from the config file, and that
// negative values are refused.
func TestUnpackLimitSettings(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	origEntries, origBytes := conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES
	origAdmin, origLog, origLocal := conf.ADMIN_USERS, conf.LOG_OUTPUT, conf.PATH_LOCAL
	defer func() {
		conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES = origEntries, origBytes
		conf.ADMIN_USERS, conf.LOG_OUTPUT, conf.PATH_LOCAL = origAdmin, origLog, origLocal
	}()

	_, err := conf.GetConfiguration(conf.NewINI())
	assert.NoError(t, err)
	assert.Equal(t, 100000, conf.MAX_UNPACK_ENTRIES)
	assert.Equal(t, 1<<40, conf.MAX_UNPACK_BYTES)

	path := filepath.Join(t.TempDir(), "shock-server.conf")
	if !assert.NoError(t, os.WriteFile(path, []byte("[Runtime]\nmax_unpack_entries=0\nmax_unpack_bytes=5000\n"), 0644)) {
		return
	}
	c, err := conf.ReadINI(path)
	if !assert.NoError(t, err) {
		return
	}
	_, err = conf.GetConfiguration(c)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, 0, conf.MAX_UNPACK_ENTRIES)
	assert.Equal(t, 5000, conf.MAX_UNPACK_BYTES)

	conf.ADMIN_USERS, conf.LOG_OUTPUT, conf.PATH_LOCAL = "", "console", ""
	assert.NoError(t, conf.ParseConfiguration())
	for _, v := range [][2]int{{-1, 0}, {0, -1}} {
		conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES = v[0], v[1]
		assert.Error(t, conf.ParseConfiguration(), "entries=%d bytes=%d", v[0], v[1])
	}
}
