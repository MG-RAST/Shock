package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/stretchr/testify/assert"
)

// s3StreamEnv is a store (s3GoBucket) behind the real S3Download and FMOpen.
func s3StreamEnv(t *testing.T) (*guardStore, *s3GoBucket) {
	t.Helper()
	useLogger()
	gs, _ := s3pEnv(t)
	b, _, lc := s3GoBucketEnv(t)
	s3Download = S3Download
	conf.LocationsMap["s3"] = lc
	prevPoll, prevOpen, prevTransit := s3StreamPoll, s3StreamOpen, fmOpenTransitPoll
	s3StreamPoll, fmOpenTransitPoll = time.Millisecond, 5*time.Millisecond
	// the fetch outlives FileStream: wait for it before the settings go back
	var opens sync.WaitGroup
	var mu sync.Mutex
	s3StreamOpen = func(p string) (*os.File, error) {
		mu.Lock()
		opens.Add(1)
		mu.Unlock()
		defer opens.Done()
		return FMOpen(p)
	}
	t.Cleanup(func() {
		mu.Lock()
		opens.Wait()
		mu.Unlock()
		s3StreamPoll, s3StreamOpen, fmOpenTransitPoll = prevPoll, prevOpen, prevTransit
	})
	return gs, b
}

func s3StreamContent(n int) string {
	p := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(p)
	return string(p)
}

// s3StreamNode is a node whose data file was released and evicted: the
// object is in the store, its ETag recorded, no local file.
func s3StreamNode(t *testing.T, gs *guardStore, b *s3GoBucket, id string, content string) *Node {
	t.Helper()
	n := s3pNodeWith(t, gs, id, content)
	mustOK(t, os.Remove(dataPath(id)))
	sum := sha256.Sum256([]byte(content))
	n.File.Checksum["sha256"] = hex.EncodeToString(sum[:])
	n.Locations = []Location{{ID: "s3", Stored: true, ETag: md5Of(content)}}
	gs.mu.Lock()
	gs.nodes[id] = copyNode(n)
	gs.mu.Unlock()
	b.Lock()
	b.objects[id+".data"], b.etags[id+".data"] = []byte(content), md5Of(content)
	b.Unlock()
	return n
}

// s3StreamGate answers the GETs of the store: the n-th (from 0) with
// answers[n] (the last one for all later ones).
type s3StreamAnswer struct {
	etag  string
	size  int       // announced; 0: len(body)
	body  string    //
	hold  int       // bytes sent before waiting for gate
	gate  chan bool // true: send the rest, false: cut the connection
	begun chan bool // closed when the first bytes are out
}

func s3StreamGate(b *s3GoBucket, answers ...*s3StreamAnswer) *atomic.Int32 {
	var gets atomic.Int32
	b.Lock()
	b.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		i := int(gets.Add(1)) - 1
		a := answers[min(i, len(answers)-1)]
		size := a.size
		if size == 0 {
			size = len(a.body)
		}
		w.Header().Set("ETag", `"`+a.etag+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(size))
		if a.gate == nil {
			io.WriteString(w, a.body)
			return true
		}
		io.WriteString(w, a.body[:a.hold])
		w.(http.Flusher).Flush()
		if a.begun != nil {
			close(a.begun)
		}
		if !<-a.gate {
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, a.body[a.hold:])
		return true
	}
	b.Unlock()
	return &gets
}

func s3StreamInPlace(t *testing.T, id string, content string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		got, err := os.ReadFile(dataPath(id))
		return err == nil && string(got) == content
	}, 5*time.Second, 5*time.Millisecond, "data file in place after the fetch")
}

func s3StreamNotInPlace(t *testing.T, id string) {
	t.Helper()
	assert.Eventually(t, func() bool { return s3FetchLookup(id) == nil }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	_, err := os.Lstat(dataPath(id))
	assert.True(t, os.IsNotExist(err), "data file after a bad fetch: %v", err)
	_, err = os.Lstat(filepath.Join(uuid2CachePath(id), id+".data"))
	assert.True(t, os.IsNotExist(err), "cache file after a bad fetch: %v", err)
}

// The first bytes are readable while the store still holds back the rest;
// the last byte only when the fetch has ended.
func TestS3StreamFollowsFetch(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(300 << 10)
	id := uid("s3stream-follow")
	n := s3StreamNode(t, gs, b, id, content)
	a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 200 << 10, gate: make(chan bool), begun: make(chan bool)}
	gets := s3StreamGate(b, a)

	r, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r.Close()
	s, ok := r.(*s3Stream)
	if !assert.True(t, ok, "a stream that follows the fetch, got %T", r) {
		a.gate <- true
		return
	}
	head := make([]byte, 150<<10)
	_, err = io.ReadFull(r, head)
	mustOK(t, err)
	assert.Equal(t, content[:len(head)], string(head))
	_, err = os.Lstat(dataPath(id))
	assert.True(t, os.IsNotExist(err), "the fetch has not ended")

	a.gate <- true
	rest, err := io.ReadAll(r)
	mustOK(t, err)
	assert.Equal(t, content[len(head):], string(rest))
	assert.NoError(t, s.Err())
	s3StreamInPlace(t, id, content)
	assert.EqualValues(t, 1, gets.Load(), "one GET serves the reader and the cache")

	// now local: a plain file
	r2, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r2.Close()
	_, ok = r2.(*os.File)
	assert.True(t, ok, "local file, got %T", r2)
}

