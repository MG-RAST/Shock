package conf_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// TestPullHostMode checks [Cache] host_mode: master by default, master or
// cache accepted, cache only with a cache_path, anything else a startup error.
func TestPullHostMode(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	load := func(content string) error {
		path := filepath.Join(t.TempDir(), "shock-server.conf")
		if err := os.WriteFile(path, []byte("[Log]\nlogoutput=console\n"+content), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := conf.ReadINI(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conf.GetConfiguration(c); err != nil {
			return err
		}
		return conf.ParseConfiguration()
	}

	assert.NoError(t, load(""))
	assert.Equal(t, "master", conf.HOST_MODE, "default")
	assert.NoError(t, load("[Cache]\nhost_mode=master\n"))
	assert.Equal(t, conf.HostModeMaster, conf.HOST_MODE)

	cachePath := "[Cache]\ncache_path=" + t.TempDir() + "\n"
	assert.NoError(t, load(cachePath))
	assert.Equal(t, "master", conf.HOST_MODE, "default with a cache_path too")
	assert.NoError(t, load(cachePath+"host_mode=cache\n"))
	assert.Equal(t, conf.HostModeCache, conf.HOST_MODE)
	assert.NoError(t, load(cachePath+"host_mode=master\n"))

	for _, bad := range []struct{ content, msg string }{
		{"[Cache]\nhost_mode=cache\n", "needs [Cache] cache_path"},
		{"[Cache]\nhost_mode=cache\ncache_path=\n", "needs [Cache] cache_path"},
		{cachePath + "host_mode=Cache\n", `host_mode "Cache"`},
		{cachePath + "host_mode=MASTER\n", `host_mode "MASTER"`},
		{cachePath + "host_mode=slave\n", `host_mode "slave"`},
		{cachePath + "host_mode=\n", `host_mode ""`},
		{"[Cache]\nhost_mode=proxy\n", `use "master" or "cache"`},
	} {
		err := load(bad.content)
		if assert.Error(t, err, bad.content) {
			assert.Contains(t, err.Error(), bad.msg, bad.content)
		}
	}
}

// With a cache_path but no host_mode (config file or command line) there is a
// startup notice that fetched files stay in the data directory.
func TestPullHostModeNotice(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	resetConfig(t)

	load := func(content string, args ...string) string {
		t.Helper()
		os.Args = append([]string{"shock-server"}, args...)
		path := filepath.Join(t.TempDir(), "shock-server.conf")
		if err := os.WriteFile(path, []byte("[Log]\nlogoutput=console\n"+content), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := conf.ReadINI(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conf.GetConfiguration(c)
		assert.NoError(t, err)
		assert.NoError(t, conf.ParseConfiguration())
		return conf.HostModeNotice()
	}

	cachePath := "[Cache]\ncache_path=" + t.TempDir() + "\n"
	notice := load(cachePath)
	assert.Contains(t, notice, "data directory (host_mode=master)")
	assert.Contains(t, notice, "not evicted")
	assert.Equal(t, conf.HostModeMaster, conf.HOST_MODE, "default unchanged")
	assert.Empty(t, load(""), "no cache_path")
	assert.Empty(t, load(cachePath+"host_mode=master\n"))
	assert.Empty(t, load(cachePath+"host_mode=cache\n"))
	assert.Empty(t, load(cachePath, "-host_mode=master"), "given on the command line")
	assert.NotEmpty(t, load(cachePath), "again without")
}
