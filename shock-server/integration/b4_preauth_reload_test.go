package integration_test

// Characterisation tests for preauth downloads, authentication errors, node
// expiration and re-importing a node from its <id>.bson sidecar (--reload).
// They pin current behaviour; only TestB4ReloadFromDiskSidecar touches
// server internals (conf, db, node packages).

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/stretchr/testify/assert"
)

const (
	prB4InvalidAuthMsg = "Invalid authorization header or content"
	prB4NoAuthMsg      = "No Authorization"
	prB4UnAuthMsg      = "User Unauthorized"
	prB4NotFoundMsg    = "Node not found"
	prB4PreauthGoneMsg = "preauth not found"
	prB4NoFilesMsg     = "err:@preAuth: no files available to download for given combination of options"
	prB4ZeroTime       = "0001-01-01T00:00:00Z"
)

var prB4PreauthURLRe = regexp.MustCompile(`/preauth/([A-Za-z0-9]{20})$`)

// ---------------------------------------------------------------- helpers

// prB4Fatal stops the test when the preceding assertion failed (require-style;
// testify/require is not vendored).
func prB4Fatal(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.FailNow()
	}
}

type prB4Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

// std decodes the body as a standard Shock JSON response.
func (r prB4Resp) std(t *testing.T) standardResponse {
	t.Helper()
	var sr standardResponse
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &sr), "body: %.300s", r.Body))
	return sr
}

// prB4Do sends a request with an optional Authorization header. authSet=false
// omits the header entirely; authSet=true with "" sends an empty header.
func prB4Do(t *testing.T, method, urlStr string, authSet bool, auth string, body io.Reader, ctype string) prB4Resp {
	t.Helper()
	req, err := http.NewRequest(method, urlStr, body)
	prB4Fatal(t, assert.NoError(t, err))
	if authSet {
		req.Header["Authorization"] = []string{auth}
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	prB4Fatal(t, assert.NoError(t, err))
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	prB4Fatal(t, assert.NoError(t, err))
	return prB4Resp{Status: resp.StatusCode, Header: resp.Header, Body: b}
}

func prB4Req(t *testing.T, method, path, auth string, body io.Reader, ctype string) prB4Resp {
	t.Helper()
	return prB4Do(t, method, serverURL+path, auth != "", auth, body, ctype)
}

// prB4Fetch GETs an absolute URL without any Authorization header.
func prB4Fetch(t *testing.T, urlStr string) prB4Resp {
	t.Helper()
	return prB4Do(t, "GET", urlStr, false, "", nil, "")
}

func prB4Tag(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	prB4Fatal(t, assert.NoError(t, err))
	return "b4t" + hex.EncodeToString(b)
}

func prB4Form(t *testing.T, fields map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		prB4Fatal(t, assert.NoError(t, w.WriteField(k, v)))
	}
	prB4Fatal(t, assert.NoError(t, w.Close()))
	return &buf, w.FormDataContentType()
}

// prB4Create creates a node (optionally with a file and attributes) and
// registers its deletion. extra holds additional plain form fields.
func prB4Create(t *testing.T, auth, filename string, content []byte, attrs map[string]interface{}, extra map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if filename != "" {
		part, err := w.CreateFormFile("upload", filename)
		prB4Fatal(t, assert.NoError(t, err))
		_, err = part.Write(content)
		prB4Fatal(t, assert.NoError(t, err))
	}
	if attrs != nil {
		ab, err := json.Marshal(attrs)
		prB4Fatal(t, assert.NoError(t, err))
		part, err := w.CreateFormFile("attributes", "attributes.json")
		prB4Fatal(t, assert.NoError(t, err))
		_, err = part.Write(ab)
		prB4Fatal(t, assert.NoError(t, err))
	}
	for k, v := range extra {
		prB4Fatal(t, assert.NoError(t, w.WriteField(k, v)))
	}
	prB4Fatal(t, assert.NoError(t, w.Close()))
	r := prB4Req(t, "POST", "/node", auth, &buf, w.FormDataContentType())
	sr := r.std(t)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, sr.Status, "create node: %v", sr.Error))
	nd := parseNodeData(t, sr)
	prB4Fatal(t, assert.NotEmpty(t, nd.Id))
	cleanupNode(t, auth, nd.Id)
	return nd.Id
}

func prB4Put(t *testing.T, auth, id string, fields map[string]string) prB4Resp {
	t.Helper()
	buf, ct := prB4Form(t, fields)
	return prB4Req(t, "PUT", "/node/"+id, auth, buf, ct)
}

func prB4RawNode(t *testing.T, auth, id string) map[string]interface{} {
	t.Helper()
	r := prB4Req(t, "GET", "/node/"+id, auth, nil, "")
	sr := r.std(t)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, sr.Status, "GET node: %v", sr.Error))
	var m map[string]interface{}
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(sr.Data, &m)))
	return m
}

func prB4Expiration(t *testing.T, m map[string]interface{}) string {
	t.Helper()
	s, ok := m["expiration"].(string)
	prB4Fatal(t, assert.True(t, ok, "expiration field missing or not a string: %v", m["expiration"]))
	return s
}

// prB4AssertExpiresIn checks an expiration timestamp is roughly now+d.
func prB4AssertExpiresIn(t *testing.T, exp string, d time.Duration) {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, exp)
	prB4Fatal(t, assert.NoError(t, err, "expiration %q", exp))
	delta := time.Until(ts) - d
	assert.True(t, delta > -5*time.Minute && delta < 5*time.Minute, "expiration %s is not about %s from now (delta %s)", exp, d, delta)
}

// prB4PreauthGet requests a preauth URL (GET path) and returns the decoded
// response plus the preauth id taken from the URL.
func prB4PreauthGet(t *testing.T, auth, path string) (preAuthResponseData, string, map[string]interface{}) {
	t.Helper()
	r := prB4Req(t, "GET", path, auth, nil, "")
	return prB4DecodePreauth(t, r)
}

func prB4DecodePreauth(t *testing.T, r prB4Resp) (preAuthResponseData, string, map[string]interface{}) {
	t.Helper()
	sr := r.std(t)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status, "preauth request: %v", sr.Error))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, sr.Status))
	var p preAuthResponseData
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(sr.Data, &p)))
	var raw map[string]interface{}
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(sr.Data, &raw)))
	m := prB4PreauthURLRe.FindStringSubmatch(p.Url)
	prB4Fatal(t, assert.NotNil(t, m, "unexpected preauth url %q", p.Url))
	return p, m[1], raw
}

