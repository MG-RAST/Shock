package node

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/s3store"
	"github.com/stretchr/testify/assert"
)

// s3GoBucket keeps objects in memory behind the requests of s3_go_client:
// PUT, multipart uploads, HEAD, GET and DELETE. hook answers a request
// itself if it returns true.
type s3GoBucket struct {
	sync.Mutex
	objects map[string][]byte
	etags   map[string]string
	parts   map[string]map[int][]byte // by upload id
	hook    func(w http.ResponseWriter, r *http.Request) bool
}

func s3GoMD5(b []byte) []byte { s := md5.Sum(b); return s[:] }

func (b *s3GoBucket) serve(w http.ResponseWriter, r *http.Request) {
	b.Lock()
	hook := b.hook
	b.Unlock()
	if hook != nil && hook(w, r) {
		return
	}
	body, _ := io.ReadAll(r.Body)
	b.Lock()
	defer b.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/b/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		id := fmt.Sprintf("up%d", len(b.parts)+1)
		b.parts[id] = map[int][]byte{}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, id)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		n, _ := strconv.Atoi(q.Get("partNumber"))
		b.parts[q.Get("uploadId")][n] = body
		w.Header().Set("ETag", `"`+hex.EncodeToString(s3GoMD5(body))+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		parts := b.parts[q.Get("uploadId")]
		delete(b.parts, q.Get("uploadId"))
		nums := make([]int, 0, len(parts))
		for n := range parts {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		var all, sums []byte
		for _, n := range nums {
			all = append(all, parts[n]...)
			sums = append(sums, s3GoMD5(parts[n])...)
		}
		b.objects[key] = all
		b.etags[key] = fmt.Sprintf("%s-%d", hex.EncodeToString(s3GoMD5(sums)), len(nums))
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><ETag>"%s"</ETag></CompleteMultipartUploadResult>`, b.etags[key])
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(b.parts, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		b.objects[key] = body
		b.etags[key] = hex.EncodeToString(s3GoMD5(body))
		w.Header().Set("ETag", `"`+b.etags[key]+`"`)
	case r.Method == http.MethodDelete:
		delete(b.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodHead || r.Method == http.MethodGet:
		obj, ok := b.objects[key]
		if !ok {
			s3GoXMLError(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"`+b.etags[key]+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj)))
		if r.Method == http.MethodGet {
			w.Write(obj)
		}
	default:
		s3GoXMLError(w, http.StatusBadRequest, "Unexpected")
	}
}

func (b *s3GoBucket) object(key string) (string, string, bool) {
	b.Lock()
	defer b.Unlock()
	o, ok := b.objects[key]
	return string(o), b.etags[key], ok
}

func (b *s3GoBucket) setHook(h func(w http.ResponseWriter, r *http.Request) bool) {
	b.Lock()
	b.hook = h
	b.Unlock()
}

// s3GoBucketEnv is s3GoEnv with a bucket behind the store. All three
// scripts on PATH fail.
func s3GoBucketEnv(t *testing.T) (*s3GoBucket, *s3GoStore, *conf.LocationConfig) {
	t.Helper()
	st, lc := s3GoEnv(t)
	fakeTool(t, "boto-s3-download.py", "exit 1\n")
	b := &s3GoBucket{objects: map[string][]byte{}, etags: map[string]string{}, parts: map[string]map[int][]byte{}}
	st.set(b.serve)
	prevTries, prevStall, prevWait := s3DownloadTries, s3DownloadStall, s3DownloadRetryWait
	t.Cleanup(func() { s3DownloadTries, s3DownloadStall, s3DownloadRetryWait = prevTries, prevStall, prevWait })
	s3DownloadRetryWait = 10 * time.Millisecond
	return b, st, lc
}

