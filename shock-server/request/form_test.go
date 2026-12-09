package request

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// formRequest builds a multipart POST request with the given non-file fields, in order.
func formRequest(t *testing.T, fields [][2]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest("POST", "/node", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestParseMultipartFormValues(t *testing.T) {
	for _, size := range []int{0, 1, 4 * 1024, 4*1024 + 1, 32*1024 + 1, 100 * 1024, MaxFormValueBytes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			value := strings.Repeat("0123456789abcdef", size/16+1)[:size]
			params, files, err := ParseMultipartForm(formRequest(t, [][2]string{
				{"tags", "b"}, {"attributes_str", value}, {"format", "a"},
			}))
			if !assert.NoError(t, err) {
				return
			}
			assert.Empty(t, files)
			assert.Len(t, params, 3)
			got, ok := params["attributes_str"]
			assert.True(t, ok)
			assert.Equal(t, len(value), len(got))
			assert.True(t, value == got, "value differs")
			assert.Equal(t, "b", params["tags"])
			assert.Equal(t, "a", params["format"])
		})
	}
}

func TestParseMultipartFormEmptyValues(t *testing.T) {
	params, _, err := ParseMultipartForm(formRequest(t, [][2]string{
		{"expiration", ""}, {"tags", "x"}, {"remove_expiration", ""},
	}))
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"expiration": "", "tags": "x", "remove_expiration": ""}, params)
}

func TestParseMultipartFormValueTooLarge(t *testing.T) {
	value := strings.Repeat("x", MaxFormValueBytes+1)
	params, _, err := ParseMultipartForm(formRequest(t, [][2]string{{"attributes_str", value}}))
	assert.Nil(t, params)
	if assert.Error(t, err) {
		assert.Equal(t, fmt.Sprintf("param attributes_str is larger than the limit of %d bytes", MaxFormValueBytes), err.Error())
	}
}

func TestParseMultipartFormValuesTotalLimit(t *testing.T) {
	mib := 1024 * 1024
	half := strings.Repeat("x", MaxFormValuesTotalBytes/2)
	twelve := strings.Repeat("y", 12*mib)

	// exactly at the total limit
	params, _, err := ParseMultipartForm(formRequest(t, [][2]string{{"attributes_str", half}, {"tags", half}}))
	assert.NoError(t, err)
	assert.Len(t, params, 2)

	tooLarge := fmt.Sprintf("params are larger than the total limit of %d bytes", MaxFormValuesTotalBytes)
	for name, fields := range map[string][][2]string{
		"one_byte_over":          {{"attributes_str", half}, {"tags", half}, {"format", "a"}},
		"each_under_value_limit": {{"attributes_str", twelve}, {"tags", twelve}, {"format", twelve}},
		"many_small_values": func() [][2]string {
			var f [][2]string
			for i := 0; i < 33; i++ {
				f = append(f, [2]string{"tags", strings.Repeat("z", mib)})
			}
			return f
		}(),
	} {
		params, _, err := ParseMultipartForm(formRequest(t, fields))
		assert.Nil(t, params, name)
		if assert.Error(t, err, name) {
			assert.Equal(t, tooLarge, err.Error(), name)
		}
	}
}

// TestParseMultipartFormUploadURL checks that upload_url is refused without
// any network access when [Uploads] url=false, and that the fetch does not
// carry the caller's headers when it is allowed.
func TestParseMultipartFormUploadURL(t *testing.T) {
	origURL, origFTP, origData := conf.UPLOAD_URL, conf.UPLOAD_FTP, conf.PATH_DATA
	t.Cleanup(func() { conf.UPLOAD_URL, conf.UPLOAD_FTP, conf.PATH_DATA = origURL, origFTP, origData })
	conf.PATH_DATA = t.TempDir()
	if err := os.Mkdir(filepath.Join(conf.PATH_DATA, "temp"), 0700); err != nil {
		t.Fatal(err)
	}

	var hits int
	var gotAuth, gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotAuth, gotCookie = r.Header.Get("Authorization"), r.Header.Get("Cookie")
		io.WriteString(w, "payload")
	}))
	defer srv.Close()
	ftpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ftpLn.Close()
	ftpConns := make(chan struct{}, 1)
	go func() {
		if c, err := ftpLn.Accept(); err == nil {
			ftpConns <- struct{}{}
			c.Close()
		}
	}()

	conf.UPLOAD_URL, conf.UPLOAD_FTP = false, true
	for _, u := range []string{srv.URL + "/data.txt", "ftp://" + ftpLn.Addr().String() + "/data.txt"} {
		params, files, err := ParseMultipartForm(formRequest(t, [][2]string{{"upload_url", u}}))
		assert.Nil(t, params)
		assert.Empty(t, files)
		if assert.Error(t, err, u) {
			assert.Equal(t, ErrUploadURLDisabled, err.Error())
		}
	}
	assert.Equal(t, 0, hits, "no http request with [Uploads] url=false")
	select {
	case <-ftpConns:
		t.Error("ftp connection made with [Uploads] url=false")
	case <-time.After(100 * time.Millisecond):
	}

	conf.UPLOAD_URL = true
	r := formRequest(t, [][2]string{{"upload_url", srv.URL + "/data.txt"}})
	r.Header.Set("Authorization", "bearer secret-token")
	r.Header.Set("Cookie", "session=abc")
	_, files, err := ParseMultipartForm(r)
	defer file.RemoveAllFormFiles(files)
	if assert.NoError(t, err) {
		assert.Equal(t, "data.txt", files["upload_url"].Name)
	}
	assert.Equal(t, 1, hits)
	assert.Empty(t, gotAuth, "Authorization must not be forwarded")
	assert.Empty(t, gotCookie, "Cookie must not be forwarded")
}
