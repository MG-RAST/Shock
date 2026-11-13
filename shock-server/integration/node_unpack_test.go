package integration_test

import (
	"archive/tar"
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// buildTar returns a tar archive; names ending in "/" become directories.
func buildTar(t *testing.T, entries map[string]string, order []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range order {
		hdr := &tar.Header{Name: name, Mode: 0644, Typeflag: tar.TypeReg, Size: int64(len(entries[name]))}
		if strings.HasSuffix(name, "/") {
			hdr = &tar.Header{Name: name, Mode: 0755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			tw.Write([]byte(entries[name]))
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// unpackNode posts unpack_node for archiveID and returns the response.
func unpackNode(t *testing.T, auth, archiveID, format string) standardResponse {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("unpack_node", archiveID)
	mw.WriteField("archive_format", format)
	mw.Close()
	return parseStandardResponse(t, doRequest(t, "POST", "/node", auth, &buf, mw.FormDataContentType()))
}

func TestUnpackNodeTarWithSubdirs(t *testing.T) {
	entries := map[string]string{"top/": "", "top/sub/": "", "top/sub/f.txt": "nested", "g.txt": "flat!"}
	archiveID := createNodeWithFile(t, user1Auth, "a.tar", buildTar(t, entries, []string{"top/", "top/sub/", "top/sub/f.txt", "g.txt"}))
	cleanupNode(t, user1Auth, archiveID)

	sr := unpackNode(t, user1Auth, archiveID, "tar")
	if !assert.Equal(t, http.StatusOK, sr.Status, "errors: %v", sr.Error) {
		return
	}
	nodes := parseNodeList(t, sr.Data)
	var got []string
	for _, n := range nodes {
		cleanupNode(t, user1Auth, n.Id)
		got = append(got, fmt.Sprintf("%s:%d", n.File.Name, n.File.Size))
	}
	sort.Strings(got)
	assert.Equal(t, []string{"f.txt:6", "g.txt:5"}, got)
}

func TestUnpackNodeRejectsEscapingEntry(t *testing.T) {
	for _, bad := range []string{"../escape.txt", "/abs/escape.txt", "a/../../escape.txt"} {
		entries := map[string]string{"ok.txt": "ok", bad: "evil"}
		archiveID := createNodeWithFile(t, user1Auth, "bad.tar", buildTar(t, entries, []string{"ok.txt", bad}))
		cleanupNode(t, user1Auth, archiveID)

		sr := unpackNode(t, user1Auth, archiveID, "tar")
		assert.Equal(t, http.StatusBadRequest, sr.Status, bad)
		assert.Contains(t, strings.Join(sr.Error, " "), "invalid archive entry name", bad)
		if sr.Status == http.StatusOK {
			for _, n := range parseNodeList(t, sr.Data) {
				cleanupNode(t, user1Auth, n.Id)
			}
		}
	}
}
