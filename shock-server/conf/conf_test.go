package conf

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/golib/goconfig/config"
)

// local_paths absent from the config file: path imports are off (it used to default to the world-writable
// /var/tmp); set, it is taken as configured
func TestLocalPathsDefault(t *testing.T) {
	dir, err := ioutil.TempDir("", "conftest")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	savedArgs, savedLocal := os.Args, PATH_LOCAL
	defer func() { os.Args, PATH_LOCAL = savedArgs, savedLocal }()
	os.Args = []string{"shock-server"} // getConfiguration parses the command line
	for body, want := range map[string]string{
		"[Paths]\ndata=/srv/shock/data\n":                             "",
		"[Paths]\nlocal_paths=/srv/transfer\n":                        "/srv/transfer",
		"[Paths]\nlocal_paths=/srv/transfer,/srv/other\n":             "/srv/transfer,/srv/other",
		"[Paths]\ndata=/srv/shock/data\n\n[Other]\nforce_yes=false\n": "",
	} {
		p := filepath.Join(dir, "shock-server.conf")
		if err := ioutil.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		c, err := config.ReadDefault(p)
		if err != nil {
			t.Fatal(err)
		}
		PATH_LOCAL = "unset"
		if _, err := getConfiguration(c); err != nil {
			t.Fatal(err)
		}
		if PATH_LOCAL != want {
			t.Errorf("%q: local_paths %q, want %q", body, PATH_LOCAL, want)
		}
	}
}

func TestValidateCache(t *testing.T) {
	saved := []interface{}{PATH_CACHE, CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK}
	defer func() {
		PATH_CACHE = saved[0].(string)
		CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK = saved[1].(int), saved[2].(int), saved[3].(int)
	}()
	for _, c := range []struct {
		path           string
		ttl, high, low int
		ok             bool
	}{
		{"/cache", 24, 95, 90, true}, // the defaults
		{"/cache", 1, 100, 1, true},
		{"/cache", 1, 60, 40, true},
		{"/cache", 0, 95, 90, false},
		{"/cache", -1, 95, 90, false},
		{"/cache", 24, 90, 90, false},
		{"/cache", 24, 80, 90, false},
		{"/cache", 24, 101, 90, false},
		{"/cache", 24, 95, 0, false},
		{"", 0, 0, 0, true}, // no cache: not checked
	} {
		PATH_CACHE, CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK = c.path, c.ttl, c.high, c.low
		if err := validateCache(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// download_post is off unless the config file turns it on
func TestDownloadPostDefault(t *testing.T) {
	dir, err := ioutil.TempDir("", "conftest")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	savedArgs, saved := os.Args, DOWNLOAD_POST
	defer func() { os.Args, DOWNLOAD_POST = savedArgs, saved }()
	os.Args = []string{"shock-server"} // getConfiguration parses the command line
	for body, want := range map[string]bool{
		"[Paths]\ndata=/srv/shock/data\n":  false,
		"[Runtime]\nmax_revisions=3\n":     false,
		"[Runtime]\ndownload_post=false\n": false,
		"[Runtime]\ndownload_post=true\n":  true,
	} {
		p := filepath.Join(dir, "shock-server.conf")
		if err := ioutil.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		c, err := config.ReadDefault(p)
		if err != nil {
			t.Fatal(err)
		}
		DOWNLOAD_POST = !want
		if _, err := getConfiguration(c); err != nil {
			t.Fatal(err)
		}
		if DOWNLOAD_POST != want {
			t.Errorf("%q: download_post %v, want %v", body, DOWNLOAD_POST, want)
		}
	}
}