// S3Upload with s3_go_client: single-part and multipart objects arrive
// whole and are confirmed by size and ETag (auto_upload_release) or by the
// size alone.
func TestS3GoUpload(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3Upload, s3Verify, s3Head = S3Upload, S3Verify, S3Head
	b, _, lc := s3GoBucketEnv(t)

	// below the threshold: one PUT, the ETag is the md5
	id := uid("s3go-up-single")
	n := s3pNode(t, gs, id)
	err, ok := S3Upload(id, n, lc)
	assert.NoError(t, err)
	assert.True(t, ok)
	got, etag, found := b.object(id + ".data")
	assert.True(t, found)
	assert.Equal(t, s3pContent, got)
	assert.Equal(t, md5Of(s3pContent), etag)

	// 48 bytes in parts of 16: a multipart ETag, the one the server computes
	s3dSmallParts(t)
	id = uid("s3go-up-multi")
	n = s3pNode(t, gs, id)
	err, ok = S3Upload(id, n, lc)
	assert.NoError(t, err)
	assert.True(t, ok)
	got, etag, _ = b.object(id + ".data")
	assert.Equal(t, s3pContent, got)
	assert.Equal(t, s3dMultipart(t, s3pContent, 16), etag)
	assert.Empty(t, b.parts, "no upload left open")
	verified, vetag := S3Verify(id, n, lc)
	assert.True(t, verified)
	assert.Equal(t, etag, vetag)

	// without auto_upload_release the size confirms
	conf.AUTO_UPLOAD_RELEASE = false
	id = uid("s3go-up-size")
	n = s3pNode(t, gs, id)
	err, ok = S3Upload(id, n, lc)
	assert.NoError(t, err)
	assert.True(t, ok)

	// an object by name (node archives): the ETag comes back
	conf.AUTO_UPLOAD_RELEASE = true
	path := filepath.Join(t.TempDir(), "a.zip")
	mustOK(t, os.WriteFile(path, []byte("archive"), 0600))
	etag, err = S3UploadObject("x.node.zip", path, lc)
	assert.NoError(t, err)
	assert.Equal(t, md5Of("archive"), etag)
}

// A failed upload: an error that is not the data file's fs.ErrNotExist,
// nothing confirmed, and a multipart upload is not left open.
func TestS3GoUploadFails(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3Upload = S3Upload
	b, _, lc := s3GoBucketEnv(t)
	s3dSmallParts(t)
	id := uid("s3go-up-fail")
	n := s3pNode(t, gs, id)

	// the store has no such bucket
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			s3GoXMLError(w, http.StatusNotFound, "NoSuchBucket")
			return true
		}
		return false
	})
	err, ok := S3Upload(id, n, lc)
	assert.ErrorContains(t, err, "NoSuchBucket")
	assert.False(t, ok)
	assert.False(t, errors.Is(err, fs.ErrNotExist))
	_, _, found := b.object(id + ".data")
	assert.False(t, found)
	assert.Empty(t, b.parts, "the multipart upload was aborted")

	// the store keeps another size than it was sent
	prevWait := s3store.StaleHeadWait
	s3store.StaleHeadWait = time.Millisecond
	t.Cleanup(func() { s3store.StaleHeadWait = prevWait })
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "5")
			w.Header().Set("ETag", `"`+md5Of("other")+`"`)
			return true
		}
		return false
	})
	err, ok = S3Upload(id, n, lc)
	assert.ErrorContains(t, err, "size mismatch")
	assert.False(t, ok)

	// an archive upload has a time limit
	prev := archiveScriptTimeout
	t.Cleanup(func() { archiveScriptTimeout = prev })
	archiveScriptTimeout = 200 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	})
	path := filepath.Join(t.TempDir(), "a.zip")
	mustOK(t, os.WriteFile(path, []byte("archive"), 0600))
	_, err = S3UploadObject("x.node.zip", path, lc)
	assert.ErrorIs(t, err, errArchiveScriptTimeout)

	// a data file that is gone is fs.ErrNotExist, as with the script
	b.setHook(nil)
	mustOK(t, os.Remove(dataPath(id)))
	err, _ = S3Upload(id, n, lc)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	_, err = s3UploadGo(id+".data", dataPath(id), nil, 48, lc, 0)
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