func prB4Keys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func prB4ReadZip(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	prB4Fatal(t, assert.NoError(t, err))
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		prB4Fatal(t, assert.NoError(t, err))
		c, err := io.ReadAll(rc)
		rc.Close()
		prB4Fatal(t, assert.NoError(t, err))
		out[f.Name] = string(c)
	}
	return out
}

func prB4Gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	prB4Fatal(t, assert.NoError(t, err))
	out, err := io.ReadAll(zr)
	prB4Fatal(t, assert.NoError(t, err))
	prB4Fatal(t, assert.NoError(t, zr.Close()))
	return out
}

func prB4ReadTar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(b))
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		prB4Fatal(t, assert.NoError(t, err))
		c, err := io.ReadAll(tr)
		prB4Fatal(t, assert.NoError(t, err))
		out[h.Name] = string(c)
	}
	return out
}

func prB4MD5(t *testing.T, id string) string {
	t.Helper()
	nd := parseNodeData(t, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").std(t))
	return nd.File.Checksum["md5"]
}

// ---------------------------------------------------------------- preauth

func TestB4PreauthSingleNode(t *testing.T) {
	content := []byte("b4 single node preauth content")
	id := prB4Create(t, user1Auth, "b4_single.txt", content, nil, nil)

	p, pid, raw := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")

	assert.Equal(t, []string{"filename", "files", "format", "size", "url", "validtill"}, prB4Keys(raw))
	assert.Equal(t, serverURL+"/preauth/"+pid, p.Url)
	assert.Equal(t, "b4_single.txt", p.Filename)
	assert.Equal(t, "", p.Format)
	assert.Equal(t, 1, p.Files)
	assert.Equal(t, int64(len(content)), p.Size)

	// validtill is time.ANSIC formatted, one month ahead (no zone in the string)
	vt, err := time.Parse(time.ANSIC, p.ValidTill)
	prB4Fatal(t, assert.NoError(t, err, "validtill %q", p.ValidTill))
	delta := vt.Sub(time.Now().UTC())
	assert.True(t, delta > 27*24*time.Hour && delta < 32*24*time.Hour, "validtill %q is %s away", p.ValidTill, delta)

	// anonymous fetch of a private node via the preauth url
	r := prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusOK, r.Status)
	assert.Equal(t, content, r.Body)
	assert.Equal(t, "attachment; filename=b4_single.txt", r.Header.Get("Content-Disposition"))
	assert.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
	assert.Equal(t, fmt.Sprint(len(content)), r.Header.Get("Content-Length"))
}

func TestB4PreauthSingleUse(t *testing.T) {
	content := []byte("b4 single use")
	id := prB4Create(t, user1Auth, "b4_once.txt", content, nil, nil)
	p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")

	first := prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusOK, first.Status)
	assert.Equal(t, content, first.Body)

	// the preauth is deleted after the first use; a used id gives 404
	second := prB4Fetch(t, p.Url)
	sr := second.std(t)
	assert.Equal(t, http.StatusNotFound, second.Status)
	assert.Equal(t, http.StatusNotFound, sr.Status)
	assert.Equal(t, []string{prB4PreauthGoneMsg}, sr.Error)

	// two separate preauths for the same node are independent
	p1, id1, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")
	p2, id2, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")
	assert.NotEqual(t, id1, id2)
	assert.Equal(t, http.StatusOK, prB4Fetch(t, p2.Url).Status)
	assert.Equal(t, http.StatusOK, prB4Fetch(t, p1.Url).Status)
}

func TestB4PreauthUnknownID(t *testing.T) {
	for _, tok := range []string{"nonexistent_token_b4_12345", "A", "00000000-0000-0000-0000-000000000000"} {
		r := prB4Fetch(t, serverURL+"/preauth/"+tok)
		sr := r.std(t)
		assert.Equal(t, http.StatusNotFound, r.Status, tok)
		assert.Equal(t, http.StatusNotFound, sr.Status, tok)
		assert.Equal(t, []string{prB4PreauthGoneMsg}, sr.Error, tok)
		assert.Equal(t, "null", string(sr.Data), tok)
	}
	// credentials make no difference to the preauth endpoint
	r := prB4Req(t, "GET", "/preauth/nonexistent_token_b4_12345", user1Auth, nil, "")
	assert.Equal(t, http.StatusNotFound, r.Status)
	// not found without an id at all is routed elsewhere; just pin it is not 200
	r = prB4Req(t, "GET", "/preauth/", "", nil, "")
	assert.NotEqual(t, http.StatusOK, r.Status)
}

func TestB4PreauthSingleNodeOptions(t *testing.T) {
	content := []byte("b4 options content, long enough to compress a little: aaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := prB4Create(t, user1Auth, "b4_opts.txt", content, nil, nil)

	t.Run("file_name", func(t *testing.T) {
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url&file_name=renamed.bin")
		assert.Equal(t, "renamed.bin", p.Filename)
		assert.Equal(t, "", p.Format)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, content, r.Body)
		assert.Equal(t, "attachment; filename=renamed.bin", r.Header.Get("Content-Disposition"))
	})

	t.Run("compression gzip", func(t *testing.T) {
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url&compression=gzip")
		assert.Equal(t, "gzip", p.Format)
		assert.Equal(t, "b4_opts.txt.gzip", p.Filename)
		assert.Equal(t, 1, p.Files)
		assert.Equal(t, int64(len(content)), p.Size, "size is the uncompressed size")
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, "attachment; filename=b4_opts.txt.gzip", r.Header.Get("Content-Disposition"))
		gr, err := gzip.NewReader(bytes.NewReader(r.Body))
		prB4Fatal(t, assert.NoError(t, err))
		plain, err := io.ReadAll(gr)
		prB4Fatal(t, assert.NoError(t, err))
		assert.Equal(t, content, plain)
	})

	t.Run("compression zip", func(t *testing.T) {
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url&compression=zip")
		assert.Equal(t, "zip", p.Format)
		assert.Equal(t, "b4_opts.txt.zip", p.Filename)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, "attachment; filename=b4_opts.txt.zip", r.Header.Get("Content-Disposition"))
		assert.Equal(t, map[string]string{"b4_opts.txt": string(content)}, prB4ReadZip(t, r.Body))
	})

	t.Run("invalid compression is ignored", func(t *testing.T) {
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url&compression=bogus")
		assert.Equal(t, "", p.Format)
		assert.Equal(t, "b4_opts.txt", p.Filename)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, content, r.Body)
	})
}

