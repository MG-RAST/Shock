package integration_test

// Input limits: part counts and numbers, attributes file size, expiration,
// index part syntax, the samtools region and archive unpacking.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// limFile is a file field of a multipart request.
type limFile struct {
	field   string
	name    string
	content []byte
}

// limReply is a decoded JSON reply of the server.
type limReply struct {
	HTTP   int
	Errors []string
	Data   json.RawMessage
}

// limDo sends a multipart request with the given fields and files (no body
// if both are empty) and decodes the JSON reply.
func limDo(t *testing.T, method, path, auth string, fields [][2]string, files []limFile) limReply {
	t.Helper()
	var body io.Reader
	contentType := ""
	if len(fields) > 0 || len(files) > 0 {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for _, f := range fields {
			mw.WriteField(f[0], f[1])
		}
		for _, f := range files {
			w, err := mw.CreateFormFile(f.field, f.name)
			if err != nil {
				t.Fatal(err)
			}
			w.Write(f.content)
		}
		mw.Close()
		body, contentType = &buf, mw.FormDataContentType()
	}
	resp := doRequest(t, method, path, auth, body, contentType)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading reply: %v", err)
	}
	var sr standardResponse
	if err = json.Unmarshal(b, &sr); err != nil {
		t.Fatalf("decoding reply %.300s: %v", b, err)
	}
	return limReply{HTTP: resp.StatusCode, Errors: sr.Error, Data: sr.Data}
}

// limGet sends a GET and returns the status and the raw body.
func limGet(t *testing.T, path, auth string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", path, auth, nil, "")
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading reply: %v", err)
	}
	return resp.StatusCode, b
}

