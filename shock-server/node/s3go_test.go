package node

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// s3GoStore is an S3 stand-in for the requests of s3_go_client: answer
// answers each request, requests lists "<METHOD> <path>" of those received.
type s3GoStore struct {
	sync.Mutex
	requests []string
	answer   func(w http.ResponseWriter, r *http.Request)
}

func s3GoXMLError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// s3GoEnv turns s3_go_client on and returns a store and a location for it.
// The scripts on PATH fail, so a request that still went to one fails the
// test.
func s3GoEnv(t *testing.T) (*s3GoStore, *conf.LocationConfig) {
	t.Helper()
	st := &s3GoStore{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.Lock()
		st.requests = append(st.requests, r.Method+" "+r.URL.Path)
		answer := st.answer
		st.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/") {
			s3GoXMLError(w, http.StatusForbidden, "NotSigned")
			return
		}
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	fakeTool(t, "boto-s3-upload.py", "exit 1\n")
	fakeTool(t, "boto-s3-delete.py", "exit 1\n")
	prev, prevHead, prevDelete := conf.S3_GO_CLIENT, s3HeadTimeout, s3DeleteTimeout
	t.Cleanup(func() { conf.S3_GO_CLIENT, s3HeadTimeout, s3DeleteTimeout = prev, prevHead, prevDelete })
	conf.S3_GO_CLIENT = true
	return st, &conf.LocationConfig{ID: "s3", Type: "S3", Bucket: "b", Region: "r", URL: srv.URL, AuthKey: "AKIAEXAMPLE", SecretKey: "s3cr3t"}
}

func (st *s3GoStore) set(answer func(w http.ResponseWriter, r *http.Request)) {
	st.Lock()
	st.answer = answer
	st.requests = nil
	st.Unlock()
}

func (st *s3GoStore) got() []string {
	st.Lock()
	defer st.Unlock()
	return append([]string(nil), st.requests...)
}

// S3Head with s3_go_client: the same outcomes as with the script.
func TestS3GoHead(t *testing.T) {
	st, lc := s3GoEnv(t)

	st.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "12345")
		w.Header().Set("ETag", `"0123456789abcdef0123456789abcdef-3"`)
	})
	out, found, err := S3Head("abc", lc)
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, []string{"HEAD /b/abc.data"}, st.got())
	size, etag, err := s3ParseHead(out)
	assert.NoError(t, err)
	assert.Equal(t, int64(12345), size)
	assert.Equal(t, "0123456789abcdef0123456789abcdef-3", etag)

	// no ETag: only the size
	st.set(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Length", "7") })
	out, found, err = S3Head("abc", lc)
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "7", strings.TrimSpace(out))

	// no such object
	st.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	out, found, err = S3Head("abc", lc)
	assert.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, "", out)

	// a client error for this object
	st.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	_, found, err = S3Head("abc", lc)
	assert.False(t, found)
	assert.ErrorIs(t, err, errS3ObjectError)
	assert.ErrorContains(t, err, "403")

	assert.Equal(t, []string{"HEAD /b/abc.data"}, st.got())
	st.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusPreconditionFailed) })
	_, _, err = S3Head("abc", lc)
	assert.ErrorIs(t, err, errS3ObjectError)

	// no answer: a server error, a throttled request, a request timeout
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusRequestTimeout} {
		st.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
		_, found, err = S3Head("abc", lc)
		assert.False(t, found)
		assert.ErrorContains(t, err, fmt.Sprint(status))
		assert.False(t, errors.Is(err, errS3ObjectError), "%d: %v", status, err)
		assert.NotEmpty(t, st.got(), "asked the store")
	}

	// an answer without a size is no answer
	st.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.Header().Set("Transfer-Encoding", "identity")
	})
	_, found, err = S3Head("abc", lc)
	assert.False(t, found)
	assert.ErrorContains(t, err, "Content-Length")
	assert.False(t, errors.Is(err, errS3ObjectError))

	// a long answer of the store is cut, and is one line
	st.set(func(w http.ResponseWriter, r *http.Request) {
		s3GoXMLError(w, http.StatusForbidden, "AccessDenied\n"+strings.Repeat("x", 3000))
	})
	err = S3Delete("abc", lc)
	assert.ErrorIs(t, err, errS3ObjectError)
	assert.Less(t, len(err.Error()), 600)
	assert.NotContains(t, err.Error(), "\n")

	// no answer within the time limit
	s3HeadTimeout = 200 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	st.set(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	start := time.Now()
	_, found, err = S3Head("abc", lc)
	assert.False(t, found)
	assert.ErrorContains(t, err, "no answer within")
	assert.False(t, errors.Is(err, errS3ObjectError))
	assert.Less(t, time.Since(start), 10*time.Second)
}

