package node

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func gcsServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	oldURL, oldWait := gcsURL, gcsRetryWait
	gcsURL, gcsRetryWait = srv.URL, time.Millisecond
	t.Cleanup(func() { srv.Close(); gcsURL, gcsRetryWait = oldURL, oldWait })
}

func crcHeader(s string) string {
	b := binary.BigEndian.AppendUint32(nil, crc32.Checksum([]byte(s), crc32.MakeTable(crc32.Castagnoli)))
	return "crc32c=" + base64.StdEncoding.EncodeToString(b)
}

func TestGCSFetch(t *testing.T) {
	const key = "se cret&x"
	tests := []struct {
		name    string
		fail    []int // statuses answered first
		hash    string
		length  string
		want    string
		wantErr string
		tries   int
	}{
		{name: "checked", hash: crcHeader("hello"), want: "hello", tries: 1},
		{name: "md5 listed first", hash: "md5=AAAA, " + crcHeader("hello"), want: "hello", tries: 1},
		{name: "no checksum", want: "hello", tries: 1},
		{name: "wrong checksum", hash: crcHeader("other"), wantErr: "checksum mismatch", tries: 1},
		{name: "cut off", length: "100", wantErr: "EOF", tries: 1},
		{name: "retried", fail: []int{503, 429}, want: "hello", tries: 3},
		{name: "gives up", fail: []int{500, 500, 500, 500}, wantErr: "500", tries: 3},
		{name: "not found", fail: []int{404}, wantErr: "404", tries: 1},
		{name: "refused", fail: []int{403}, wantErr: "403", tries: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tries := 0
			gcsServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/bucket/id.data", r.URL.Path)
				assert.Equal(t, key, r.URL.Query().Get("key"))
				tries++
				if tries <= len(tt.fail) {
					w.WriteHeader(tt.fail[tries-1])
					return
				}
				if tt.hash != "" {
					w.Header().Set("X-Goog-Hash", tt.hash)
				}
				if tt.length != "" {
					w.Header().Set("Content-Length", tt.length)
				}
				w.Write([]byte("hello"))
			})
			var b strings.Builder
			err := gcsFetch(context.Background(), "bucket", "id.data", key, &b)
			assert.Equal(t, tt.tries, tries)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, b.String())
		})
	}
}

func TestGCSFetchErrorHidesKey(t *testing.T) {
	gcsServer(t, func(w http.ResponseWriter, r *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	})
	err := gcsFetch(context.Background(), "bucket", "id.data", "topsecret", &strings.Builder{})
	if assert.Error(t, err) {
		assert.NotContains(t, err.Error(), "topsecret")
	}
}
