package node

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

const testUUID = "6090b071-424a-465b-8443-fc1d881a8082"

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

// tempPaths points PATH_DATA and PATH_CACHE at fresh directories and returns the root.
func tempPaths(t *testing.T) string {
	root, err := ioutil.TempDir("", "node_util_test")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"data", "cache"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")
	return root
}

func wantErr(t *testing.T, what string, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error containing %q, got nil", what, substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Errorf("%s: error %q does not contain %q", what, err.Error(), substr)
	}
}

// Download helpers return an error instead of exiting the process.

func TestDownloadsMissingCacheDir(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	conf.PATH_CACHE = filepath.Join(root, "no-such-cache")
	n := &Node{Id: testUUID}
	loc := &conf.LocationConfig{ID: "x", URL: "http://127.0.0.1:1", Bucket: "b", Region: "us-east-1"}

	err, _ := S3Download(testUUID, n, loc)
	wantErr(t, "S3Download", err, "(S3Download)  cannot create temporary file")
	err, _ = AzureDownload(testUUID, n, loc)
	wantErr(t, "AzureDownload", err, "cannot create temporary file")
	err, _ = GCloudStoreDownload(testUUID, n, loc)
	wantErr(t, "GCloudStoreDownload", err, "(GCloudStoreDownload)  cannot create temporary file")
	err, _ = ShockImport(testUUID, n, loc)
	wantErr(t, "ShockImport", err, "(ShockImport) cannot create temporary file")
}

func TestS3DownloadUnreachable(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	n := &Node{Id: testUUID}
	loc := &conf.LocationConfig{ID: "x", URL: "http://127.0.0.1:1", Bucket: "b", Region: "us-east-1", AuthKey: "k", SecretKey: "s"}
	err, _ := S3Download(testUUID, n, loc)
	wantErr(t, "S3Download", err, "(S3Download) Unable to download item")
}

func TestShockImportMissingNode(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	err, _ := ShockImport(testUUID, nil, &conf.LocationConfig{})
	wantErr(t, "nil node", err, "(ShockImport) Missing uuid or node refenerence")
	err, _ = ShockImport("", &Node{}, &conf.LocationConfig{})
	wantErr(t, "empty uuid", err, "(ShockImport) Missing uuid or node refenerence")
}

