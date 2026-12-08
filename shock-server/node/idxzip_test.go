package node

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// handleIdxZipFile writes the downloaded index archive to a new temp file in data_path/temp (not to a fixed
// <uuid>.idx.zip in local_paths, a list writable by importing users), unzips that file into the cache node
// dir and removes it
func TestHandleIdxZipTempFile(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	saved := conf.PATH_LOCAL
	defer func() { conf.PATH_LOCAL = saved }()
	l1, l2 := filepath.Join(root, "l1"), filepath.Join(root, "l2")
	conf.PATH_LOCAL = l1 + "," + l2
	temp := filepath.Join(conf.PATH_DATA, "temp")
	for _, d := range []string{l1, l2, temp, getPath(testUUID)} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	zipPath := filepath.Join(root, "download")
	if err := ioutil.WriteFile(zipPath, zipBytes(t, "idx/record.idx"), 0644); err != nil {
		t.Fatal(err)
	}
	fp, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	if err := handleIdxZipFile(fp, testUUID, "test"); err != nil {
		t.Fatalf("handleIdxZipFile: %v", err)
	}
	if got := content(filepath.Join(uuid2CachePath(testUUID), "idx", "record.idx")); got != "content of idx/record.idx\n" {
		t.Errorf("unzipped index %q", got)
	}
	if got := linkTarget(getIndexPath(testUUID)); got != uuid2CachePath(testUUID)+"/idx" {
		t.Errorf("idx link %q", got)
	}
	for _, d := range []string{l1, l2, temp} {
		if names, _ := ioutil.ReadDir(d); len(names) != 0 {
			t.Errorf("%s not empty: %v", d, names[0].Name())
		}
	}
}
