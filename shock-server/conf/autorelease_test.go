package conf_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// s3pSet sets the settings CheckAutoUploadRelease reads and restores them
// when the test ends.
func s3pSet(t *testing.T, release, upload bool, loc, cachePath string, locs map[string]*conf.LocationConfig) {
	t.Helper()
	pr, pu, pl, pc, pm := conf.AUTO_UPLOAD_RELEASE, conf.AUTO_UPLOAD, conf.DEFAULT_LOCATION, conf.PATH_CACHE, conf.LocationsMap
	t.Cleanup(func() {
		conf.AUTO_UPLOAD_RELEASE, conf.AUTO_UPLOAD, conf.DEFAULT_LOCATION, conf.PATH_CACHE, conf.LocationsMap = pr, pu, pl, pc, pm
	})
	conf.AUTO_UPLOAD_RELEASE, conf.AUTO_UPLOAD, conf.DEFAULT_LOCATION, conf.PATH_CACHE, conf.LocationsMap = release, upload, loc, cachePath, locs
}

func TestCheckAutoUploadRelease(t *testing.T) {
	locs := map[string]*conf.LocationConfig{
		"s3":    {ID: "s3", Type: "S3", Persistent: true},
		"azure": {ID: "azure", Type: "Azure", Persistent: true},
		"s3tmp": {ID: "s3tmp", Type: "S3", Persistent: false},
	}

	// off: nothing is required
	s3pSet(t, false, false, "", "", nil)
	assert.NoError(t, conf.CheckAutoUploadRelease())

	s3pSet(t, true, true, "s3", "/cache", locs)
	assert.NoError(t, conf.CheckAutoUploadRelease())

	for _, bad := range []struct {
		name      string
		upload    bool
		loc       string
		cachePath string
		locs      map[string]*conf.LocationConfig
		msg       string
	}{
		{"auto_upload off", false, "s3", "/cache", locs, "auto_upload=true"},
		{"no default_location", true, "", "/cache", locs, "default_location"},
		{"unknown location", true, "nope", "/cache", locs, `"nope" is not defined in Locations.yaml`},
		{"no Locations.yaml", true, "s3", "/cache", nil, "not defined in Locations.yaml"},
		{"not S3", true, "azure", "/cache", locs, `type "Azure", needs type S3`},
		{"not persistent", true, "s3tmp", "/cache", locs, `"s3tmp" is not Persistent: true`},
		{"no cache_path", true, "s3", "", locs, "cache_path"},
	} {
		s3pSet(t, true, bad.upload, bad.loc, bad.cachePath, bad.locs)
		err := conf.CheckAutoUploadRelease()
		if assert.Error(t, err, bad.name) {
			assert.Contains(t, err.Error(), "auto_upload_release", bad.name)
			assert.Contains(t, err.Error(), bad.msg, bad.name)
		}
	}
}

// TestInitializeAutoUploadRelease checks that the key is read (default
// false) and validated at startup against Locations.yaml.
func TestInitializeAutoUploadRelease(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	resetConfig(t)
	s3pSet(t, false, false, "", "", nil) // restores the globals Initialize sets

	locations := `
Locations:
  - ID: s3
    Type: S3
    Persistent: true
  - ID: tsm
    Type: tsm_archive
    Persistent: true
`
	types := "Types:\n  - ID: default\n    Priority: 0\n"
	start := func(cacheSection string) error {
		dir := t.TempDir()
		content := "[Log]\nlogoutput=console\n[Paths]\ndata=" + filepath.Join(dir, "data") + "\n[Cache]\n" + cacheSection
		for name, body := range map[string]string{"shock-server.conf": content, "Locations.yaml": locations, "Types.yaml": types} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		os.Args = []string{"shock-server", "-conf=" + filepath.Join(dir, "shock-server.conf")}
		return conf.Initialize()
	}

	cachePath := "cache_path=" + t.TempDir() + "\n"
	assert.NoError(t, start(cachePath+"auto_upload=true\ndefault_location=s3\n"))
	assert.False(t, conf.AUTO_UPLOAD_RELEASE, "default")

	assert.NoError(t, start(cachePath+"auto_upload=true\ndefault_location=s3\nauto_upload_release=true\n"))
	assert.True(t, conf.AUTO_UPLOAD_RELEASE)

	for _, bad := range []struct{ section, msg string }{
		{cachePath + "default_location=s3\nauto_upload_release=true\n", "auto_upload=true"},
		{cachePath + "auto_upload=true\ndefault_location=tsm\nauto_upload_release=true\n", "needs type S3"},
		{cachePath + "auto_upload=true\ndefault_location=other\nauto_upload_release=true\n", "not defined"},
		{"auto_upload=true\ndefault_location=s3\nauto_upload_release=true\n", "cache_path"},
	} {
		err := start(bad.section)
		if assert.Error(t, err, bad.section) {
			assert.Contains(t, err.Error(), "auto_upload_release", bad.section)
			assert.Contains(t, err.Error(), bad.msg, bad.section)
		}
	}
}
