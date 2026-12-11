package integration_test

// Virtual nodes whose sources are virtual nodes, or whose sources cannot be
// read, used to panic in the request (nil FileInfo of the nested reader, empty
// reader list); the client saw the connection dropped. Nested sources now give
// the bytes of the inner sources in order, unreadable ones a 500 with a message.

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// crashDo sends a request as user1 and returns status and body, or the
// transport error (a dropped connection) instead of failing the test.
func crashDo(t *testing.T, method, path string, body io.Reader, ctype string) (int, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(method, serverURL+path, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", user1Auth)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// crashErrors returns the error list of a JSON response body.
func crashErrors(b []byte) []string {
	var sr standardResponse
	json.Unmarshal(b, &sr)
	return sr.Error
}

// crashUpload creates a node with content as user1, deleted after the test.
func crashUpload(t *testing.T, name string, content []byte) string {
	t.Helper()
	id := createNodeWithFile(t, user1Auth, name, content)
	cleanupNode(t, user1Auth, id)
	// sources come back in creation order
	time.Sleep(20 * time.Millisecond)
	return id
}

// crashVirtual creates a virtual node over sources as user1 and returns its
// node data; the node is deleted after the test (before its sources).
func crashVirtual(t *testing.T, sources ...string) nodeData {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("type", "virtual")
	w.WriteField("source", strings.Join(sources, ","))
	w.Close()
	status, b, err := crashDo(t, "POST", "/node", &buf, w.FormDataContentType())
	if !assert.NoError(t, err, "creating virtual node over %v: connection dropped", sources) {
		t.FailNow()
	}
	if !assert.Equal(t, http.StatusOK, status, "creating virtual node over %v: %.300s", sources, b) {
		t.FailNow()
	}
	var sr standardResponse
	if err := json.Unmarshal(b, &sr); err != nil {
		t.Fatalf("decoding %.300s: %v", b, err)
	}
	nd := parseNodeData(t, sr)
	cleanupNode(t, user1Auth, nd.Id)
	time.Sleep(20 * time.Millisecond)
	return nd
}

// crashGet GETs path as user1 and asserts a response (no dropped connection).
func crashGet(t *testing.T, path string) (int, []byte) {
	t.Helper()
	status, b, err := crashDo(t, "GET", path, nil, "")
	assert.NoError(t, err, "GET %s: connection dropped", path)
	return status, b
}

func crashMD5(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

func TestCrashVirtualOfVirtual(t *testing.T) {
	c1, c2, c3 := []byte("crash one\n"), []byte("crash two two\n"), []byte("crash three three three\n")
	s1 := crashUpload(t, "c1.txt", c1)
	s2 := crashUpload(t, "c2.txt", c2)
	v1 := crashVirtual(t, s1, s2)
	s3 := crashUpload(t, "c3.txt", c3)
	all := append(append(append([]byte{}, c1...), c2...), c3...)

	// v1 comes before s3 in creation order
	v2 := crashVirtual(t, v1.Id, s3)
	assert.Equal(t, int64(len(all)), v2.File.Size)
	assert.Equal(t, crashMD5(all), v2.File.Checksum["md5"])
	// a third level
	v3 := crashVirtual(t, v2.Id)
	assert.Equal(t, int64(len(all)), v3.File.Size)
	assert.Equal(t, crashMD5(all), v3.File.Checksum["md5"])

	for _, id := range []string{v2.Id, v3.Id} {
		status, b := crashGet(t, "/node/"+id+"?download")
		assert.Equal(t, http.StatusOK, status, "%s: %.300s", id, b)
		assert.Equal(t, string(all), string(b), id)

		// ranges inside one source, across the nested sources and up to the end
		for _, r := range [][2]int{{0, 3}, {2, 5}, {7, 20}, {len(c1) + 1, len(c2) + 4}, {5, len(all) - 5}, {len(all) - 4, 4}} {
			status, b = crashGet(t, "/node/"+id+"?download&seek="+strconv.Itoa(r[0])+"&length="+strconv.Itoa(r[1]))
			assert.Equal(t, http.StatusOK, status, "%s %v: %.300s", id, r, b)
			assert.Equal(t, string(all[r[0]:r[0]+r[1]]), string(b), "%s %v", id, r)
		}

		// the virtual size index, generated on first use
		for part := 1; part <= (len(all)+6)/7; part++ {
			status, b = crashGet(t, "/node/"+id+"?download&index=size&chunk_size=7&part="+strconv.Itoa(part))
			assert.Equal(t, http.StatusOK, status, "%s part %d: %.300s", id, part, b)
			end := part * 7
			if end > len(all) {
				end = len(all)
			}
			assert.Equal(t, string(all[(part-1)*7:end]), string(b), "%s part %d", id, part)
		}
	}
}

// crashSetParts overwrites file.virtual_parts of node id in the database: to
// nest a virtual node without the create request, or to name a source that is
// gone, as left behind by a source deleted while the virtual node was created.
func crashSetParts(t *testing.T, id string, parts []string) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := db.Collection("Nodes").UpdateOne(ctx, db.M{"id": id}, db.M{"$set": db.M{"file.virtual_parts": parts}})
	if err != nil || res.MatchedCount != 1 {
		t.Fatalf("setting virtual_parts of %s: %v (matched %d)", id, err, res.MatchedCount)
	}
}

func TestCrashVirtualUnreadableSource(t *testing.T) {
	c1, c2 := []byte("crash source a\n"), []byte("crash source b\n")
	s1 := crashUpload(t, "a.txt", c1)
	v1 := crashVirtual(t, s1)
	s2 := crashUpload(t, "b.txt", c2)
	// v2 over v1 and s2 (in this order), nested in the database: v1 has the
	// bytes of s1, so size and checksum of v2 stay right
	v2 := crashVirtual(t, s1, s2)
	crashSetParts(t, v2.Id, []string{v1.Id, s2})
	queries := []string{"?download", "?download&seek=1&length=3", "?download&index=size&chunk_size=4&part=1"}

	t.Run("nested_readable", func(t *testing.T) {
		// a virtual node has no size index: the first request generates it
		status, b := crashGet(t, "/node/"+v1.Id+"?download&index=size&chunk_size=4&part=2")
		assert.Equal(t, http.StatusOK, status, "%.300s", b)
		assert.Equal(t, string(c1[4:8]), string(b))

		all := string(c1) + string(c2)
		for q, want := range map[string]string{"?download": all, "?download&seek=12&length=6": all[12:18], "?download&index=size&chunk_size=4&part=4": all[12:16]} {
			status, b := crashGet(t, "/node/"+v2.Id+q)
			assert.Equal(t, http.StatusOK, status, "%s: %.300s", q, b)
			assert.Equal(t, want, string(b), q)
		}
	})

	expect500 := func(t *testing.T, id string) {
		t.Helper()
		for _, q := range queries {
			status, b := crashGet(t, "/node/"+id+q)
			assert.Equal(t, http.StatusInternalServerError, status, "%s%s: %.300s", id, q, b)
			if errs := crashErrors(b); assert.Len(t, errs, 1, "%s%s", id, q) {
				assert.Contains(t, errs[0], "node.FileReader", "%s%s", id, q)
			}
		}
	}

	t.Run("inner_source_file_missing", func(t *testing.T) {
		dataFile := prB4DataFile(t, s1)
		aside := dataFile + ".crash"
		if err := os.Rename(dataFile, aside); err != nil {
			t.Fatalf("moving data file aside: %v", err)
		}
		restored := false
		t.Cleanup(func() {
			if !restored {
				os.Rename(aside, dataFile)
			}
		})
		expect500(t, v2.Id)
		if err := os.Rename(aside, dataFile); err != nil {
			t.Fatalf("restoring data file: %v", err)
		}
		restored = true
		status, b := crashGet(t, "/node/"+v2.Id+"?download")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, string(c1)+string(c2), string(b))
	})

	t.Run("source_node_gone", func(t *testing.T) {
		// one source gone, all sources gone (empty reader list), a nested virtual node over those
		for _, parts := range [][]string{{s1, "crash-no-such-node"}, {"crash-no-such-node"}} {
			crashSetParts(t, v1.Id, parts)
			expect500(t, v1.Id)
			expect500(t, v2.Id)
		}
		crashSetParts(t, v1.Id, []string{s1})
		status, b := crashGet(t, "/node/"+v2.Id+"?download")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, string(c1)+string(c2), string(b))
	})

	// the server is still up
	status, _ := crashGet(t, "/")
	assert.Equal(t, http.StatusOK, status)
}