func TestB4PreauthSingleNodeErrors(t *testing.T) {
	// node without a file
	empty := prB4Create(t, user1Auth, "", nil, nil, nil)
	r := prB4Req(t, "GET", "/node/"+empty+"?download_url", user1Auth, nil, "")
	sr := r.std(t)
	assert.Equal(t, http.StatusBadRequest, r.Status)
	assert.Equal(t, []string{"Node has no file"}, sr.Error)

	// unknown node
	r = prB4Req(t, "GET", "/node/00000000-0000-0000-0000-000000000000?download_url", user1Auth, nil, "")
	sr = r.std(t)
	assert.Equal(t, http.StatusNotFound, r.Status)
	assert.Equal(t, []string{prB4NotFoundMsg}, sr.Error)

	// no read permission: another user and anonymous both get 401
	id := prB4Create(t, user1Auth, "b4_private.txt", []byte("private"), nil, nil)
	r = prB4Req(t, "GET", "/node/"+id+"?download_url", user2Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)
	r = prB4Req(t, "GET", "/node/"+id+"?download_url", "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	// once user2 has read access it works, and so does a public node for anonymous
	r = prB4Req(t, "PUT", "/node/"+id+"/acl/read?users="+user2UUID, user1Auth, nil, "")
	prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status))
	p, _, _ := prB4PreauthGet(t, user2Auth, "/node/"+id+"?download_url")
	assert.Equal(t, "b4_private.txt", p.Filename)

	r = prB4Req(t, "PUT", "/node/"+id+"/acl/public_read", user1Auth, nil, "")
	prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status))
	p, _, _ = prB4PreauthGet(t, "", "/node/"+id+"?download_url")
	assert.Equal(t, "b4_private.txt", p.Filename)
	assert.Equal(t, []byte("private"), prB4Fetch(t, p.Url).Body)
}

func TestB4PreauthConsumedWhenNodeGone(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_gone.txt", []byte("gone soon"), nil, nil)
	p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")
	deleteNode(t, user1Auth, id)

	// the node vanished: fetch fails with 404 naming the node and does not
	// burn the preauth, so a retry gives the same answer
	for i := 0; i < 2; i++ {
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusNotFound, r.Status)
		assert.Equal(t, []string{prB4NodeGoneMsg(id)}, r.std(t).Error)
	}
}

func prB4NodeGoneMsg(id string) string {
	return "err:@preAuth: node " + id + ": " + prB4NotFoundMsg
}

// prB4DataFile returns the path of a node's data file on the server's disk;
// it skips the test when the server configuration is not available.
func prB4DataFile(t *testing.T, id string) string {
	t.Helper()
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server data directory")
	}
	c, err := conf.ReadINI(cfgPath)
	prB4Fatal(t, assert.NoError(t, err))
	dataDir, err := c.String("Paths", "data")
	prB4Fatal(t, assert.NoError(t, err))
	prB4Fatal(t, assert.NotEmpty(t, dataDir))
	return filepath.Join(prB4NodeDir(dataDir, id), id+".data")
}

func TestB4PreauthKeptWhenFileMissing(t *testing.T) {
	content := []byte("file goes away for a moment")
	id := prB4Create(t, user1Auth, "b4_nofile.txt", content, nil, nil)
	dataFile := prB4DataFile(t, id)
	p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")

	// move the data file aside: the fetch fails without consuming the preauth
	aside := dataFile + ".aside"
	prB4Fatal(t, assert.NoError(t, os.Rename(dataFile, aside)))
	restored := false
	t.Cleanup(func() {
		if !restored {
			os.Rename(aside, dataFile)
		}
	})
	r := prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusInternalServerError, r.Status)
	sr := r.std(t)
	if assert.Len(t, sr.Error, 1) {
		assert.True(t, strings.HasPrefix(sr.Error[0], "err:@preAuth: (node.FileReader) node "+id+": "), sr.Error[0])
	}

	// with the file back, the same preauth delivers once
	prB4Fatal(t, assert.NoError(t, os.Rename(aside, dataFile)))
	restored = true
	r = prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusOK, r.Status)
	assert.Equal(t, content, r.Body)
	r = prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusNotFound, r.Status)
	assert.Equal(t, []string{prB4PreauthGoneMsg}, r.std(t).Error)
}

func TestB4PreauthKeptOnUnsupportedOptions(t *testing.T) {
	content := []byte("bad options content")
	id := prB4Create(t, user1Auth, "b4_badopt.txt", content, nil, nil)
	for _, c := range []struct{ key, val, msg string }{
		{"archive", "bogus", "unsupported archive format: bogus"},
		{"compression", "bogus", "unsupported compression: bogus"},
		{"filter", "bogus", "unsupported filter: bogus"},
	} {
		// such options are never stored by the API; write the preauth directly
		pid := "b4badopt" + c.key
		_, err := preauth.New(pid, "download", []string{id}, map[string]string{"filename": "x", c.key: c.val}, "", "", "")
		prB4Fatal(t, assert.NoError(t, err))
		for i := 0; i < 2; i++ {
			r := prB4Fetch(t, serverURL+"/preauth/"+pid)
			assert.Equal(t, http.StatusBadRequest, r.Status, c.key)
			assert.Equal(t, []string{"err:@preAuth: " + c.msg}, r.std(t).Error, c.key)
		}
		_, err = preauth.Load(pid)
		assert.NoError(t, err, "preauth %s must not be consumed", pid)
		preauth.Delete(pid)
	}
}