// S3DeleteObject with s3_go_client: the same outcomes as with the script.
func TestS3GoDelete(t *testing.T) {
	st, lc := s3GoEnv(t)

	st.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	assert.NoError(t, S3Delete("abc", lc))
	assert.NoError(t, S3DeleteObject("abc.node.zip", lc))
	assert.Equal(t, []string{"DELETE /b/abc.data", "DELETE /b/abc.node.zip"}, st.got())

	// a store that answers "no such key": deleted
	st.set(func(w http.ResponseWriter, r *http.Request) { s3GoXMLError(w, http.StatusNotFound, "NoSuchKey") })
	assert.NoError(t, S3Delete("abc", lc))

	// client errors for this object, a missing bucket among them
	for _, code := range []string{"AccessDenied", "NoSuchBucket"} {
		status := http.StatusForbidden
		if code == "NoSuchBucket" {
			status = http.StatusNotFound
		}
		st.set(func(w http.ResponseWriter, r *http.Request) { s3GoXMLError(w, status, code) })
		err := S3Delete("abc", lc)
		assert.ErrorIs(t, err, errS3ObjectError)
		assert.ErrorContains(t, err, code)
	}

	// no answer
	st.set(func(w http.ResponseWriter, r *http.Request) {
		s3GoXMLError(w, http.StatusServiceUnavailable, "SlowDown")
	})
	err := S3Delete("abc", lc)
	assert.ErrorContains(t, err, "SlowDown")
	assert.False(t, errors.Is(err, errS3ObjectError), "%v", err)

	s3DeleteTimeout = 200 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	st.set(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	err = S3Delete("abc", lc)
	assert.ErrorContains(t, err, "no answer within")
	assert.False(t, errors.Is(err, errS3ObjectError))
	assert.NotEmpty(t, st.got(), "asked the store")
}

// Without s3_go_client nothing changes: the scripts are run.
func TestS3GoOffRunsScripts(t *testing.T) {
	st, lc := s3GoEnv(t)
	conf.S3_GO_CLIENT = false
	st.set(func(w http.ResponseWriter, r *http.Request) {})
	fakeTool(t, "boto-s3-upload.py", "echo 5 abc\n")
	fakeTool(t, "boto-s3-delete.py", "exit 0\n")
	out, found, err := S3Head("abc", lc)
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "5 abc", strings.TrimSpace(out))
	assert.NoError(t, S3Delete("abc", lc))
	assert.Empty(t, st.got())
}

// One client per address and credentials.
func TestS3GoClientIsShared(t *testing.T) {
	lc := &conf.LocationConfig{ID: "s3", Type: "S3", Bucket: "b", URL: "http://127.0.0.1:1", AuthKey: "k", SecretKey: "s"}
	a, err := s3GoClient(lc)
	assert.NoError(t, err)
	other := *lc
	other.ID = "s3-again"
	b, err := s3GoClient(&other)
	assert.NoError(t, err)
	assert.Same(t, a, b)
	other.SecretKey = "t"
	c, err := s3GoClient(&other)
	assert.NoError(t, err)
	assert.NotSame(t, a, c)
	other.URL = "not a url"
	_, err = s3GoClient(&other)
	assert.Error(t, err)
}

// Region, bucket and URL are taken as the scripts get them; a location
// without keys, or whose URL would be empty for the client, sends nothing.
func TestS3GoLocationValues(t *testing.T) {
	st, lc := s3GoEnv(t)
	st.set(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "/r/s3/aws4_request") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	spaced := *lc
	spaced.Region, spaced.Bucket = "r ", "b other"
	assert.NoError(t, S3Delete("abc", &spaced))
	assert.Equal(t, []string{"DELETE /b/abc.data"}, st.got())

	st.set(func(w http.ResponseWriter, r *http.Request) {})
	for _, bad := range []func(*conf.LocationConfig){
		func(l *conf.LocationConfig) { l.AuthKey = "" },
		func(l *conf.LocationConfig) { l.SecretKey = "" },
		func(l *conf.LocationConfig) { l.URL = " " + l.URL },
	} {
		l := *lc
		bad(&l)
		_, found, err := S3Head("abc", &l)
		assert.False(t, found)
		assert.ErrorContains(t, err, "location s3")
		assert.False(t, errors.Is(err, errS3ObjectError))
		assert.Error(t, S3Delete("abc", &l))
	}
	assert.Empty(t, st.got(), "no request")
}