// limNode returns node id as a generic map.
func limNode(t *testing.T, id string) map[string]interface{} {
	t.Helper()
	r := limDo(t, "GET", "/node/"+id, user1Auth, nil, nil)
	if r.HTTP != http.StatusOK {
		t.Fatalf("GET node %s: %d %v", id, r.HTTP, r.Errors)
	}
	var n map[string]interface{}
	if err := json.Unmarshal(r.Data, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// limCreated returns the id of the node in a successful create reply and
// removes the node after the test.
func limCreated(t *testing.T, r limReply) string {
	t.Helper()
	if r.HTTP != http.StatusOK {
		t.Fatalf("create: %d %v", r.HTTP, r.Errors)
	}
	var n struct {
		Id string `json:"id"`
	}
	if err := json.Unmarshal(r.Data, &n); err != nil || n.Id == "" {
		t.Fatalf("create: no node id in %s", r.Data)
	}
	cleanupNode(t, user1Auth, n.Id)
	return n.Id
}

// limErrorContains checks a 400 reply whose error contains want.
func limErrorContains(t *testing.T, r limReply, want string, msgAndArgs ...interface{}) {
	t.Helper()
	assert.Equal(t, http.StatusBadRequest, r.HTTP, msgAndArgs...)
	if assert.Len(t, r.Errors, 1, msgAndArgs...) {
		assert.Contains(t, r.Errors[0], want, msgAndArgs...)
	}
}

// limTempUnpackDirs lists the unpack directories in the server's data/temp,
// or skips the test if the data directory is not known.
func limTempUnpackDirs(t *testing.T) []string {
	t.Helper()
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server data directory")
	}
	c, err := conf.ReadINI(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dataDir, err := c.String("Paths", "data")
	if err != nil || dataDir == "" {
		t.Skip("no [Paths] data in SHOCK_CONFIG")
	}
	dirs, _ := filepath.Glob(filepath.Join(dataDir, "temp", "unpack-*"))
	return dirs
}

func TestLimPartsCount(t *testing.T) {
	r := limDo(t, "POST", "/node", user1Auth, [][2]string{{"parts", "1000001"}}, nil)
	limErrorContains(t, r, "parts value cannot be greater than 1000000")
	r = limDo(t, "POST", "/node", user1Auth, [][2]string{{"parts", "2000000"}}, nil)
	limErrorContains(t, r, "parts value cannot be greater than 1000000")

	// counts above the earlier limit of 10000, up to the largest one, are accepted
	for _, count := range []int{10001, 1000000} {
		id := limCreated(t, limDo(t, "POST", "/node", user1Auth, [][2]string{{"parts", strconv.Itoa(count)}}, nil))
		parts, _ := limNode(t, id)["parts"].(map[string]interface{})
		assert.Equal(t, float64(count), parts["count"], "parts=%d", count)
	}
}

func TestLimPartNumber(t *testing.T) {
	id := limCreated(t, limDo(t, "POST", "/node", user1Auth, [][2]string{{"parts", "unknown"}}, nil))

	r := limDo(t, "PUT", "/node/"+id, user1Auth, nil, []limFile{{"1000001", "p", []byte("x")}})
	limErrorContains(t, r, "part number out of range: 1000001 (the largest part number is 1000000)")
	parts, _ := limNode(t, id)["parts"].(map[string]interface{})
	assert.Equal(t, float64(0), parts["count"])

	// part numbers up to the limit are accepted. Part 1 goes first: the first
	// update of a node also stores a revision holding the parts list, and two
	// lists of 1000000 entries pass the 16 MB document limit.
	for _, key := range []string{"1", "1000000"} {
		r = limDo(t, "PUT", "/node/"+id, user1Auth, nil, []limFile{{key, "p", []byte("x")}})
		assert.Equal(t, http.StatusOK, r.HTTP, "part %s: %v", key, r.Errors)
	}
	parts, _ = limNode(t, id)["parts"].(map[string]interface{})
	assert.Equal(t, float64(1000000), parts["count"])
	assert.Equal(t, float64(2), parts["length"])
}

func TestLimExpiration(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)

	for _, c := range [][2]string{
		{"1000000D", "lies more than 290 years ahead"},
		{"106752D", "lies more than 290 years ahead"},
		{"99999999999999999999M", "is not a valid number"},
	} {
		r := limDo(t, "PUT", "/node/"+id, user1Auth, [][2]string{{"expiration", c[0]}}, nil)
		limErrorContains(t, r, c[1], "expiration=%s", c[0])
		assert.Equal(t, "0001-01-01T00:00:00Z", limNode(t, id)["expiration"], "expiration=%s", c[0])
	}

	r := limDo(t, "PUT", "/node/"+id, user1Auth, [][2]string{{"expiration", "36500D"}}, nil)
	if assert.Equal(t, http.StatusOK, r.HTTP, "%v", r.Errors) {
		exp, err := time.Parse(time.RFC3339, limNode(t, id)["expiration"].(string))
		if assert.NoError(t, err) {
			assert.True(t, exp.After(time.Now().AddDate(99, 0, 0)), "expiration %s", exp)
		}
	}
}

func TestLimAttributesFile(t *testing.T) {
	big := make([]byte, 16*1024*1024+1)
	want := "attributes file is larger than the limit of 16777216 bytes (16 MiB)"

	r := limDo(t, "POST", "/node", user1Auth, nil, []limFile{{"attributes", "a.json", big}})
	limErrorContains(t, r, want)

	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	r = limDo(t, "PUT", "/node/"+id, user1Auth, nil, []limFile{{"attributes", "a.json", big}})
	limErrorContains(t, r, want)
	assert.Nil(t, limNode(t, id)["attributes"])

	// unpacking an archive reads an attributes file the same way
	var tbuf bytes.Buffer
	tw := tar.NewWriter(&tbuf)
	tw.WriteHeader(&tar.Header{Name: "f.txt", Mode: 0644, Typeflag: tar.TypeReg, Size: 2})
	tw.Write([]byte("ok"))
	tw.Close()
	archiveID := createNodeWithFile(t, user1Auth, "a.tar", tbuf.Bytes())
	cleanupNode(t, user1Auth, archiveID)
	r = limDo(t, "POST", "/node", user1Auth, [][2]string{{"unpack_node", archiveID}, {"archive_format", "tar"}}, []limFile{{"attributes", "a.json", big}})
	limErrorContains(t, r, want)

	// a small attributes file still works
	id2 := limCreated(t, limDo(t, "POST", "/node", user1Auth, nil, []limFile{{"attributes", "a.json", []byte(`{"lim":"ok"}`)}}))
	assert.Equal(t, map[string]interface{}{"lim": "ok"}, limNode(t, id2)["attributes"])
}

func TestLimIndexPartExtraDash(t *testing.T) {
	id := createNodeWithFile(t, user1Auth, "lines.txt", []byte("a\nb\nc\n"))
	cleanupNode(t, user1Auth, id)
	r := limDo(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	if !assert.Equal(t, http.StatusOK, r.HTTP, "%v", r.Errors) {
		return
	}
	if lockErr := limWaitIndex(t, id, "line"); !assert.Equal(t, "", lockErr) {
		return
	}

	for _, part := range []string{"1-2-x", "1-2-3", "1--2"} {
		status, b := limGet(t, "/node/"+id+"?download&index=line&part="+part, user1Auth)
		assert.Equal(t, http.StatusBadRequest, status, "part=%s: %.300s", part, b)
		assert.Contains(t, string(b), "Invalid index record range", "part=%s", part)
	}
	status, b := limGet(t, "/node/"+id+"?download&index=line&part=1-2", user1Auth)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "a\nb\n", string(b))
}

// limWaitIndex waits until index name of node id is no longer being built
// and returns the error of the build ("" if it was built).
func limWaitIndex(t *testing.T, id, name string) string {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		indexes, _ := limNode(t, id)["indexes"].(map[string]interface{})
		info, has := indexes[name].(map[string]interface{})
		if !has {
			continue
		}
		locked, isLocked := info["locked"].(map[string]interface{})
		if !isLocked {
			return ""
		}
		if e, _ := locked["error"].(string); e != "" {
			return e
		}
	}
	t.Fatalf("timeout waiting for index %s of node %s", name, id)
	return ""
}