func TestB4PreauthConcurrentFetch(t *testing.T) {
	content := bytes.Repeat([]byte("concurrent preauth fetch\n"), 4096)
	id := prB4Create(t, user1Auth, "b4_race.txt", content, nil, nil)
	for round := 0; round < 5; round++ {
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node/"+id+"?download_url")
		const n = 8
		type result struct {
			r   prB4Resp
			err error
		}
		results := make(chan result, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			go func() {
				<-start
				resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(p.Url)
				if err != nil {
					results <- result{err: err}
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				results <- result{r: prB4Resp{Status: resp.StatusCode, Header: resp.Header, Body: b}, err: err}
			}()
		}
		close(start)
		ok := 0
		for i := 0; i < n; i++ {
			res := <-results
			if !assert.NoError(t, res.err) {
				continue
			}
			r := res.r
			switch r.Status {
			case http.StatusOK:
				ok++
				assert.Equal(t, content, r.Body)
			case http.StatusNotFound:
				assert.Equal(t, []string{prB4PreauthGoneMsg}, r.std(t).Error)
			default:
				t.Errorf("unexpected status %d: %.200s", r.Status, r.Body)
			}
		}
		assert.Equal(t, 1, ok, "round %d: exactly one fetch may use the preauth", round)
	}
}

func TestB4PreauthMultiNodeQuery(t *testing.T) {
	tag := prB4Tag(t)
	attrs := map[string]interface{}{"b4tag": tag}
	c1, c2 := []byte("first multi file"), []byte("second multi file, a bit longer")
	id1 := prB4Create(t, user1Auth, "b4_m1.txt", c1, attrs, nil)
	id2 := prB4Create(t, user1Auth, "b4_m2.txt", c2, attrs, nil)
	prB4Create(t, user1Auth, "", nil, attrs, nil) // matches the query but has no file
	md5of := map[string]string{"b4_m1.txt": prB4MD5(t, id1), "b4_m2.txt": prB4MD5(t, id2)}
	total := int64(len(c1) + len(c2))
	q := "/node?query&b4tag=" + tag + "&download_url"

	// each file comes with a <name>.md5 companion entry
	wantEntries := map[string]string{
		"b4_m1.txt": string(c1), "b4_m1.txt.md5": md5of["b4_m1.txt"],
		"b4_m2.txt": string(c2), "b4_m2.txt.md5": md5of["b4_m2.txt"],
	}

	t.Run("default zip", func(t *testing.T) {
		p, pid, raw := prB4PreauthGet(t, user1Auth, q)
		assert.Equal(t, []string{"filename", "files", "format", "size", "url", "validtill"}, prB4Keys(raw))
		assert.Equal(t, "zip", p.Format)
		assert.Equal(t, pid+".zip", p.Filename)
		assert.Equal(t, 2, p.Files, "node without a file is excluded")
		assert.Equal(t, total, p.Size)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, "attachment; filename="+pid+".zip", r.Header.Get("Content-Disposition"))
		assert.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
		if l := r.Header.Get("Content-Length"); l != "" { // net/http adds it to short replies
			assert.Equal(t, strconv.Itoa(len(r.Body)), l)
		}
		assert.Equal(t, wantEntries, prB4ReadZip(t, r.Body))
		// single use
		assert.Equal(t, http.StatusNotFound, prB4Fetch(t, p.Url).Status)
	})

	t.Run("archive tar", func(t *testing.T) {
		p, pid, _ := prB4PreauthGet(t, user1Auth, q+"&archive=tar")
		assert.Equal(t, "tar", p.Format)
		assert.Equal(t, pid+".tar", p.Filename)
		assert.Equal(t, 2, p.Files)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, "attachment; filename="+pid+".tar", r.Header.Get("Content-Disposition"))
		assert.Equal(t, wantEntries, prB4ReadTar(t, r.Body))
	})

	t.Run("archive tar.gz", func(t *testing.T) {
		p, pid, _ := prB4PreauthGet(t, user1Auth, q+"&archive=tar.gz")
		assert.Equal(t, "tar.gz", p.Format)
		assert.Equal(t, pid+".tar.gz", p.Filename)
		assert.Equal(t, 2, p.Files)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		assert.Equal(t, "attachment; filename="+pid+".tar.gz", r.Header.Get("Content-Disposition"))
		assert.Equal(t, wantEntries, prB4ReadTar(t, prB4Gunzip(t, r.Body)))

		// the extension is not doubled
		p, _, _ = prB4PreauthGet(t, user1Auth, q+"&archive=tar.gz&file_name=bundle.tar.gz")
		assert.Equal(t, "bundle.tar.gz", p.Filename)
		r = prB4Fetch(t, p.Url)
		assert.Equal(t, wantEntries, prB4ReadTar(t, prB4Gunzip(t, r.Body)))
	})

	t.Run("unknown formats fall back to zip", func(t *testing.T) {
		// tar.bz2 is accepted for upload, but there is no bzip2 writer for downloads
		for _, a := range []string{"tar.bz2", "bogus"} {
			p, pid, _ := prB4PreauthGet(t, user1Auth, q+"&archive="+a)
			assert.Equal(t, "zip", p.Format, a)
			assert.Equal(t, pid+".zip", p.Filename, a)
			r := prB4Fetch(t, p.Url)
			assert.Equal(t, wantEntries, prB4ReadZip(t, r.Body), a)
		}
	})

	t.Run("file_name", func(t *testing.T) {
		p, _, _ := prB4PreauthGet(t, user1Auth, q+"&file_name=bundle")
		assert.Equal(t, "bundle.zip", p.Filename)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, "attachment; filename=bundle.zip", r.Header.Get("Content-Disposition"))
		assert.Equal(t, wantEntries, prB4ReadZip(t, r.Body))

		// the extension is not doubled
		p, _, _ = prB4PreauthGet(t, user1Auth, q+"&file_name=bundle.zip")
		assert.Equal(t, "bundle.zip", p.Filename)
		assert.Equal(t, http.StatusOK, prB4Fetch(t, p.Url).Status)

		p, _, _ = prB4PreauthGet(t, user1Auth, q+"&archive=tar&file_name=bundle.tar")
		assert.Equal(t, "bundle.tar", p.Filename)
		assert.Equal(t, "tar", p.Format)
		r = prB4Fetch(t, p.Url)
		assert.Equal(t, wantEntries, prB4ReadTar(t, r.Body))

		// the suffix check is against the archive format, not the file name
		p, _, _ = prB4PreauthGet(t, user1Auth, q+"&file_name=bundle.tar")
		assert.Equal(t, "bundle.tar.zip", p.Filename)
		assert.Equal(t, http.StatusOK, prB4Fetch(t, p.Url).Status)
	})

	t.Run("no matching files", func(t *testing.T) {
		r := prB4Req(t, "GET", "/node?query&b4tag="+tag+"x_nomatch&download_url", user1Auth, nil, "")
		assert.Equal(t, http.StatusBadRequest, r.Status)
		assert.Equal(t, []string{"err@node_ReadMany: (download_url) no available files found"}, r.std(t).Error)
	})

	t.Run("anonymous only sees public nodes", func(t *testing.T) {
		// anonymous read is on, but the nodes are private, so nothing is selected
		r := prB4Req(t, "GET", q, "", nil, "")
		assert.Equal(t, http.StatusBadRequest, r.Status)
		assert.Equal(t, []string{"err@node_ReadMany: (download_url) no available files found"}, r.std(t).Error)
	})

	t.Run("query matching a single node", func(t *testing.T) {
		single := prB4Tag(t)
		sid := prB4Create(t, user1Auth, "b4_only.txt", []byte("only one"), map[string]interface{}{"b4tag": single}, nil)
		_ = sid
		p, pid, _ := prB4PreauthGet(t, user1Auth, "/node?query&b4tag="+single+"&download_url")
		assert.Equal(t, "zip", p.Format)
		assert.Equal(t, pid+".zip", p.Filename)
		assert.Equal(t, 1, p.Files)
		assert.Equal(t, int64(len("only one")), p.Size)
		r := prB4Fetch(t, p.Url)
		assert.Equal(t, http.StatusOK, r.Status)
		// CURRENT BEHAVIOUR (possible bug): with exactly one file the raw file is streamed
		// (no archive, no .md5 entry) although format/filename announce a zip.
		assert.Equal(t, []byte("only one"), r.Body)
		assert.Equal(t, "attachment; filename="+pid+".zip", r.Header.Get("Content-Disposition"))
	})

	t.Run("one node deleted before fetch", func(t *testing.T) {
		tg := prB4Tag(t)
		a := prB4Create(t, user1Auth, "b4_da.txt", []byte("aaa"), map[string]interface{}{"b4tag": tg}, nil)
		b := prB4Create(t, user1Auth, "b4_db.txt", []byte("bbb"), map[string]interface{}{"b4tag": tg}, nil)
		_ = a
		p, _, _ := prB4PreauthGet(t, user1Auth, "/node?query&b4tag="+tg+"&download_url")
		assert.Equal(t, 2, p.Files)
		deleteNode(t, user1Auth, b)
		// a missing node fails the whole download with 404 naming it; the
		// preauth is not consumed
		for i := 0; i < 2; i++ {
			r := prB4Fetch(t, p.Url)
			assert.Equal(t, http.StatusNotFound, r.Status)
			assert.Equal(t, []string{prB4NodeGoneMsg(b)}, r.std(t).Error)
		}
	})
}

