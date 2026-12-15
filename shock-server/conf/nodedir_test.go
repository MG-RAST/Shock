package conf_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// TestAutoUploadNodeDirSetting checks that [Cache] auto_upload_node_dir is
// read and defaults to true.
func TestAutoUploadNodeDirSetting(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	read := func(content string) bool {
		t.Helper()
		path := filepath.Join(t.TempDir(), "shock-server.conf")
		if !assert.NoError(t, os.WriteFile(path, []byte(content), 0644)) {
			t.FailNow()
		}
		c, err := conf.ReadINI(path)
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		_, err = conf.GetConfiguration(c)
		assert.NoError(t, err)
		return conf.AUTO_UPLOAD_NODE_DIR
	}
	assert.True(t, read("[Cache]\nauto_upload=true\n"), "default")
	assert.False(t, read("[Cache]\nauto_upload=true\nauto_upload_node_dir=false\n"))
	assert.True(t, read("[Cache]\nauto_upload_node_dir=true\n"))
}
