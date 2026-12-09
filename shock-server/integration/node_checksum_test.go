package integration_test

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestUploadSha256Checksum(t *testing.T) {
	content := []byte(fmt.Sprintf("sha256 test content %d\n", time.Now().UnixNano()))
	nodeID := createNodeWithFile(t, user1Auth, "sha.txt", content)
	cleanupNode(t, user1Auth, nodeID)

	sr := parseStandardResponse(t, doRequest(t, "GET", "/node/"+nodeID, user1Auth, nil, ""))
	if !assert.Equal(t, http.StatusOK, sr.Status) {
		return
	}
	nd := parseNodeData(t, sr)
	assert.Equal(t, fmt.Sprintf("%x", md5.Sum(content)), nd.File.Checksum["md5"])
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	assert.Equal(t, sha, nd.File.Checksum["sha256"])

	// The sha256 is queryable.
	pr := parsePaginatedResponse(t, doRequest(t, "GET", "/node?querynode&file.checksum.sha256="+sha, user1Auth, nil, ""))
	if !assert.Equal(t, http.StatusOK, pr.Status) {
		return
	}
	nodes := parseNodeList(t, pr.Data)
	if assert.Len(t, nodes, 1) {
		assert.Equal(t, nodeID, nodes[0].Id)
	}
}

func TestPartsUploadSha256Checksum(t *testing.T) {
	parts := [][]byte{[]byte("first part of the file\n"), []byte("second part of the file\n")}
	whole := append(append([]byte{}, parts[0]...), parts[1]...)

	// Create a node expecting two parts.
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	assert.NoError(t, w.WriteField("parts", "2"))
	assert.NoError(t, w.Close())
	sr := parseStandardResponse(t, doRequest(t, "POST", "/node", user1Auth, &buf, w.FormDataContentType()))
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	nodeID := parseNodeData(t, sr).Id
	cleanupNode(t, user1Auth, nodeID)

	for i, p := range parts {
		var pb bytes.Buffer
		pw := multipart.NewWriter(&pb)
		fw, err := pw.CreateFormFile(fmt.Sprintf("%d", i+1), "part")
		if !assert.NoError(t, err) {
			return
		}
		fw.Write(p)
		assert.NoError(t, pw.Close())
		sr := parseStandardResponse(t, doRequest(t, "PUT", "/node/"+nodeID, user1Auth, &pb, pw.FormDataContentType()))
		if !assert.Equal(t, http.StatusOK, sr.Status, "part %d errors: %v", i+1, sr.Error) {
			return
		}
		if i == 0 {
			// Each part entry is [name, md5, sha256] while the upload is incomplete.
			var nd struct {
				Parts struct {
					Parts [][]string `json:"parts"`
				} `json:"parts"`
			}
			if assert.NoError(t, json.Unmarshal(sr.Data, &nd)) && assert.NotEmpty(t, nd.Parts.Parts) &&
				assert.Len(t, nd.Parts.Parts[0], 3) {
				assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(p)), nd.Parts.Parts[0][2])
			}
		}
	}

	// Parts are assembled asynchronously; wait for the checksum to appear.
	want := fmt.Sprintf("%x", sha256.Sum256(whole))
	var got string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		nd := parseNodeData(t, parseStandardResponse(t, doRequest(t, "GET", "/node/"+nodeID, user1Auth, nil, "")))
		if got = nd.File.Checksum["sha256"]; got != "" {
			assert.Equal(t, int64(len(whole)), nd.File.Size)
			break
		}
	}
	assert.Equal(t, want, got)
}