// With all bytes but the last one in the file the reader still waits for
// the end of the fetch.
func TestS3StreamHoldsBackTheEnd(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(100 << 10)
	id := uid("s3stream-hold")
	n := s3StreamNode(t, gs, b, id, content)
	other := content[:len(content)-1] + string(content[len(content)-1]^1)
	a := &s3StreamAnswer{etag: md5Of(content), body: other, hold: len(other) - 1, gate: make(chan bool), begun: make(chan bool)}
	s3StreamGate(b, a, &s3StreamAnswer{etag: md5Of(content), body: other})
	prev := s3DownloadTries
	s3DownloadTries = 1
	defer func() { s3DownloadTries = prev }()

	r, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r.Close()
	s, ok := r.(*s3Stream)
	if !assert.True(t, ok, "got %T", r) {
		a.gate <- true
		return
	}
	type res struct {
		p   []byte
		err error
	}
	done := make(chan res, 1)
	go func() { p, err := io.ReadAll(r); done <- res{p, err} }()
	select {
	case <-done:
		t.Fatal("the stream ended before the fetch")
	case <-time.After(100 * time.Millisecond):
	}
	a.gate <- true // the last byte differs
	got := <-done
	assert.Error(t, got.err)
	assert.Error(t, s.Err())
	assert.Less(t, len(got.p), len(content), "an object with other content is not handed out whole")
	s3StreamNotInPlace(t, id)
}

// The store announces another object than recorded at the release (other
// ETag, other size): no byte before the file is checked.
func TestS3StreamOnlyForTheRecordedObject(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(64 << 10)
	for name, a := range map[string]*s3StreamAnswer{
		"other etag": {etag: "0123456789abcdef0123456789abcdef", body: content},
		"other size": {etag: md5Of(content), body: content + "x"},
	} {
		t.Run(name, func(t *testing.T) {
			id := uid("s3stream-recorded")
			n := s3StreamNode(t, gs, b, id, content)
			a.hold, a.gate, a.begun = 1000, make(chan bool), make(chan bool)
			s3StreamGate(b, a)
			type res struct {
				r   DataReader
				err error
			}
			done := make(chan res, 1)
			go func() { r, err := n.FileStream(context.Background()); done <- res{r, err} }()
			<-a.begun
			select {
			case got := <-done:
				t.Fatalf("FileStream returned %T, %v before the fetch ended", got.r, got.err)
			case <-time.After(100 * time.Millisecond):
			}
			close(a.gate) // false: cut; the next tries get the whole answer
			a2 := *a
			a2.gate = nil
			b.Lock()
			b.hook = nil
			b.Unlock()
			s3StreamGate(b, &a2)
			got := <-done
			if name == "other etag" { // same content: the file is good
				mustOK(t, got.err)
				defer got.r.Close()
				_, ok := got.r.(*os.File)
				assert.True(t, ok, "got %T", got.r)
				return
			}
			assert.Error(t, got.err)
		})
	}
	// no ETag recorded for the location: as before
	id := uid("s3stream-noetag")
	n := s3StreamNode(t, gs, b, id, content)
	n.Locations[0].ETag = ""
	gs.mu.Lock()
	gs.nodes[id] = copyNode(n)
	gs.mu.Unlock()
	b.Lock()
	b.hook = nil
	b.Unlock()
	r, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r.Close()
	_, ok := r.(*os.File)
	assert.True(t, ok, "got %T", r)
}

