package node

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// TestHandleIdxZipFile checks that the downloaded index zip is unpacked into
// the cache via a temp file under PATH_DATA/temp that is removed afterwards,
// and that nothing is written to PATH_LOCAL.
func TestHandleIdxZipFile(t *testing.T) {
	oldCache, oldLocal := conf.PATH_CACHE, conf.PATH_LOCAL
	t.Cleanup(func() { conf.PATH_CACHE, conf.PATH_LOCAL = oldCache, oldLocal })
	conf.PATH_CACHE = t.TempDir()
	conf.PATH_LOCAL = t.TempDir()
	tempDir := filepath.Join(conf.PATH_DATA, "temp")
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadDir(tempDir)

	uuid := "abcdef01-2345-6789-abcd-ef0123456789"
	if err := os.MkdirAll(uuid2Path(uuid), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Join(conf.PATH_DATA, "ab")) })

	// the caller hands over a just-written file, positioned at its end
	fp, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()
	zw := zip.NewWriter(fp)
	w, err := zw.Create("idx/record.idx")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("index data"))
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}

	if err = handleIdxZipFile(fp, uuid, "test"); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(uuid2Path(uuid), "idx", "record.idx"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "index data" {
		t.Errorf("index content %q", got)
	}
	if _, err = os.Stat(filepath.Join(uuid2CachePath(uuid), "idx", "record.idx")); err != nil {
		t.Errorf("index not unpacked into cache: %v", err)
	}
	if after, _ := os.ReadDir(tempDir); len(after) != len(before) {
		t.Errorf("temp file left behind: %v", after)
	}
	if local, _ := os.ReadDir(conf.PATH_LOCAL); len(local) != 0 {
		t.Errorf("files written to PATH_LOCAL: %v", local)
	}
}
