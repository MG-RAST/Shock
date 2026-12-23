package s3store

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 is a path-style S3 store in memory: objects, multipart uploads,
// Range and If-Match on GET. It does not check signatures.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string]fakeObject
	uploads  map[string]map[int][]byte
	nextID   int
	requests []string // "METHOD key range"
	failPart int      // part number that fails with 500 (0: none)
	// hook answers a request itself if it returns true
	hook func(w http.ResponseWriter, r *http.Request) bool
}

type fakeObject struct {
	data []byte
	etag string
}

func md5hex(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.hook != nil && f.hook(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	q := r.URL.Query()
	f.requests = append(f.requests, strings.TrimSpace(r.Method+" "+key+" "+r.Header.Get("Range")))
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}
	uploadID := q.Get("uploadId")
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.nextID++
		id := "up" + strconv.Itoa(f.nextID)
		f.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", key, id)
	case r.Method == http.MethodPut && uploadID != "":
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if n == f.failPart {
			fail(http.StatusInternalServerError, "InternalError")
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.uploads[uploadID][n] = b
		w.Header().Set("ETag", `"`+md5hex(b)+`"`)
	case r.Method == http.MethodPost && uploadID != "":
		var req struct {
			Parts []struct {
				PartNumber int
				ETag       string
			} `xml:"Part"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(http.StatusBadRequest, "MalformedXML")
			return
		}
		var data, sums []byte
		for _, p := range req.Parts {
			b, ok := f.uploads[uploadID][p.PartNumber]
			if !ok || strings.Trim(p.ETag, `"`) != md5hex(b) {
				fail(http.StatusBadRequest, "InvalidPart")
				return
			}
			s := md5.Sum(b)
			sums = append(sums, s[:]...)
			data = append(data, b...)
		}
		delete(f.uploads, uploadID)
		et := fmt.Sprintf("%s-%d", md5hex(sums), len(req.Parts))
		f.objects[key] = fakeObject{data, et}
		fmt.Fprintf(w, "<CompleteMultipartUploadResult><Key>%s</Key><ETag>&quot;%s&quot;</ETag></CompleteMultipartUploadResult>", key, et)
	case r.Method == http.MethodDelete && uploadID != "":
		delete(f.uploads, uploadID)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		f.objects[key] = fakeObject{b, md5hex(b)}
		w.Header().Set("ETag", `"`+md5hex(b)+`"`)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		o, ok := f.objects[key]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"`+o.etag+`"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(o.data)) // Range, If-Match, HEAD
	default:
		fail(http.StatusBadRequest, "BadRequest")
	}
}