func zipBytes(t *testing.T, names ...string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(w, "content of %s\n", name)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestShockImportRemoteErrors(t *testing.T) {
	good := zipBytes(t, "missing-dir/file.data")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/notzip/"):
			w.Write([]byte("this is not a zip archive"))
		case strings.HasPrefix(r.URL.Path, "/truncated/"):
			// announce more bytes than are sent, then drop the connection
			w.Header().Set("Content-Length", "100000")
			w.WriteHeader(http.StatusOK)
			w.Write(good[:10])
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
		case strings.HasPrefix(r.URL.Path, "/badentry/"):
			w.Write(good)
		default:
			http.Error(w, "export is not supported", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	for _, mode := range []string{"master", "cache"} {
		t.Run(mode, func(t *testing.T) {
			root := tempPaths(t)
			defer os.RemoveAll(root)
			conf.HOST_MODE = mode
			n := &Node{Id: testUUID}

			err, _ := ShockImport(testUUID, n, &conf.LocationConfig{URL: srv.URL + "/notzip"})
			wantErr(t, "not a zip", err, "zip: not a valid zip file")

			err, _ = ShockImport(testUUID, n, &conf.LocationConfig{URL: srv.URL + "/truncated"})
			wantErr(t, "truncated", err, "(ShockImport) Unable to download archive for "+testUUID)

			// entry inside a directory that does not exist below the node dir
			err, _ = ShockImport(testUUID, n, &conf.LocationConfig{URL: srv.URL + "/badentry"})
			wantErr(t, "bad entry", err, "no such file or directory")

			err, _ = ShockImport(testUUID, n, &conf.LocationConfig{URL: srv.URL + "/other"})
			wantErr(t, "400", err, "bad status")
		})
	}
	conf.HOST_MODE = "master"
}

func TestHandleDataFileErrors(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)

	err := handleDataFile(filepath.Join(root, "no-such-file"), testUUID, "test")
	wantErr(t, "missing input", err, "Cannot open file")

	in := filepath.Join(root, "input")
	if err := ioutil.WriteFile(in, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// PATH_CACHE below a regular file: cache dir cannot be created
	conf.PATH_CACHE = filepath.Join(in, "cache")
	err = handleDataFile(in, testUUID, "test")
	wantErr(t, "cache mkdir", err, "(test) Unable to create cache path for item")

	conf.PATH_CACHE = filepath.Join(root, "cache")
	conf.PATH_DATA = filepath.Join(in, "data")
	err = handleDataFile(in, testUUID, "test")
	wantErr(t, "data mkdir", err, "(test) Unable to create path for item")
}

func TestGetFileHandleNoUUID(t *testing.T) {
	f, err := GetFileHandle("/data/no/node/id/here.data")
	if f != nil {
		t.Errorf("expected no file handle")
	}
	wantErr(t, "GetFileHandle", err, "(GetFileHandle) Can not devine node id from path: /data/no/node/id/here.data")
}

func TestGetIndexFilesBadPattern(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	// "x[" is a malformed pattern; Glob only reports it when an entry ("xa") is compared against it
	if err := os.Mkdir(filepath.Join(root, "xa"), 0700); err != nil {
		t.Fatal(err)
	}
	conf.PATH_DATA = filepath.Join(root, "x[")
	if _, err := filepath.Glob(getIndexPath(testUUID) + "/*"); err != filepath.ErrBadPattern {
		t.Fatalf("test setup: expected ErrBadPattern from Glob, got %v", err)
	}
	if files := getIndexFiles(testUUID); files != nil {
		t.Errorf("expected no files, got %v", files)
	}
}

// Concurrent SetInTransit / CheckTransit / UnSetInTransitLocked on the shared TransitMap.
// Unsynchronised access makes the runtime abort with "concurrent map read and map write".
func TestTransitMapConcurrent(t *testing.T) {
	conf.TransitMap = make(map[string]bool)
	const workers = 16
	const iterations = 3000
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	owned := map[string]int{}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				n := &Node{Id: ids[(w+i)%len(ids)]}
				switch i % 3 {
				case 0:
					if n.SetInTransit() {
						mu.Lock()
						owned[n.Id]++
						if owned[n.Id] != 1 {
							t.Errorf("%s set in transit by two callers", n.Id)
						}
						mu.Unlock()
						n.CheckTransit()
						mu.Lock()
						owned[n.Id]--
						mu.Unlock()
						n.UnSetInTransitLocked()
					}
				default:
					n.CheckTransit()
				}
			}
		}(w)
	}
	wg.Wait()

	// semantics unchanged: set -> true, second set fails, unset -> false
	n := &Node{Id: testUUID}
	if !n.SetInTransit() || !n.CheckTransit() || n.SetInTransit() {
		t.Fatalf("SetInTransit/CheckTransit semantics changed")
	}
	n.UnSetInTransitLocked()
	if n.CheckTransit() {
		t.Fatalf("UnSetInTransitLocked did not clear transit state")
	}
}

// An archive from a remote Shock with entries that leave the node directory is
// refused as a whole and nothing is written outside it.
func TestShockImportRejectsEscapingEntries(t *testing.T) {
	for _, name := range []string{"../../../../escape.data", "/../../../../escape.data", "idx/../../../../../escape.data"} {
		evil := zipBytes(t, "ok.data", name)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(evil) }))
		for _, mode := range []string{"master", "cache"} {
			root := tempPaths(t)
			conf.HOST_MODE = mode
			err, _ := ShockImport(testUUID, &Node{Id: testUUID}, &conf.LocationConfig{URL: srv.URL})
			wantErr(t, mode+" "+name, err, "invalid archive entry name")
			filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() {
					t.Errorf("%s %s: file written: %s", mode, name, p)
				}
				return nil
			})
			os.RemoveAll(root)
		}
		srv.Close()
	}
}