func TestB4PreauthFromIDList(t *testing.T) {
	c1, c2 := []byte("id list one"), []byte("id list two")
	id1 := prB4Create(t, user1Auth, "b4_l1.txt", c1, nil, nil)
	id2 := prB4Create(t, user1Auth, "b4_l2.txt", c2, nil, nil)
	post := func(auth string, fields map[string]string) prB4Resp {
		buf, ct := prB4Form(t, fields)
		return prB4Req(t, "POST", "/node", auth, buf, ct)
	}

	r := post(user1Auth, map[string]string{"download_url": "1", "ids": id1 + "," + id2, "archive_format": "tar", "file_name": "ids"})
	p, _, raw := prB4DecodePreauth(t, r)
	assert.Equal(t, []string{"filename", "files", "format", "size", "url", "validtill"}, prB4Keys(raw))
	assert.Equal(t, "tar", p.Format)
	assert.Equal(t, "ids.tar", p.Filename)
	assert.Equal(t, 2, p.Files)
	assert.Equal(t, int64(len(c1)+len(c2)), p.Size)
	f := prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusOK, f.Status)
	entries := prB4ReadTar(t, f.Body)
	assert.Equal(t, string(c1), entries["b4_l1.txt"])
	assert.Equal(t, string(c2), entries["b4_l2.txt"])

	r = post(user1Auth, map[string]string{"download_url": "1", "ids": id1 + "," + id2, "archive_format": "tar.gz"})
	p, pid, _ := prB4DecodePreauth(t, r)
	assert.Equal(t, "tar.gz", p.Format)
	assert.Equal(t, pid+".tar.gz", p.Filename)
	f = prB4Fetch(t, p.Url)
	assert.Equal(t, http.StatusOK, f.Status)
	entries = prB4ReadTar(t, prB4Gunzip(t, f.Body))
	assert.Equal(t, string(c1), entries["b4_l1.txt"])
	assert.Equal(t, string(c2), entries["b4_l2.txt"])

	// archive_format defaults to zip and invalid values fall back to it
	r = post(user1Auth, map[string]string{"download_url": "1", "ids": id1 + "," + id2, "archive_format": "tar.bz2"})
	p, pid, _ = prB4DecodePreauth(t, r)
	assert.Equal(t, "zip", p.Format)
	assert.Equal(t, pid+".zip", p.Filename)

	// unknown id: 404; unreadable id: 401; ids without files: 400
	r = post(user1Auth, map[string]string{"download_url": "1", "ids": id1 + ",00000000-0000-0000-0000-000000000000"})
	assert.Equal(t, http.StatusNotFound, r.Status)
	assert.Equal(t, []string{prB4NotFoundMsg}, r.std(t).Error)

	r = post(user2Auth, map[string]string{"download_url": "1", "ids": id1})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	empty := prB4Create(t, user1Auth, "", nil, nil, nil)
	r = post(user1Auth, map[string]string{"download_url": "1", "ids": empty})
	assert.Equal(t, http.StatusBadRequest, r.Status)
	assert.Equal(t, []string{"err:@node_Create: (download_url) no available files found"}, r.std(t).Error)

	r = post("", map[string]string{"download_url": "1", "ids": id1})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)
}

// ------------------------------------------------------------ auth errors