func (f *fakeS3) count(prefix string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func newFake(t *testing.T) (*fakeS3, *Client) {
	t.Helper()
	f := &fakeS3{objects: map[string]fakeObject{}, uploads: map[string]map[int][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(Config{Endpoint: srv.URL, Bucket: "bucket", AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// expectedETag is the ETag rule of the server (node.s3ETag): md5 below the
// threshold, otherwise the md5 of the part md5s and the number of parts.
func expectedETag(b []byte, threshold int, partSize int) string {
	if len(b) == 0 || len(b) < threshold {
		return md5hex(b)
	}
	var sums []byte
	parts := 0
	for off := 0; off < len(b); off += partSize {
		s := md5.Sum(b[off:min(off+partSize, len(b))])
		sums = append(sums, s[:]...)
		parts++
	}
	return fmt.Sprintf("%s-%d", md5hex(sums), parts)
}

func TestUploadETagAndDownload(t *testing.T) {
	const threshold, partSize = 1000, 400
	ctx := context.Background()
	for _, size := range []int{0, 1, 999, 1000, 1001, 1200, 1201, 5000} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			f, c := newFake(t)
			data := randomBytes(size)
			info, err := c.Upload(ctx, "k", bytes.NewReader(data), int64(size), threshold, partSize)
			if err != nil {
				t.Fatal(err)
			}
			if want := expectedETag(data, threshold, partSize); info.ETag != want || info.Size != int64(size) {
				t.Fatalf("got %+v, want size %d ETag %s", info, size, want)
			}
			if multipart := strings.Contains(info.ETag, "-"); multipart != (size >= threshold) {
				t.Fatalf("size %d: multipart=%v", size, multipart)
			}
			var buf bytes.Buffer
			got, err := c.Download(ctx, "k", &buf)
			if err != nil || got != info || !bytes.Equal(buf.Bytes(), data) {
				t.Fatalf("download: %+v %v, content equal: %v", got, err, bytes.Equal(buf.Bytes(), data))
			}
			if len(f.uploads) != 0 {
				t.Fatalf("%d multipart uploads left open", len(f.uploads))
			}
		})
	}
}

func TestUploadFailureAbortsMultipart(t *testing.T) {
	f, c := newFake(t)
	f.failPart = 3
	data := randomBytes(5000)
	_, err := c.Upload(context.Background(), "k", bytes.NewReader(data), 5000, 1000, 400)
	if err == nil || !strings.Contains(err.Error(), "part 3") {
		t.Fatalf("err = %v, want a failure of part 3", err)
	}
	if len(f.uploads) != 0 || len(f.objects) != 0 {
		t.Fatalf("left behind: %d uploads, %d objects", len(f.uploads), len(f.objects))
	}
}

func TestUploadRefusesTooManyParts(t *testing.T) {
	_, c := newFake(t)
	_, err := c.Upload(context.Background(), "k", bytes.NewReader(nil), MaxParts+1, 1, 1)
	if err == nil || !strings.Contains(err.Error(), "not possible") {
		t.Fatalf("err = %v", err)
	}
}

func TestNotFoundAndDelete(t *testing.T) {
	_, c := newFake(t)
	ctx := context.Background()
	if _, err := c.Head(ctx, "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("head: %v", err)
	}
	if _, err := c.Download(ctx, "none", io.Discard); !errors.Is(err, ErrNotFound) {
		t.Fatalf("download: %v", err)
	}
	if _, err := c.OpenRange(ctx, "none", 0, 10, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("range: %v", err)
	}
	if err := c.Delete(ctx, "none"); err != nil {
		t.Fatalf("delete of nothing: %v", err)
	}
	if _, err := c.Upload(ctx, "k", bytes.NewReader([]byte("abc")), 3, 1000, 400); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Head(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("head after delete: %v", err)
	}
}

func TestOpenRange(t *testing.T) {
	_, c := newFake(t)
	ctx := context.Background()
	data := randomBytes(5000)
	info, err := c.Upload(ctx, "k", bytes.NewReader(data), 5000, 1000, 400)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]int64{{0, 1}, {0, 5000}, {4999, 1}, {1234, 2345}} {
		body, err := c.OpenRange(ctx, "k", r[0], r[1], info.ETag)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		body.Close()
		if err != nil || !bytes.Equal(got, data[r[0]:r[0]+r[1]]) {
			t.Fatalf("range %v: %d bytes, err %v", r, len(got), err)
		}
	}
	if _, err := c.OpenRange(ctx, "k", 0, 10, "0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrChanged) {
		t.Fatalf("another ETag: %v", err)
	}
}

// Reads the way the server reads the records of an index: one SectionReader
// per (offset, length) entry on the same ReaderAt, copied in order.
func TestObjectReadAtIndexRecords(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	data := randomBytes(100000)
	info, err := c.Upload(ctx, "k", bytes.NewReader(data), int64(len(data)), 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	o := c.Object(ctx, "k", info.Size, info.ETag)
	o.ReadAhead = 10000
	var out bytes.Buffer
	var want []byte
	for off := int64(20000); off < 45000; off += 500 { // 50 records next to each other
		if _, err := io.Copy(&out, io.NewSectionReader(o, off, 500)); err != nil {
			t.Fatal(err)
		}
		want = append(want, data[off:off+500]...)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatal("content differs")
	}
	if n := f.count("GET k bytes="); n != 3 {
		t.Fatalf("%d range requests for 25000 bytes with a read-ahead of 10000, want 3", n)
	}

	// a read larger than the read-ahead: one request, exact range
	before := f.count("GET k bytes=")
	big := make([]byte, 30000)
	if n, err := o.ReadAt(big, 60000); n != 30000 || err != nil || !bytes.Equal(big, data[60000:90000]) {
		t.Fatalf("large read: %d %v", n, err)
	}
	if f.count("GET k bytes=60000-89999") != 1 || f.count("GET k bytes=")-before != 1 {
		t.Fatal("large read was not one request of its own range")
	}

	// the end of the object: short read with io.EOF, then EOF
	tail := make([]byte, 100)
	if n, err := o.ReadAt(tail, int64(len(data))-40); n != 40 || err != io.EOF || !bytes.Equal(tail[:40], data[len(data)-40:]) {
		t.Fatalf("tail read: %d %v", n, err)
	}
	if n, err := o.ReadAt(tail, int64(len(data))); n != 0 || err != io.EOF {
		t.Fatalf("read at the end: %d %v", n, err)
	}
}

func TestObjectReadAtAfterObjectChanged(t *testing.T) {
	_, c := newFake(t)
	ctx := context.Background()
	old := randomBytes(3000)
	info, err := c.Upload(ctx, "k", bytes.NewReader(old), 3000, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	o := c.Object(ctx, "k", info.Size, info.ETag)
	o.ReadAhead = 1000
	p := make([]byte, 100)
	if _, err := o.ReadAt(p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Upload(ctx, "k", bytes.NewReader(randomBytes(3001)[:3000]), 3000, 1<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := o.ReadAt(p, 2000); !errors.Is(err, ErrChanged) {
		t.Fatalf("read of a replaced object: %v", err)
	}
}

func TestObjectReadAtConcurrent(t *testing.T) {
	_, c := newFake(t)
	ctx := context.Background()
	data := randomBytes(50000)
	info, err := c.Upload(ctx, "k", bytes.NewReader(data), 50000, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	o := c.Object(ctx, "k", info.Size, info.ETag)
	o.ReadAhead = 4096
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			p := make([]byte, 700)
			for i := 0; i < 40; i++ {
				off := int64((g*7919 + i*1543) % 49000)
				if n, err := o.ReadAt(p, off); err != nil || !bytes.Equal(p[:n], data[off:off+int64(n)]) {
					errs <- fmt.Errorf("offset %d: n=%d err=%v", off, n, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func TestNewRefusesBadEndpoint(t *testing.T) {
	for _, ep := range []string{"host:9000", "ftp://host", " ", "https://"} {
		if _, err := New(Config{Endpoint: ep, Bucket: "b", AccessKey: "a", SecretKey: "s"}); err == nil {
			t.Errorf("endpoint %q accepted", ep)
		}
	}
}

// "no such bucket" is a 404 too, but it does not say that the object is gone
func TestNoSuchBucketIsNotErrNotFound(t *testing.T) {
	f, c := newFake(t)
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodHead {
			return false
		}
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
		return true
	}
	ctx := context.Background()
	_, err := c.Download(ctx, "k", io.Discard)
	if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("download: %v", err)
	}
	if _, err := c.OpenRange(ctx, "k", 0, 10, ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("range: %v", err)
	}
	if err := c.Delete(ctx, "k"); err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("delete: %v", err)
	}
	// an upload never reports "no such object"
	for _, size := range []int64{10, 5000} {
		_, err := c.Upload(ctx, "k", bytes.NewReader(randomBytes(5000)), size, 1000, 400)
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "NoSuchBucket") {
			t.Fatalf("upload of %d bytes: %v", size, err)
		}
	}
}

func TestDeleteOfMissingKeyAnswered404(t *testing.T) {
	f, c := newFake(t)
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		s3Error(w, http.StatusNotFound, "NoSuchKey")
		return true
	}
	if err := c.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
}

// the store took the upload, but then does not report the object
func TestUploadHeadFailureIsNotErrNotFound(t *testing.T) {
	f, c := newFake(t)
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead {
			return false
		}
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	for _, size := range []int64{10, 5000} {
		_, err := c.Upload(context.Background(), "k", bytes.NewReader(randomBytes(5000)), size, 1000, 400)
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "accepted the upload") {
			t.Fatalf("upload of %d bytes: %v", size, err)
		}
	}
	if len(f.objects) != 1 {
		t.Fatalf("%d objects", len(f.objects))
	}
}

// a store (or something in front of it) that ignores Range sends the whole
// object: that must not be taken for the range
func TestRangeAnswerIsChecked(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	data := randomBytes(5000)
	info, err := c.Upload(ctx, "k", bytes.NewReader(data), 5000, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// past the end of the object: the store answers with a shorter range
	if _, err := c.OpenRange(ctx, "k", 4900, 500, info.ETag); err == nil || !strings.Contains(err.Error(), "bytes 4900-4999/5000") {
		t.Fatalf("range past the end: %v", err)
	}
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		w.Header().Set("ETag", `"`+info.ETag+`"`)
		w.Header().Set("Content-Length", "5000")
		w.Write(data)
		return true
	}
	if _, err := c.OpenRange(ctx, "k", 3000, 100, info.ETag); err == nil || !strings.Contains(err.Error(), "without a range") {
		t.Fatalf("range ignored: %v", err)
	}
	o := c.Object(ctx, "k", info.Size, info.ETag)
	o.ReadAhead = 1000
	p := make([]byte, 100)
	if n, err := o.ReadAt(p, 3000); err == nil || n != 0 {
		t.Fatalf("ReadAt with the range ignored: n=%d err=%v", n, err)
	}
}

func TestDownloadWithoutContentLength(t *testing.T) {
	f, c := newFake(t)
	data := randomBytes(5000)
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		w.Header().Set("ETag", `"abc"`)
		w.(http.Flusher).Flush() // chunked from here on
		w.Write(data)
		return true
	}
	var buf bytes.Buffer
	info, err := c.Download(context.Background(), "k", &buf)
	if err != nil || info.Size != 5000 || info.ETag != "abc" || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("%+v %v", info, err)
	}
}

// blockingFake answers no request that match selects until the test ends
func blockingFake(t *testing.T, match func(r *http.Request) bool) (*fakeS3, *Client) {
	t.Helper()
	oldHeader, oldAbort := headerTimeout, abortTimeout
	headerTimeout, abortTimeout = 200*time.Millisecond, 500*time.Millisecond
	f, c := newFake(t) // New reads headerTimeout
	release := make(chan struct{})
	t.Cleanup(func() { // before the server is closed, which waits for its handlers
		close(release)
		headerTimeout, abortTimeout = oldHeader, oldAbort
	})
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if !match(r) {
			return false
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	}
	return f, c
}

func TestRequestWithoutAnswerEnds(t *testing.T) {
	_, c := blockingFake(t, func(r *http.Request) bool { return true })
	done := make(chan error, 1)
	go func() { _, err := c.Head(context.Background(), "k"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Head with context.Background() still waits after 60 s")
	}
}

func TestAbortHasItsOwnTimeLimit(t *testing.T) {
	_, c := blockingFake(t, func(r *http.Request) bool { return r.URL.Query().Get("uploadId") != "" })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := c.Upload(ctx, "k", bytes.NewReader(randomBytes(5000)), 5000, 1000, 400)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "could not be aborted") {
			t.Fatalf("err = %v", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("returned after %s", d)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Upload still waits 30 s after its context ended")
	}
}

// A client error of the store (not "no such key", not 408 or 429) is
// ErrRefused; a server error or a throttled request is not.
func TestClientErrorIsErrRefused(t *testing.T) {
	f, c := newFake(t)
	status, code := 0, ""
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodHead {
			w.WriteHeader(status)
		} else {
			s3Error(w, status, code)
		}
		return true
	}
	ctx := context.Background()
	for _, tc := range []struct {
		status  int
		code    string
		refused bool
	}{
		{http.StatusForbidden, "AccessDenied", true},
		{http.StatusBadRequest, "InvalidRequest", true},
		{http.StatusNotFound, "NoSuchBucket", true},
		{http.StatusTooManyRequests, "TooManyRequests", false},
		{http.StatusRequestTimeout, "RequestTimeout", false},
		{http.StatusInternalServerError, "InternalError", false},
	} {
		status, code = tc.status, tc.code
		if tc.status != http.StatusNotFound { // a HEAD answered 404 is ErrNotFound
			_, err := c.Head(ctx, "k")
			if err == nil || errors.Is(err, ErrRefused) != tc.refused || errors.Is(err, ErrNotFound) {
				t.Fatalf("head %d: %v", tc.status, err)
			}
		}
		err := c.Delete(ctx, "k")
		if err == nil || errors.Is(err, ErrRefused) != tc.refused || !strings.Contains(err.Error(), tc.code) {
			t.Fatalf("delete %d: %v", tc.status, err)
		}
	}
}

// staleHeads makes the fake answer the next n HEAD requests for key with
// the object old (a store that is slow to show a replacement).
func (f *fakeS3) staleHeads(key string, old fakeObject, n int) *int {
	left := n
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead || !strings.HasSuffix(r.URL.Path, "/"+key) || left == 0 {
			return false
		}
		left--
		w.Header().Set("ETag", `"`+old.etag+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(old.data)))
		return true
	}
	return &left
}

// The HEAD request after the replacement of an object may still be answered
// with the old object. The upload is then not reported with the old size and
// ETag at once: the store is asked again. If it keeps the old answer, that
// is what the caller gets, never an upload the store did not confirm.
func TestUploadOverStaleHead(t *testing.T) {
	StaleHeadWait = time.Millisecond
	t.Cleanup(func() { StaleHeadWait = 500 * time.Millisecond })
	for _, tc := range []struct {
		name  string
		size  int
		stale int
		fresh bool
	}{
		{"one request, fresh after two", 700, 2, true},
		{"one request, fresh at the last try", 700, StaleHeadTries, true},
		{"one request, never fresh", 700, 100, false},
		{"parts, fresh after two", 5000, 2, true},
		{"parts, fresh at the last try", 5000, StaleHeadTries, true},
		{"parts, never fresh", 5000, 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t)
			old := randomBytes(300)
			if _, err := c.Upload(context.Background(), "k", bytes.NewReader(old), int64(len(old)), 1000, 400); err != nil {
				t.Fatal(err)
			}
			left := f.staleHeads("k", fakeObject{old, md5hex(old)}, tc.stale)
			data := randomBytes(tc.size)
			info, err := c.Upload(context.Background(), "k", bytes.NewReader(data), int64(len(data)), 1000, 400)
			if err != nil {
				t.Fatal(err)
			}
			want := Info{Size: int64(len(data)), ETag: expectedETag(data, 1000, 400)}
			if !tc.fresh {
				want = Info{Size: 300, ETag: md5hex(old)}
				if asked := tc.stale - *left; asked != StaleHeadTries+1 {
					t.Errorf("%d HEAD requests answered with the old object, want %d", asked, StaleHeadTries+1)
				}
			}
			if info != want {
				t.Errorf("info = %+v, want %+v", info, want)
			}
		})
	}
}