// A try that breaks off is followed by a new one from the start. A reader
// goes on where it was if the bytes are the same, and fails if the first
// try gave it other bytes.
func TestS3StreamRetry(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(300 << 10)
	bad := "X" + content[1:]
	// "md5 only": a node from before the server stored a sha256
	for name, first := range map[string]string{"same bytes": content, "other bytes": bad, "other bytes, md5 only": bad} {
		t.Run(name, func(t *testing.T) {
			id := uid("s3stream-retry")
			n := s3StreamNode(t, gs, b, id, content)
			if name == "other bytes, md5 only" {
				delete(n.File.Checksum, "sha256")
			}
			a := &s3StreamAnswer{etag: md5Of(content), body: first, hold: 200 << 10, gate: make(chan bool), begun: make(chan bool)}
			gets := s3StreamGate(b, a, &s3StreamAnswer{etag: md5Of(content), body: content})
			r, err := n.FileStream(context.Background())
			mustOK(t, err)
			defer r.Close()
			if _, ok := r.(*s3Stream); !assert.True(t, ok, "got %T", r) {
				a.gate <- false
				return
			}
			head := make([]byte, 100<<10)
			_, err = io.ReadFull(r, head)
			mustOK(t, err)
			a.gate <- false
			rest, err := io.ReadAll(r)
			assert.EqualValues(t, 2, gets.Load())
			if name == "same bytes" {
				mustOK(t, err)
				assert.Equal(t, content, string(head)+string(rest))
			} else {
				assert.Error(t, err)
				assert.Less(t, len(head)+len(rest), len(content))
			}
			s3StreamInPlace(t, id, content) // the fetch itself ended well
		})
	}
}

// Several readers follow one fetch; one that reads nothing does not hold it up.
func TestS3StreamReaders(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(300 << 10)
	id := uid("s3stream-readers")
	n := s3StreamNode(t, gs, b, id, content)
	a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 100 << 10, gate: make(chan bool), begun: make(chan bool)}
	gets := s3StreamGate(b, a)
	var rs []DataReader
	for i := 0; i < 4; i++ {
		r, err := n.FileStream(context.Background())
		mustOK(t, err)
		defer r.Close()
		if _, ok := r.(*s3Stream); !assert.True(t, ok, "got %T", r) {
			a.gate <- true
			return
		}
		rs = append(rs, r)
	}
	a.gate <- true
	s3StreamInPlace(t, id, content) // rs[0] has read nothing
	var wg sync.WaitGroup
	for _, r := range rs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := io.ReadAll(r)
			assert.NoError(t, err)
			assert.True(t, string(got) == content, "content of a reader")
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, gets.Load())
}

// A reader that waits for bytes ends when it is closed or its request ends.
func TestS3StreamReaderGoesAway(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(100 << 10)
	for _, how := range []string{"close", "context"} {
		t.Run(how, func(t *testing.T) {
			id := uid("s3stream-away")
			n := s3StreamNode(t, gs, b, id, content)
			a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 10 << 10, gate: make(chan bool), begun: make(chan bool)}
			s3StreamGate(b, a)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, err := n.FileStream(ctx)
			mustOK(t, err)
			if _, ok := r.(*s3Stream); !assert.True(t, ok, "got %T", r) {
				a.gate <- true
				return
			}
			done := make(chan error, 1)
			go func() { _, err := io.ReadAll(r); done <- err }()
			time.Sleep(50 * time.Millisecond)
			if how == "close" {
				r.Close()
			} else {
				cancel()
			}
			select {
			case err := <-done:
				assert.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the reader still waits")
			}
			r.Close()
			a.gate <- true
			s3StreamInPlace(t, id, content) // the fetch does not depend on the reader
		})
	}
}

// Without s3_go_client, and for nodes that are not read from the start of
// one data file, FileStream is FileReader.
func TestS3StreamNotUsed(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(64 << 10)
	id := uid("s3stream-off")
	n := s3StreamNode(t, gs, b, id, content)
	a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 1000, gate: make(chan bool), begun: make(chan bool)}
	s3StreamGate(b, a)
	sub := *n
	sub.Type = "subset"
	done := make(chan DataReader, 1)
	go func() {
		r, err := sub.FileStream(context.Background())
		assert.NoError(t, err)
		done <- r
	}()
	<-a.begun
	select {
	case r := <-done:
		t.Fatalf("got %T before the fetch ended", r)
	case <-time.After(100 * time.Millisecond):
	}
	a.gate <- true
	r := <-done
	if assert.NotNil(t, r) {
		_, ok := r.(*os.File)
		assert.True(t, ok, "got %T", r)
		r.Close()
	}

	// a node that does not describe the content of the data owner (size,
	// md5) does not follow its fetch
	for name, change := range map[string]func(n *Node){
		"other md5":  func(n *Node) { n.File.Checksum = map[string]string{"md5": md5Of("x")} },
		"other size": func(n *Node) { n.File.Size++ },
	} {
		t.Run(name, func(t *testing.T) {
			id := uid("s3stream-other")
			n := s3StreamNode(t, gs, b, id, content)
			a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 1000, gate: make(chan bool), begun: make(chan bool)}
			s3StreamGate(b, a)
			other := *n
			change(&other)
			done := make(chan DataReader, 1)
			go func() {
				r, err := other.FileStream(context.Background())
				assert.NoError(t, err)
				done <- r
			}()
			<-a.begun
			select {
			case r := <-done:
				t.Fatalf("got %T before the fetch ended", r)
			case <-time.After(100 * time.Millisecond):
			}
			a.gate <- true
			if r := <-done; assert.NotNil(t, r) {
				_, ok := r.(*os.File)
				assert.True(t, ok, "got %T", r)
				r.Close()
			}
		})
	}

	// without s3_go_client no fetch is registered
	conf.S3_GO_CLIENT = false
	assert.Nil(t, s3FetchStart("x", os.DevNull, n, "s3"))
}