func TestLimChunkRecordSam(t *testing.T) {
	sam := "@HD\tVN:1.0\tSO:unsorted\n@SQ\tSN:ref\tLN:45\nread1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII\n"
	id := createNodeWithFile(t, user1Auth, "x.sam", []byte(sam))
	cleanupNode(t, user1Auth, id)
	r := limDo(t, "PUT", "/node/"+id+"/index/chunkrecord", user1Auth, nil, nil)
	if !assert.Equal(t, http.StatusOK, r.HTTP, "%v", r.Errors) {
		return
	}
	assert.Equal(t, "chunkrecord index is not supported for SAM files", limWaitIndex(t, id, "chunkrecord"))
}

func TestLimBaiRegion(t *testing.T) {
	id := createNodeWithFile(t, user1Auth, "x.bam", []byte("not a bam file"))
	cleanupNode(t, user1Auth, id)
	for _, region := range []string{"-o/tmp/lim-out", "--output=/tmp/lim-out", "chr1 1", "*chr1"} {
		status, b := limGet(t, "/node/"+id+"?download&index=bai&region="+strings.ReplaceAll(region, " ", "%20"), user1Auth)
		assert.Equal(t, http.StatusBadRequest, status, "region=%q: %.300s", region, b)
		assert.Contains(t, string(b), "invalid region", "region=%q", region)
	}
	// a region in samtools syntax and "*" (the unmapped reads) pass the check
	// (samtools itself may be missing or fail)
	for _, region := range []string{"chr1:1,000-2,000", "*"} {
		status, b := limGet(t, "/node/"+id+"?download&index=bai&region="+region, user1Auth)
		assert.NotEqual(t, http.StatusBadRequest, status, "region=%q: %.300s", region, b)
	}
}

func TestLimUnpackEntries(t *testing.T) {
	// one more directory entry than the default max_unpack_entries
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for i := 0; i < 100001; i++ {
		if err := tw.WriteHeader(&tar.Header{Name: "d/", Mode: 0755, Typeflag: tar.TypeDir}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gw.Close()
	archiveID := createNodeWithFile(t, user1Auth, "many.tar.gz", buf.Bytes())
	cleanupNode(t, user1Auth, archiveID)

	before := limTempUnpackDirs(t)
	r := limDo(t, "POST", "/node", user1Auth, [][2]string{{"unpack_node", archiveID}, {"archive_format", "tar.gz"}}, nil)
	limErrorContains(t, r, "archive has more than 100000 entries (limit max_unpack_entries)")
	assert.Equal(t, before, limTempUnpackDirs(t), "unpack directories left in temp")
}