// A store that gives no ETag for the upload is asked once.
func TestUploadWithoutETagAsksOnce(t *testing.T) {
	f, c := newFake(t)
	heads := 0
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.Method {
		case http.MethodPut:
			io.Copy(io.Discard, r.Body)
			return true // 200 without ETag
		case http.MethodHead:
			heads++
			w.Header().Set("ETag", `"abc"`)
			w.Header().Set("Content-Length", "650")
			return true
		}
		return false
	}
	info, err := c.Upload(context.Background(), "k", bytes.NewReader(randomBytes(700)), 700, 1000, 400)
	if err != nil || info.Size != 650 || heads != 1 {
		t.Fatalf("info = %+v, err = %v, %d HEAD requests; want the 650 bytes of one answer", info, err, heads)
	}
}

// The time limit of the caller ends the wait for a newer answer with the
// error of the limit, not with the old answer.
func TestUploadStaleHeadEndsWithContext(t *testing.T) {
	StaleHeadWait = time.Hour
	t.Cleanup(func() { StaleHeadWait = 500 * time.Millisecond })
	f, c := newFake(t)
	old := randomBytes(300)
	if _, err := c.Upload(context.Background(), "k", bytes.NewReader(old), 300, 1000, 400); err != nil {
		t.Fatal(err)
	}
	f.staleHeads("k", fakeObject{old, md5hex(old)}, 100)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	info, err := c.Upload(ctx, "k", bytes.NewReader(randomBytes(700)), 700, 1000, 400)
	if !errors.Is(err, context.DeadlineExceeded) || info != (Info{}) {
		t.Fatalf("info = %+v, err = %v; want the deadline error", info, err)
	}
}