// s3DownloadObject with s3_go_client: the content and its md5.
func TestS3GoDownload(t *testing.T) {
	b, st, lc := s3GoBucketEnv(t)
	content := strings.Repeat("0123456789abcdef", 5000)
	b.objects["abc.data"], b.etags["abc.data"] = []byte(content), md5Of(content)
	path := filepath.Join(t.TempDir(), "tmp")
	mustOK(t, os.WriteFile(path, []byte(strings.Repeat("old content ", 20000)), 0600))

	sum, err := s3DownloadObject("abc.data", path, lc, 0)
	assert.NoError(t, err)
	assert.Equal(t, md5Of(content), sum)
	got, err := os.ReadFile(path)
	mustOK(t, err)
	assert.Equal(t, content, string(got))

	// no such object: not tried again
	st.Lock()
	st.requests = nil
	st.Unlock()
	_, err = s3DownloadObject("missing.data", path, lc, 0)
	assert.ErrorContains(t, err, "NoSuchKey")
	assert.Len(t, st.got(), 1)

	// an answer that breaks off: the next try replaces what was written
	var broken atomic.Int64
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || broken.Load() >= 2 {
			return false
		}
		broken.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.Write([]byte(strings.Repeat("x", 100)))
		w.(http.Flusher).Flush() // the answer has begun: the SDK does not try again itself
		panic(http.ErrAbortHandler)
	})
	sum, err = s3DownloadObject("abc.data", path, lc, 0)
	assert.NoError(t, err)
	assert.Equal(t, md5Of(content), sum)
	got, _ = os.ReadFile(path)
	assert.Equal(t, content, string(got))
	assert.Equal(t, int64(2), broken.Load())

	// always broken: an error after s3DownloadTries
	s3DownloadTries = 2
	broken.Store(-1000)
	_, err = s3DownloadObject("abc.data", path, lc, 0)
	assert.ErrorContains(t, err, "EOF")
	assert.Equal(t, int64(-998), broken.Load())

	// refused by the store, or no file to write to: not tried again
	s3DownloadTries = 3
	var gets atomic.Int64
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		gets.Add(1)
		s3GoXMLError(w, http.StatusForbidden, "AccessDenied")
		return true
	})
	_, err = s3DownloadObject("abc.data", path, lc, 0)
	assert.ErrorContains(t, err, "AccessDenied")
	assert.Equal(t, int64(1), gets.Load())
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool { gets.Add(1); return false })
	gets.Store(0)
	_, err = s3DownloadObject("abc.data", filepath.Join(t.TempDir(), "missing"), lc, 0)
	assert.ErrorContains(t, err, "local file")
	assert.Equal(t, int64(0), gets.Load())
	if _, serr := os.Stat("/dev/full"); serr == nil {
		_, err = s3DownloadObject("abc.data", "/dev/full", lc, 0)
		assert.ErrorContains(t, err, "local file")
		assert.Equal(t, int64(1), gets.Load(), "a full disk: one try")
	}

	// a location without keys
	nokey := *lc
	nokey.AuthKey = ""
	_, err = s3DownloadObject("abc.data", path, &nokey, 0)
	assert.ErrorContains(t, err, "AuthKey")
}

// A download that gets no more data ends, and so does one with a time limit.
func TestS3GoDownloadStops(t *testing.T) {
	b, _, lc := s3GoBucketEnv(t)
	path := filepath.Join(t.TempDir(), "tmp")
	mustOK(t, os.WriteFile(path, nil, 0600))
	release := make(chan struct{})
	defer close(release)
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	})
	s3DownloadTries, s3DownloadStall = 1, 300*time.Millisecond
	start := time.Now()
	_, err := s3DownloadObject("abc.data", path, lc, 0)
	assert.ErrorContains(t, err, "no data for")
	assert.Less(t, time.Since(start), 10*time.Second)

	s3DownloadTries, s3DownloadStall = 3, time.Minute
	_, err = s3DownloadObject("abc.data", path, lc, 300*time.Millisecond)
	assert.ErrorContains(t, err, "not finished within")

	// a try that stalls is followed by another
	b.objects["abc.data"], b.etags["abc.data"] = []byte("whole"), md5Of("whole")
	var stalls atomic.Int64
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if stalls.Add(1) > 1 {
			return false
		}
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	})
	s3DownloadStall = 300 * time.Millisecond
	sum, err := s3DownloadObject("abc.data", path, lc, 0)
	assert.NoError(t, err)
	assert.Equal(t, md5Of("whole"), sum)
}