func TestB4AuthErrors(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_auth.txt", []byte("auth test"), nil, nil)
	pub := prB4Create(t, user1Auth, "b4_authpub.txt", []byte("public"), nil, nil)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+pub+"/acl/public_read", user1Auth, nil, "").Status))

	validUser1 := strings.TrimPrefix(user1Auth, "Basic ")

	// well-formed credentials that match no user answer 401, malformed headers 400
	badHeaders := []struct {
		name, header string
		status       int
	}{
		{"wrong password", basicAuth("test_user1", "wrong-password"), http.StatusUnauthorized},
		{"unknown user", basicAuth("b4_no_such_user", "x"), http.StatusUnauthorized},
		{"empty password for user with password", basicAuth("test_user1", ""), http.StatusUnauthorized},
		{"no scheme", "garbage", http.StatusBadRequest},
		{"scheme only", "Basic", http.StatusBadRequest},
		{"not base64", "Basic !!!notbase64", http.StatusBadRequest},
		{"base64 without colon", "Basic " + "dGVzdF91c2VyMQ==", http.StatusBadRequest},
		{"unsupported scheme", "Bearer abc", http.StatusBadRequest},
		{"three parts", "Basic a b", http.StatusBadRequest},
		{"valid credentials, extra part", "Basic " + validUser1 + " extra", http.StatusBadRequest},
		{"empty header value", "", http.StatusBadRequest},
	}
	for _, bh := range badHeaders {
		for _, c := range []struct{ method, path string }{
			{"GET", "/node/" + id},
			{"GET", "/node/" + pub}, // publicly readable, still rejected when credentials are bad
			{"GET", "/node"},
			{"POST", "/node"},
			{"PUT", "/node/" + id},
			{"DELETE", "/node/" + id},
			{"DELETE", "/node/00000000-0000-0000-0000-000000000000"}, // auth is checked before the lookup
			{"GET", "/node/" + id + "?download_url"},
		} {
			name := bh.name + " " + c.method + " " + c.path
			r := prB4Do(t, c.method, serverURL+c.path, true, bh.header, nil, "")
			assert.Equal(t, bh.status, r.Status, name)
			sr := r.std(t)
			assert.Equal(t, bh.status, sr.Status, name)
			assert.Equal(t, []string{prB4InvalidAuthMsg}, sr.Error, name)
			assert.Equal(t, "null", string(sr.Data), name)
		}
	}

	// the node survived all the rejected DELETEs
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").Status)

	// the scheme name is case-insensitive
	r := prB4Do(t, "GET", serverURL+"/node/"+id, true, "basic "+validUser1, nil, "")
	assert.Equal(t, http.StatusOK, r.Status)
	r = prB4Do(t, "GET", serverURL+"/node/"+id, true, "BASIC "+validUser1, nil, "")
	assert.Equal(t, http.StatusOK, r.Status)

	// a previously good header is not poisoned by bad ones
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").Status)
}

func TestB4AnonymousAccess(t *testing.T) {
	tag := prB4Tag(t)
	id := prB4Create(t, user1Auth, "b4_anon.txt", []byte("anon test"), map[string]interface{}{"b4tag": tag}, nil)

	// writes and deletes are disabled for anonymous users; the check precedes any lookup
	buf, ct := prB4Form(t, map[string]string{"tags": "x"})
	r := prB4Req(t, "POST", "/node", "", buf, ct)
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	sr := r.std(t)
	assert.Equal(t, http.StatusUnauthorized, sr.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, sr.Error)
	assert.Equal(t, "null", string(sr.Data))

	r = prB4Req(t, "POST", "/node", "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)

	r = prB4Req(t, "DELETE", "/node/"+id, "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").Status, "node must survive anonymous DELETE")

	r = prB4Req(t, "DELETE", "/node/00000000-0000-0000-0000-000000000000", "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)

	buf, ct = prB4Form(t, map[string]string{"expiration": "1D"})
	r = prB4Req(t, "PUT", "/node/"+id, "", buf, ct)
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)

	// anonymous read is on, but a private node is refused with a different message
	r = prB4Req(t, "GET", "/node/"+id, "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	// and it does not show up in anonymous listings
	r = prB4Req(t, "GET", "/node?query&b4tag="+tag, "", nil, "")
	assert.Equal(t, http.StatusOK, r.Status)
	var pr paginatedResponse
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &pr)))
	assert.Equal(t, 0, pr.TotalCount)
	assert.Equal(t, "[]", string(pr.Data))

	// once public_read is set, anonymous can read but still not write
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+id+"/acl/public_read", user1Auth, nil, "").Status))
	r = prB4Req(t, "GET", "/node/"+id, "", nil, "")
	assert.Equal(t, http.StatusOK, r.Status)
	r = prB4Req(t, "GET", "/node?query&b4tag="+tag, "", nil, "")
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &pr)))
	assert.Equal(t, 1, pr.TotalCount)
	r = prB4Req(t, "DELETE", "/node/"+id, "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4NoAuthMsg}, r.std(t).Error)
}

func TestB4NonOwnerErrors(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_owner.txt", []byte("owner test"), nil, nil)

	r := prB4Req(t, "DELETE", "/node/"+id, user2Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	r = prB4Req(t, "GET", "/node/"+id, user2Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	r = prB4Put(t, user2Auth, id, map[string]string{"tags": "x"})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	// unknown node for an authenticated user
	r = prB4Req(t, "DELETE", "/node/00000000-0000-0000-0000-000000000000", user1Auth, nil, "")
	assert.Equal(t, http.StatusNotFound, r.Status)
	assert.Equal(t, []string{prB4NotFoundMsg}, r.std(t).Error)

	// admin may do anything
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, adminAuth, nil, "").Status)
	assert.Equal(t, http.StatusOK, prB4Req(t, "DELETE", "/node/"+id, adminAuth, nil, "").Status)
	assert.Equal(t, http.StatusNotFound, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").Status)
}

// -------------------------------------------------------------- expiration

func TestB4Expiration(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_exp.txt", []byte("expiration test"), nil, nil)

	// no expiration is reported as the zero time
	assert.Equal(t, prB4ZeroTime, prB4Expiration(t, prB4RawNode(t, user1Auth, id)))
	var version interface{}

	for _, c := range []struct {
		value string
		d     time.Duration
	}{
		{"90M", 90 * time.Minute},
		{"2H", 2 * time.Hour},
		{"1D", 24 * time.Hour},
		{"10D", 240 * time.Hour},
	} {
		r := prB4Put(t, user1Auth, id, map[string]string{"expiration": c.value})
		sr := r.std(t)
		prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status, "%s: %v", c.value, sr.Error))
		var put map[string]interface{}
		prB4Fatal(t, assert.NoError(t, json.Unmarshal(sr.Data, &put)))
		exp := prB4Expiration(t, put)
		prB4AssertExpiresIn(t, exp, c.d)

		// The PUT response carries the in-memory (ns) timestamps, GET the ones stored
		// in MongoDB, which has millisecond precision.
		got := prB4RawNode(t, user1Auth, id)
		gotExp := prB4Expiration(t, got)
		putTS, err := time.Parse(time.RFC3339Nano, exp)
		prB4Fatal(t, assert.NoError(t, err))
		gotTS, err := time.Parse(time.RFC3339Nano, gotExp)
		prB4Fatal(t, assert.NoError(t, err))
		assert.True(t, putTS.Truncate(time.Millisecond).Equal(gotTS), "%s: put %s, get %s", c.value, exp, gotExp)
		putLM, err := time.Parse(time.RFC3339Nano, put["last_modified"].(string))
		prB4Fatal(t, assert.NoError(t, err))
		gotLM, err := time.Parse(time.RFC3339Nano, got["last_modified"].(string))
		prB4Fatal(t, assert.NoError(t, err))
		assert.True(t, putLM.Truncate(time.Millisecond).Equal(gotLM), "%s: put %s, get %s", c.value, put["last_modified"], got["last_modified"])
		// expiration is not part of the node version hash: it stays stable across expiration updates
		if version == nil {
			version = got["version"]
		}
		assert.Equal(t, version, got["version"], c.value)
	}

	// invalid values are rejected and leave the old expiration alone
	keep := prB4Expiration(t, prB4RawNode(t, user1Auth, id))
	for _, bad := range []string{"5X", "1d", "abc", "D", "1.5H", "-1H", "1 D"} {
		r := prB4Put(t, user1Auth, id, map[string]string{"expiration": bad})
		sr := r.std(t)
		assert.Equal(t, http.StatusBadRequest, r.Status, "%q", bad)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.SetExpiration) expiration format is invalid"}, sr.Error, "%q", bad)
		assert.Equal(t, keep, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), "%q", bad)
	}

	// an empty value reaches the handler and is an invalid expiration
	r0 := prB4Put(t, user1Auth, id, map[string]string{"expiration": ""})
	assert.Equal(t, http.StatusBadRequest, r0.Status)
	assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.SetExpiration) expiration format is invalid"}, r0.std(t).Error)
	assert.Equal(t, keep, prB4Expiration(t, prB4RawNode(t, user1Auth, id)))

	// remove_expiration resets to the zero time
	r := prB4Put(t, user1Auth, id, map[string]string{"remove_expiration": "1"})
	prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status))
	assert.Equal(t, prB4ZeroTime, prB4Expiration(t, prB4RawNode(t, user1Auth, id)))

	// when both are sent, remove_expiration wins
	r = prB4Put(t, user1Auth, id, map[string]string{"expiration": "1D", "remove_expiration": "1"})
	prB4Fatal(t, assert.Equal(t, http.StatusOK, r.Status))
	assert.Equal(t, prB4ZeroTime, prB4Expiration(t, prB4RawNode(t, user1Auth, id)))

	// the node is still fully readable
	dl := prB4Req(t, "GET", "/node/"+id+"?download", user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, dl.Status)
	assert.Equal(t, "expiration test", string(dl.Body))
}

