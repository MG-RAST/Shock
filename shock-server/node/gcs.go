package node

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// gcsURL is replaced by tests.
var gcsURL = "https://storage.googleapis.com"

// gcsRetryWait is the pause before the second try; it doubles for each further one.
var gcsRetryWait = time.Second

// gcsFetch copies an object of a Google Cloud Storage bucket to dst and
// checks it against the CRC32C the server sends. Requests that fail before
// any data arrived are tried up to three times.
func gcsFetch(ctx context.Context, bucket, object, apiKey string, dst io.Writer) error {
	res, err := gcsOpen(ctx, bucket, object, apiKey)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	crc := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	if _, err := io.Copy(io.MultiWriter(dst, crc), res.Body); err != nil {
		return err
	}
	// the checksum is that of the stored bytes: it says nothing about an
	// object that was stored compressed and decompressed on the way
	if res.Uncompressed || (res.Header.Get("X-Goog-Stored-Content-Encoding") == "gzip" && res.Header.Get("Content-Encoding") != "gzip") {
		return nil
	}
	if want, ok := gcsCRC(res.Header); ok && want != crc.Sum32() {
		return fmt.Errorf("checksum mismatch: got CRC32C %08x, want %08x", crc.Sum32(), want)
	}
	return nil
}

func gcsOpen(ctx context.Context, bucket, object, apiKey string) (*http.Response, error) {
	target := gcsURL + "/" + url.PathEscape(bucket) + "/" + url.PathEscape(object)
	if apiKey != "" {
		target += "?key=" + url.QueryEscape(apiKey)
	}
	wait := gcsRetryWait
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, errors.New("invalid bucket or object name")
		}
		res, err := http.DefaultClient.Do(req)
		if err == nil && res.StatusCode == http.StatusOK {
			return res, nil
		}
		retry := true
		if err != nil {
			// the text of a url.Error holds the URL, and so the key
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
		} else {
			res.Body.Close()
			retry = res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
			err = fmt.Errorf("server answered %s", res.Status)
		}
		if !retry || try == 3 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// gcsCRC reads "X-Goog-Hash: crc32c=<base64>,md5=<base64>", which may also
// come as several headers.
func gcsCRC(h http.Header) (uint32, bool) {
	for _, v := range strings.Split(strings.Join(h.Values("X-Goog-Hash"), ","), ",") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(v), "crc32c="); ok {
			b, err := base64.StdEncoding.DecodeString(s)
			if err == nil && len(b) == 4 {
				return binary.BigEndian.Uint32(b), true
			}
		}
	}
	return 0, false
}