// An upload ends if the store takes no data, if the file grew meanwhile, and
// a kept file is read through its descriptor.
func TestS3GoUploadGuards(t *testing.T) {
	s3pEnv(t)
	b, _, lc := s3GoBucketEnv(t)
	prevStall := s3UploadStall
	t.Cleanup(func() { s3UploadStall = prevStall })
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	content := strings.Repeat("0123456789abcdef", 64) // 1024 bytes
	mustOK(t, os.WriteFile(path, []byte(content), 0600))

	// the file has more bytes than the caller saw: not a confirmed prefix
	_, err := s3UploadGo("grown.data", path, nil, 600, lc, 0)
	assert.ErrorContains(t, err, "1024 bytes now")

	// a kept file, in parts
	s3dSmallParts(t)
	kept, err := os.Open(path)
	mustOK(t, err)
	defer kept.Close()
	out, err := s3UploadGo("kept.data", "/dev/fd/3", kept, 1024, lc, 0)
	assert.NoError(t, err)
	got, etag, _ := b.object("kept.data")
	assert.Equal(t, content, got)
	assert.Equal(t, "1024 "+etag, strings.TrimSpace(string(out)))
	assert.Equal(t, s3dMultipart(t, content, 16), etag)

	// zero bytes
	empty := filepath.Join(dir, "empty")
	mustOK(t, os.WriteFile(empty, nil, 0600))
	out, err = s3UploadGo("empty.data", empty, nil, 0, lc, 0)
	assert.NoError(t, err)
	assert.Equal(t, "0 "+md5Of(""), strings.TrimSpace(string(out)))

	// a store without ETags: only the size
	prevWait := s3store.StaleHeadWait
	s3store.StaleHeadWait = time.Millisecond
	t.Cleanup(func() { s3store.StaleHeadWait = prevWait })
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "0")
			return true
		}
		return false
	})
	out, err = s3UploadGo("empty.data", empty, nil, 0, lc, 0)
	assert.NoError(t, err)
	assert.Equal(t, "0", strings.TrimSpace(string(out)))

	// a location without keys
	nokey := *lc
	nokey.SecretKey = ""
	_, err = s3UploadGo("empty.data", empty, nil, 0, &nokey, 0)
	assert.ErrorContains(t, err, "SecretKey")

	// the store answers nothing while parts are sent: the upload ends
	release := make(chan struct{})
	defer close(release)
	b.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	})
	s3UploadStall = 300 * time.Millisecond
	start := time.Now()
	_, err = s3UploadGo("stall.data", path, nil, 1024, lc, 0)
	assert.ErrorContains(t, err, "took no data")
	assert.False(t, errors.Is(err, errArchiveScriptTimeout))
	assert.Less(t, time.Since(start), 20*time.Second)

	// an archive upload in parts runs into its time limit
	s3UploadStall = time.Minute
	_, err = s3UploadGo("limit.data", path, nil, 1024, lc, 300*time.Millisecond)
	assert.ErrorIs(t, err, errArchiveScriptTimeout)
}

// S3Download with s3_go_client puts the data file of a node in place.
func TestS3GoDownloadNode(t *testing.T) {
	gs, _ := s3pEnv(t)
	b, _, lc := s3GoBucketEnv(t)
	id := uid("s3go-down-node")
	n := s3pNode(t, gs, id)
	mustOK(t, os.Remove(dataPath(id)))
	b.objects[id+".data"], b.etags[id+".data"] = []byte(s3pContent), md5Of(s3pContent)
	err, sum := S3Download(id, n, lc)
	assert.NoError(t, err)
	assert.Equal(t, md5Of(s3pContent), sum)
	got, err := os.ReadFile(dataPath(id))
	mustOK(t, err)
	assert.Equal(t, s3pContent, string(got))
}

// A download that does not match the node's md5, or that cannot be checked
// because the node has none, is not put in place.
func TestS3GoDownloadNodeChecked(t *testing.T) {
	gs, _ := s3pEnv(t)
	b, _, lc := s3GoBucketEnv(t)
	t.Run("other content", func(t *testing.T) {
		id := uid("s3go-down-bad")
		n := s3pNode(t, gs, id)
		mustOK(t, os.Remove(dataPath(id)))
		b.objects[id+".data"] = []byte("other content of the object")
		err, _ := S3Download(id, n, lc)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "not put in place")
		}
		_, err = os.Lstat(dataPath(id))
		assert.True(t, os.IsNotExist(err), "data file after a bad download: %v", err)
		_, err = os.Lstat(filepath.Join(uuid2CachePath(id), id+".data"))
		assert.True(t, os.IsNotExist(err), "cache file after a bad download: %v", err)
	})
	t.Run("node without md5", func(t *testing.T) {
		id := uid("s3go-down-nomd5")
		n := s3pNode(t, gs, id)
		mustOK(t, os.Remove(dataPath(id)))
		delete(n.File.Checksum, "md5")
		b.objects[id+".data"] = []byte(s3pContent)
		err, _ := S3Download(id, n, lc)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "no md5")
		}
		_, err = os.Lstat(dataPath(id))
		assert.True(t, os.IsNotExist(err), "data file after an unchecked download: %v", err)
	})
}