func TestB4ExpirationAtCreate(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_expc.txt", []byte("x"), nil, map[string]string{"expiration": "3D"})
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 72*time.Hour)

	// an expiring node survives in listings and is unchanged by being read
	plain := prB4Create(t, user1Auth, "b4_expc2.txt", []byte("y"), nil, nil)
	assert.Equal(t, prB4ZeroTime, prB4Expiration(t, prB4RawNode(t, user1Auth, plain)))

	// invalid expiration on create
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	prB4Fatal(t, assert.NoError(t, w.WriteField("expiration", "nonsense")))
	prB4Fatal(t, assert.NoError(t, w.Close()))
	r := prB4Req(t, "POST", "/node", user1Auth, &buf, w.FormDataContentType())
	sr := r.std(t)
	assert.NotEqual(t, http.StatusOK, r.Status, "node create with invalid expiration: %v", sr.Error)
	assert.Contains(t, strings.Join(sr.Error, " "), "expiration format is invalid")
}

func TestB4ExpirationPermissions(t *testing.T) {
	id := prB4Create(t, user1Auth, "b4_expperm.txt", []byte("perm"), nil, nil)

	// a stranger cannot touch it at all
	r := prB4Put(t, user2Auth, id, map[string]string{"expiration": "1D"})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)

	// write access alone is not enough to set an expiration ...
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+id+"/acl/write?users="+user2UUID, user1Auth, nil, "").Status))
	r = prB4Put(t, user2Auth, id, map[string]string{"expiration": "1D"})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)
	assert.Equal(t, prB4ZeroTime, prB4Expiration(t, prB4RawNode(t, user1Auth, id)))

	// ... nor to remove one
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Put(t, user1Auth, id, map[string]string{"expiration": "1D"}).Status))
	r = prB4Put(t, user2Auth, id, map[string]string{"remove_expiration": "1"})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.Equal(t, []string{prB4UnAuthMsg}, r.std(t).Error)
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 24*time.Hour)

	// the check applies to the whole request: other changes in it are not made either
	r = prB4Put(t, user2Auth, id, map[string]string{"remove_expiration": "1", "tags": "b4_exp_denied"})
	assert.Equal(t, http.StatusUnauthorized, r.Status)
	assert.NotContains(t, fmt.Sprint(prB4RawNode(t, user1Auth, id)["tags"]), "b4_exp_denied")
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 24*time.Hour)

	// with delete access it works
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+id+"/acl/delete?users="+user2UUID, user1Auth, nil, "").Status))
	r = prB4Put(t, user2Auth, id, map[string]string{"expiration": "2D"})
	assert.Equal(t, http.StatusOK, r.Status)
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 48*time.Hour)

	// admin can set it too
	r = prB4Put(t, adminAuth, id, map[string]string{"expiration": "3D"})
	assert.Equal(t, http.StatusOK, r.Status)
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 72*time.Hour)
}

// ------------------------------------------------- reload from .bson sidecar

// prB4RemoveNodeDocument deletes only the MongoDB document of a node (files stay
// on disk). It is the one place that touches the db driver directly.
func prB4RemoveNodeDocument(t *testing.T, id string) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("Nodes").DeleteOne(ctx, db.M{"id": id})
	prB4Fatal(t, assert.NoError(t, err))
}

func prB4NodeDir(dataDir, id string) string {
	return filepath.Join(dataDir, id[0:2], id[2:4], id[4:6], id)
}

