package request

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFetchFileStream(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing.txt" {
			http.Error(w, "not here", http.StatusNotFound)
			return
		}
		io.WriteString(w, "payload")
	})

	t.Run("http ok", func(t *testing.T) {
		srv := httptest.NewServer(handler)
		defer srv.Close()
		name, body, err := fetchFileStream(context.Background(), srv.URL+"/dir/data.txt")
		if !assert.NoError(t, err) {
			return
		}
		defer body.Close()
		b, _ := io.ReadAll(body)
		assert.Equal(t, "data.txt", name)
		assert.Equal(t, "payload", string(b))
	})

	t.Run("http error status", func(t *testing.T) {
		srv := httptest.NewServer(handler)
		defer srv.Close()
		_, _, err := fetchFileStream(context.Background(), srv.URL+"/missing.txt")
		assert.Error(t, err)
	})

	t.Run("https with untrusted certificate is refused", func(t *testing.T) {
		srv := httptest.NewTLSServer(handler)
		defer srv.Close()
		_, body, err := fetchFileStream(context.Background(), srv.URL+"/data.txt")
		if body != nil {
			body.Close()
		}
		assert.Error(t, err)
	})

	t.Run("server that never sends headers times out", func(t *testing.T) {
		assert.Equal(t, urlHeaderTimeout, urlClient.Transport.(*http.Transport).ResponseHeaderTimeout)
		origClient := urlClient
		tr := newURLTransport()
		tr.ResponseHeaderTimeout = 200 * time.Millisecond
		urlClient = &http.Client{Transport: tr}
		defer func() { urlClient = origClient }()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		defer srv.Close()
		defer close(release)
		start := time.Now()
		_, body, err := fetchFileStream(context.Background(), srv.URL+"/data.txt")
		if body != nil {
			body.Close()
		}
		assert.Error(t, err)
		assert.Less(t, time.Since(start), 10*time.Second)
	})

	t.Run("invalid url", func(t *testing.T) {
		_, _, err := fetchFileStream(context.Background(), "not a url")
		assert.Error(t, err)
		_, _, err = fetchFileStream(context.Background(), "http://%zz/x") // unparseable: must not panic
		assert.Error(t, err)
	})
}
