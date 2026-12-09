package node

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// Download errors are returned to FMOpen, which tries the next location;
// they used to call log.Fatalf and exit the whole server.

const fatalTestID = "fa7a1000-0000-4000-8000-000000000001"

func useCachePath(t *testing.T, p string) {
	t.Helper()
	useLogger()
	old := conf.PATH_CACHE
	conf.PATH_CACHE = p
	t.Cleanup(func() { conf.PATH_CACHE = old })
}

func TestDownloadsReturnTempFileErrors(t *testing.T) {
	useCachePath(t, filepath.Join(t.TempDir(), "missing"))
	n := &Node{Id: fatalTestID}
	loc := &conf.LocationConfig{ID: "x", URL: "http://127.0.0.1:1", Bucket: "b"}
	downloads := map[string]func() (error, string){
		"S3":     func() (error, string) { return S3Download(fatalTestID, n, loc) },
		"Azure":  func() (error, string) { return AzureDownload(fatalTestID, n, loc) },
		"GCloud": func() (error, string) { return GCloudStoreDownload(fatalTestID, n, loc) },
		"Shock":  func() (error, string) { return ShockImport(fatalTestID, n, loc) },
	}
	for name, dl := range downloads {
		err, _ := dl()
		assert.Error(t, err, name)
	}
}

func TestShockImportReturnsCopyError(t *testing.T) {
	useCachePath(t, t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// promise more than is sent: the body read fails
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("short"))
	}))
	defer srv.Close()
	n := &Node{Id: fatalTestID}
	n.File.Size, n.File.Checksum = 5, map[string]string{"md5": md5Of("short")}
	t.Cleanup(func() { os.RemoveAll(uuid2Path(fatalTestID)) })
	err, _ := ShockImport(fatalTestID, n, &conf.LocationConfig{ID: "x", URL: srv.URL})
	assert.Error(t, err)
	assert.NoFileExists(t, dataPath(fatalTestID))
}

func TestHandleDataFileReturnsErrors(t *testing.T) {
	base := t.TempDir()
	useCachePath(t, filepath.Join(base, "cache"))

	// the downloaded file is missing
	assert.Error(t, handleDataFile(filepath.Join(base, "missing"), fatalTestID, "test"))

	src := filepath.Join(base, "download")
	mustOK(t, os.WriteFile(src, []byte("x"), 0o600))
	blocker := filepath.Join(base, "file")
	mustOK(t, os.WriteFile(blocker, []byte("x"), 0o600))

	// the cache dir cannot be created
	conf.PATH_CACHE = filepath.Join(blocker, "cache")
	assert.Error(t, handleDataFile(src, fatalTestID, "test"))

	// the data dir cannot be created
	conf.PATH_CACHE = filepath.Join(base, "cache")
	oldData := conf.PATH_DATA
	conf.PATH_DATA = filepath.Join(blocker, "data")
	defer func() { conf.PATH_DATA = oldData }()
	assert.Error(t, handleDataFile(src, fatalTestID, "test"))
}