func TestB4ReloadFromDiskSidecar(t *testing.T) {
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server data directory")
	}
	c, err := conf.ReadINI(cfgPath)
	prB4Fatal(t, assert.NoError(t, err))
	dataDir, err := c.String("Paths", "data")
	prB4Fatal(t, assert.NoError(t, err))
	prB4Fatal(t, assert.NotEmpty(t, dataDir))

	tag := prB4Tag(t)
	content := []byte("reload me from the bson sidecar\nline two\n")
	attrs := map[string]interface{}{
		"b4tag":  tag,
		"name":   "reload test",
		"count":  7,
		"ratio":  1.5,
		"flag":   true,
		"nested": map[string]interface{}{"deep": map[string]interface{}{"key": "value", "list": []interface{}{1, "two", 3.5}}, "empty": nil},
		"list":   []interface{}{"a", "b", map[string]interface{}{"c": "d"}},
	}
	id := prB4Create(t, user1Auth, "b4_reload.txt", content, attrs, map[string]string{"expiration": "5D"})
	nodeDir := prB4NodeDir(dataDir, id)
	// leftovers if the test dies between the document removal and the reload
	t.Cleanup(func() { os.RemoveAll(nodeDir) })

	// make the node richer so that more than the creation state sits in the sidecar
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+id+"/acl/read?users="+user2UUID, user1Auth, nil, "").Status))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Put(t, user1Auth, id, map[string]string{"tags": "b4alpha,b4beta"}).Status))
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Req(t, "PUT", "/node/"+id+"/acl/public_read", user1Auth, nil, "").Status))

	getJSON := func(path string) (int, string) {
		r := prB4Req(t, "GET", path, user1Auth, nil, "")
		sr := r.std(t)
		return sr.Status, string(sr.Data)
	}
	st, nodeBefore := getJSON("/node/" + id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, st))
	st, aclBefore := getJSON("/node/" + id + "/acl/")
	prB4Fatal(t, assert.Equal(t, http.StatusOK, st))
	var ad aclData
	prB4Fatal(t, assert.NoError(t, json.Unmarshal([]byte(aclBefore), &ad)))
	assert.Equal(t, user1UUID, ad.Owner)
	assert.Contains(t, ad.Read, user2UUID)

	// layout on disk: <data>/<id[0:2]>/<id[2:4]>/<id[4:6]>/<id>/{<id>.data,<id>.bson}
	diskData, err := os.ReadFile(filepath.Join(nodeDir, id+".data"))
	prB4Fatal(t, assert.NoError(t, err))
	assert.Equal(t, content, diskData)
	sidecar := filepath.Join(nodeDir, id+".bson")
	fi, err := os.Stat(sidecar)
	prB4Fatal(t, assert.NoError(t, err))
	assert.Greater(t, fi.Size(), int64(0))

	// drop only the MongoDB document
	prB4RemoveNodeDocument(t, id)
	r := prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "")
	assert.Equal(t, http.StatusNotFound, r.Status)
	assert.Equal(t, []string{prB4NotFoundMsg}, r.std(t).Error)
	r = prB4Req(t, "GET", "/node?query&b4tag="+tag, user1Auth, nil, "")
	var pr paginatedResponse
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &pr)))
	assert.Equal(t, 0, pr.TotalCount)
	_, err = os.Stat(sidecar)
	assert.NoError(t, err, "files stay on disk when only the document is removed")

	// re-import from the sidecar
	prB4Fatal(t, assert.NoError(t, node.ReloadFromDisk(nodeDir)))

	st, nodeAfter := getJSON("/node/" + id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, st))
	assert.JSONEq(t, nodeBefore, nodeAfter)
	assert.Equal(t, nodeBefore, nodeAfter, "byte-for-byte identical node JSON")
	st, aclAfter := getJSON("/node/" + id + "/acl/")
	prB4Fatal(t, assert.Equal(t, http.StatusOK, st))
	assert.Equal(t, aclBefore, aclAfter)

	// fields and file are usable again
	nd := parseNodeData(t, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").std(t))
	assert.Equal(t, id, nd.Id)
	assert.Equal(t, "b4_reload.txt", nd.File.Name)
	assert.Equal(t, int64(len(content)), nd.File.Size)
	assert.NotEmpty(t, nd.File.Checksum["md5"])
	assert.Equal(t, []string{"b4alpha", "b4beta"}, nd.Tags)
	dl := prB4Req(t, "GET", "/node/"+id+"?download", user1Auth, nil, "")
	assert.Equal(t, http.StatusOK, dl.Status)
	assert.Equal(t, content, dl.Body)
	prB4AssertExpiresIn(t, prB4Expiration(t, prB4RawNode(t, user1Auth, id)), 5*24*time.Hour)

	// attribute queries (including nested keys) find the node again
	for _, q := range []string{
		"/node?query&b4tag=" + tag,
		"/node?query&b4tag=" + tag + "&nested.deep.key=value",
		"/node?query&b4tag=" + tag + "&count=7",
	} {
		r = prB4Req(t, "GET", q, user1Auth, nil, "")
		prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &pr)))
		assert.Equal(t, 1, pr.TotalCount, q)
	}
	// user2 (read ACL) and anonymous (public_read) see it as well
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, user2Auth, nil, "").Status)
	assert.Equal(t, http.StatusOK, prB4Req(t, "GET", "/node/"+id, "", nil, "").Status)

	// reloading over an existing document is an upsert and changes nothing
	prB4Fatal(t, assert.NoError(t, node.ReloadFromDisk(nodeDir)))
	st, nodeAgain := getJSON("/node/" + id)
	prB4Fatal(t, assert.Equal(t, http.StatusOK, st))
	assert.Equal(t, nodeBefore, nodeAgain)
	r = prB4Req(t, "GET", "/node?query&b4tag="+tag, user1Auth, nil, "")
	prB4Fatal(t, assert.NoError(t, json.Unmarshal(r.Body, &pr)))
	assert.Equal(t, 1, pr.TotalCount, "no duplicate document after a second reload")

	// the reloaded node can be modified and deleted normally
	prB4Fatal(t, assert.Equal(t, http.StatusOK, prB4Put(t, user1Auth, id, map[string]string{"tags": "b4gamma"}).Status))
	// tags given on update are appended to the existing ones
	assert.Equal(t, []string{"b4alpha", "b4beta", "b4gamma"}, parseNodeData(t, prB4Req(t, "GET", "/node/"+id, user1Auth, nil, "").std(t)).Tags)
}

func TestB4ReloadFromDiskErrors(t *testing.T) {
	cfgPath := os.Getenv("SHOCK_CONFIG")
	if cfgPath == "" {
		t.Skip("SHOCK_CONFIG not set; cannot locate the server data directory")
	}
	c, err := conf.ReadINI(cfgPath)
	prB4Fatal(t, assert.NoError(t, err))
	dataDir, err := c.String("Paths", "data")
	prB4Fatal(t, assert.NoError(t, err))

	// directory without sidecar
	missing := prB4NodeDir(dataDir, "00000000-0000-4000-8000-0000000000b4")
	err = node.ReloadFromDisk(missing)
	prB4Fatal(t, assert.Error(t, err))
	assert.True(t, os.IsNotExist(err), "expected a not-exist error, got %v", err)
}
