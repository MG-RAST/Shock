package integration_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDownloadPost copies a node (data + attributes) to a Shock server, here the
// same one, directly and behind a path prefix.
func TestDownloadPost(t *testing.T) {
	content := []byte("node copied with download_post\n")
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, _ := w.CreateFormFile("upload", "copy_me.txt")
	fw.Write(content)
	aw, _ := w.CreateFormFile("attributes", "attr.json")
	json.NewEncoder(aw).Encode(map[string]interface{}{"project": "download_post", "n": 3})
	assert.NoError(t, w.Close())
	sr := parseStandardResponse(t, doRequest(t, "POST", "/node", user1Auth, &buf, w.FormDataContentType()))
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	src := parseNodeData(t, sr)
	cleanupNode(t, user1Auth, src.Id)

	// The same server behind a path prefix: post_url's path must be kept.
	target, _ := url.Parse(serverURL)
	proxy := httptest.NewServer(http.StripPrefix("/shock-api", httputil.NewSingleHostReverseProxy(target)))
	defer proxy.Close()

	for _, postURL := range []string{serverURL, proxy.URL + "/shock-api"} {
		sr = parseStandardResponse(t, doRequest(t, "GET", "/node/"+src.Id+"?download_post&post_url="+url.QueryEscape(postURL), user1Auth, nil, ""))
		if !assert.Equal(t, http.StatusOK, sr.Status, "post_url=%s errors: %v", postURL, sr.Error) {
			continue
		}
		copied := parseNodeData(t, sr)
		if !assert.NotEmpty(t, copied.Id) {
			continue
		}
		cleanupNode(t, user1Auth, copied.Id)
		assert.NotEqual(t, src.Id, copied.Id)

		sr = parseStandardResponse(t, doRequest(t, "GET", "/node/"+copied.Id, user1Auth, nil, ""))
		got := parseNodeData(t, sr)
		assert.Equal(t, "copy_me.txt", got.File.Name)
		assert.Equal(t, src.File.Checksum["md5"], got.File.Checksum["md5"])
		assert.Equal(t, "download_post", got.Attributes["project"])
	}
}
