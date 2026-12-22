package request

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
)

// uploadLimit sets [Runtime] max_upload_bytes and a temp data directory.
func uploadLimit(t *testing.T, max int) {
	t.Helper()
	oldMax, oldData := conf.MAX_UPLOAD_BYTES, conf.PATH_DATA
	t.Cleanup(func() { conf.MAX_UPLOAD_BYTES, conf.PATH_DATA = oldMax, oldData })
	conf.MAX_UPLOAD_BYTES = max
	conf.PATH_DATA = t.TempDir()
	if err := os.Mkdir(filepath.Join(conf.PATH_DATA, "temp"), 0700); err != nil {
		t.Fatal(err)
	}
}

// fileRequest builds a multipart POST with one file part.
func fileRequest(t *testing.T, field string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(field, "data.bin")
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()
	r := httptest.NewRequest("POST", "/node", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestMultipartUploadLimit(t *testing.T) {
	uploadLimit(t, 100)

	_, files, err := ParseMultipartForm(fileRequest(t, "upload", bytes.Repeat([]byte("a"), 100)))
	if err != nil {
		t.Fatalf("upload of exactly the limit: %v", err)
	}
	if st, serr := os.Stat(files["upload"].Path); serr != nil || st.Size() != 100 {
		t.Fatalf("stored file: %v, %v", st, serr)
	}
	file.RemoveAllFormFiles(files)

	_, files, err = ParseMultipartForm(fileRequest(t, "upload", bytes.Repeat([]byte("a"), 101)))
	if !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("upload of limit+1: %v, want ErrUploadTooLarge", err)
	}
	if UploadErrorStatus(err, http.StatusBadRequest) != http.StatusRequestEntityTooLarge {
		t.Fatal("status for ErrUploadTooLarge is not 413")
	}
	// the caller removes what was written (as the handlers do)
	file.RemoveAllFormFiles(files)
	left, _ := os.ReadDir(filepath.Join(conf.PATH_DATA, "temp"))
	if len(left) != 0 {
		t.Fatalf("%d temp files left", len(left))
	}
}

// A compressed upload is counted as stored: a small gzip body that expands
// past the limit is refused.
func TestCompressedUploadLimitCountsExpandedBytes(t *testing.T) {
	uploadLimit(t, 1000)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(bytes.Repeat([]byte("a"), 100000))
	zw.Close()
	if gz.Len() >= 1000 {
		t.Fatalf("test data: compressed size %d is not below the limit", gz.Len())
	}
	_, files, err := ParseMultipartForm(fileRequest(t, "gzip", gz.Bytes()))
	defer file.RemoveAllFormFiles(files)
	if !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("%v, want ErrUploadTooLarge", err)
	}
	if st, serr := os.Stat(files["gzip"].Path); serr == nil && st.Size() > 1001 {
		t.Fatalf("%d bytes written to disk with a limit of 1000", st.Size())
	}
}

func TestDataUploadLimit(t *testing.T) {
	uploadLimit(t, 10)
	_, _, err := DataUpload(httptest.NewRequest("POST", "/node", strings.NewReader("12345678901")))
	if !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("%v, want ErrUploadTooLarge", err)
	}
	if _, _, err = DataUpload(httptest.NewRequest("POST", "/node", strings.NewReader("1234567890"))); err != nil {
		t.Fatalf("upload of exactly the limit: %v", err)
	}
}

func TestUploadURLLimit(t *testing.T) {
	uploadLimit(t, 10)
	oldURL := conf.UPLOAD_URL
	t.Cleanup(func() { conf.UPLOAD_URL = oldURL })
	conf.UPLOAD_URL = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", 500))
	}))
	defer srv.Close()
	_, files, err := ParseMultipartForm(formRequest(t, [][2]string{{"upload_url", srv.URL + "/big"}}))
	defer file.RemoveAllFormFiles(files)
	if !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("%v, want ErrUploadTooLarge", err)
	}
}

// Without a limit nothing is refused.
func TestUploadNoLimit(t *testing.T) {
	uploadLimit(t, 0)
	_, files, err := ParseMultipartForm(fileRequest(t, "upload", bytes.Repeat([]byte("a"), 5000)))
	defer file.RemoveAllFormFiles(files)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLogURITruncated(t *testing.T) {
	r := httptest.NewRequest("GET", "/node?x="+strings.Repeat("a", 3*MaxLogURIBytes), nil)
	if got := LogURI(r); len(got) > MaxLogURIBytes+3 {
		t.Fatalf("logged URI has %d bytes, want at most %d", len(got), MaxLogURIBytes+3)
	}
	short := httptest.NewRequest("GET", "/node?x=1", nil)
	if got := LogURI(short); got != "/node?x=1" {
		t.Fatalf("short URI logged as %q", got)
	}
}

// A raw-body upload that fails leaves no temp file.
func TestDataUploadFailureLeavesNoTempFile(t *testing.T) {
	uploadLimit(t, 10)
	if _, _, err := DataUpload(httptest.NewRequest("POST", "/node", strings.NewReader("12345678901"))); err == nil {
		t.Fatal("upload over the limit accepted")
	}
	left, _ := os.ReadDir(filepath.Join(conf.PATH_DATA, "temp"))
	if len(left) != 0 {
		t.Fatalf("%d temp files left", len(left))
	}
}
