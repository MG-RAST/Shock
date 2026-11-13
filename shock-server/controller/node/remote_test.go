package node_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	shocknode "github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// dbReady is true when SHOCK_TEST_MONGO names a MongoDB host for the
// database-backed tests; otherwise those tests are skipped.
var dbReady bool

func TestMain(m *testing.M) {
	// handlers log through the package logger; with an empty LOG_OUTPUT the
	// messages are discarded
	logger.Initialize()
	dir, err := os.MkdirTemp("", "shock-controller-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	conf.PATH_DATA = dir
	if err := os.Mkdir(dir+"/temp", 0700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if host := os.Getenv("SHOCK_TEST_MONGO"); host != "" {
		conf.MONGODB_HOSTS = host
		conf.MONGODB_DATABASE = "shock_controller_unit_test"
		if err := db.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "db.Initialize:", err)
			os.Exit(1)
		}
		if err := shocknode.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "node.Initialize:", err)
			os.Exit(1)
		}
		dbReady = true
	}
	code := m.Run()
	if dbReady {
		db.Drop()
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

// countingServer counts the requests it receives.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("payload"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func errorText(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Error []string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	return strings.Join(body.Error, " ")
}

// TestCreateUploadURLDisabled checks that POST /node with upload_url is
// refused with 400 and no request to the URL when [Uploads] url=false.
func TestCreateUploadURLDisabled(t *testing.T) {
	origWrite, origURL := conf.ANON_WRITE, conf.UPLOAD_URL
	t.Cleanup(func() { conf.ANON_WRITE, conf.UPLOAD_URL = origWrite, origURL })
	conf.ANON_WRITE, conf.UPLOAD_URL = true, false

	target, hits := countingServer(t)
	server := httptest.NewServer(setupTestRouter())
	defer server.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("upload_url", target.URL+"/data.txt")
	mw.Close()
	resp, err := http.Post(server.URL+"/node", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, errorText(t, resp), request.ErrUploadURLDisabled)
	assert.Equal(t, int32(0), hits.Load(), "no request to the upload_url source")
}

// TestDownloadPostDisabled checks that download_post is refused with 400 and
// no request to post_url when [Uploads] download_post=false.
func TestDownloadPostDisabled(t *testing.T) {
	if !dbReady {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	origRead, origPost := conf.ANON_READ, conf.DOWNLOAD_POST
	t.Cleanup(func() { conf.ANON_READ, conf.DOWNLOAD_POST = origRead, origPost })
	conf.ANON_READ, conf.DOWNLOAD_POST = true, false

	n, err := shocknode.CreateNodeUpload(&user.User{Uuid: "public"}, map[string]string{}, file.FormFiles{})
	if err != nil {
		t.Fatal(err)
	}
	target, hits := countingServer(t)
	server := httptest.NewServer(setupTestRouter())
	defer server.Close()

	resp, err := http.Get(server.URL + "/node/" + n.Id + "?download_post&post_url=" + url.QueryEscape(target.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, errorText(t, resp), "download_post is disabled on this server")
	assert.Equal(t, int32(0), hits.Load(), "no request to post_url")
}