// The bytes have the md5 of the node but not its sha256: the stream fails.
// A file of one byte is held back whole.
func TestS3StreamSHA256AndOneByte(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(64 << 10)
	id := uid("s3stream-sha")
	n := s3StreamNode(t, gs, b, id, content)
	n.File.Checksum["sha256"] = "00" + n.File.Checksum["sha256"][2:]
	a := &s3StreamAnswer{etag: md5Of(content), body: content, hold: 1000, gate: make(chan bool), begun: make(chan bool)}
	s3StreamGate(b, a)
	r, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r.Close()
	if _, ok := r.(*s3Stream); !assert.True(t, ok, "got %T", r) {
		a.gate <- true
		return
	}
	a.gate <- true
	got, err := io.ReadAll(r)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "sha256")
	}
	assert.Less(t, len(got), len(content))
	assert.Error(t, StreamErr(r))
	s3StreamInPlace(t, id, content) // the fetch compares the md5 only

	id = uid("s3stream-one")
	n = s3StreamNode(t, gs, b, id, "x")
	a = &s3StreamAnswer{etag: md5Of("x"), body: "x", hold: 0, gate: make(chan bool), begun: make(chan bool)}
	s3StreamGate(b, a)
	r1, err := n.FileStream(context.Background())
	mustOK(t, err)
	defer r1.Close()
	if _, ok := r1.(*s3Stream); !assert.True(t, ok, "got %T", r1) {
		a.gate <- true
		return
	}
	a.gate <- true
	got, err = io.ReadAll(r1)
	mustOK(t, err)
	assert.Equal(t, "x", string(got))
}

// s3StreamServe answers as the download handler does (controller/node
// single.go, "download full file"): FileStream, request.Streamer with the
// size of the node, then StreamErr.
func s3StreamServe(n *Node) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nf, err := n.FileStream(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer nf.Close()
		s := &request.Streamer{R: []file.SectionReader{nf}, W: w, ContentType: "application/octet-stream", Filename: "f", Size: n.File.Size}
		s.Stream(false)
		if StreamErr(nf) != nil {
			panic(http.ErrAbortHandler)
		}
	})
}

// Over HTTP: a good stream is the whole file; one that fails is a response
// that the client sees break off, never a complete one.
func TestS3StreamHTTP(t *testing.T) {
	gs, b := s3StreamEnv(t)
	content := s3StreamContent(300 << 10)
	other := content[:len(content)-1] + string(content[len(content)-1]^1)
	prev := s3DownloadTries
	s3DownloadTries = 1
	defer func() { s3DownloadTries = prev }()
	for name, body := range map[string]string{"good": content, "other content": other} {
		t.Run(name, func(t *testing.T) {
			id := uid("s3stream-http")
			n := s3StreamNode(t, gs, b, id, content)
			a := &s3StreamAnswer{etag: md5Of(content), body: body, hold: 200 << 10, gate: make(chan bool), begun: make(chan bool)}
			s3StreamGate(b, a, &s3StreamAnswer{etag: md5Of(content), body: body})
			srv := httptest.NewServer(s3StreamServe(n))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			mustOK(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.EqualValues(t, len(content), resp.ContentLength)
			head := make([]byte, 100<<10)
			_, err = io.ReadFull(resp.Body, head) // before the store sent the rest
			mustOK(t, err)
			a.gate <- true
			rest, err := io.ReadAll(resp.Body)
			if name == "good" {
				mustOK(t, err)
				assert.True(t, string(head)+string(rest) == content, "content")
				s3StreamInPlace(t, id, content)
				return
			}
			assert.Error(t, err, "the client must see the response break off")
			assert.Less(t, len(head)+len(rest), len(content))
			s3StreamNotInPlace(t, id)
		})
	}
}
