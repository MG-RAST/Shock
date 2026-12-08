package conf_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// Path uploads are off unless local_paths is configured.
func TestLocalPathsDefaultEmpty(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	originalPathLocal := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = originalPathLocal }()

	conf.PATH_LOCAL = "/var/tmp"
	_, err := conf.GetConfiguration(conf.NewINI())
	assert.NoError(t, err)
	assert.Equal(t, "", conf.PATH_LOCAL, "local_paths must default to empty")
}

// A local_paths entry that contains or lies inside the data or cache
// directory is refused at startup.
func TestParseConfigurationLocalPathsOverlap(t *testing.T) {
	originalAdminUsers := conf.ADMIN_USERS
	originalLogOutput := conf.LOG_OUTPUT
	originalPathLocal, originalPathData, originalPathCache := conf.PATH_LOCAL, conf.PATH_DATA, conf.PATH_CACHE
	originalCacheTTL, originalHigh, originalLow := conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK
	defer func() {
		conf.ADMIN_USERS = originalAdminUsers
		conf.LOG_OUTPUT = originalLogOutput
		conf.PATH_LOCAL, conf.PATH_DATA, conf.PATH_CACHE = originalPathLocal, originalPathData, originalPathCache
		conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = originalCacheTTL, originalHigh, originalLow
	}()
	conf.ADMIN_USERS = ""
	conf.LOG_OUTPUT = "console"
	conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = "24H", 95, 90

	base, err := filepath.EvalSymlinks(t.TempDir())
	assert.NoError(t, err)
	for _, d := range []string{"shock/data/temp", "shock/cache", "import"} {
		assert.NoError(t, os.MkdirAll(filepath.Join(base, d), 0o700))
	}
	// a symlink into the data dir
	assert.NoError(t, os.Symlink(filepath.Join(base, "shock/data/temp"), filepath.Join(base, "datalink")))
	B := func(s string) string { return filepath.Join(base, s) }

	tests := []struct {
		local, cache string
		ok           bool
	}{
		{"", "", true},
		{B("import"), "", true},
		{B("import"), B("shock/cache"), true},
		{"relative/shock", B("shock/cache"), true}, // ignored, as by path uploads
		{B("shock"), "", false},                    // contains data
		{B("shock/data"), "", false},               // equals data
		{B("shock/data/temp"), "", false},          // inside data
		{B("import") + "," + B("shock/data/temp"), "", false},
		{B("datalink"), "", false},                    // resolves inside data
		{B("shock/cache/x"), B("shock/cache"), false}, // inside cache
		{"/", "", false},
	}
	for _, tt := range tests {
		conf.PATH_DATA = B("shock/data")
		conf.PATH_CACHE = tt.cache
		conf.PATH_LOCAL = tt.local
		err := conf.ParseConfiguration()
		if tt.ok {
			assert.NoError(t, err, "local_paths=%q cache=%q", tt.local, tt.cache)
		} else {
			assert.Error(t, err, "local_paths=%q cache=%q", tt.local, tt.cache)
		}
	}
}
