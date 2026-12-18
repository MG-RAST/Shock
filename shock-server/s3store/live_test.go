//go:build s3live

package s3store

// A run against a real store. Not part of the normal tests:
//
//	SHOCK_S3_TEST_CONF=/path/to/file SHOCK_S3_TEST_BUCKET=bucket go test -tags s3live -run TestLive ./shock-server/s3store/
//
// The file holds lines "export S3_ACCESS_KEY=...", "export S3_SECRET_KEY=..."
// and "export S3_ENDPOINT_URL=...". SHOCK_S3_TEST_MB sets the object size
// (default 20). Every object it makes is named s3store-livetest-* and is
// deleted at the end.

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestLive(t *testing.T) {
	path, bucket := os.Getenv("SHOCK_S3_TEST_CONF"), os.Getenv("SHOCK_S3_TEST_BUCKET")
	if path == "" || bucket == "" {
		t.Skip("SHOCK_S3_TEST_CONF and SHOCK_S3_TEST_BUCKET are not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	kv := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "="); ok {
			kv[k] = strings.Trim(v, `"'`)
		}
	}
	// no fall back to AWS with the keys of another store
	if kv["S3_ENDPOINT_URL"] == "" || kv["S3_ACCESS_KEY"] == "" || kv["S3_SECRET_KEY"] == "" {
		t.Fatal("the file needs S3_ENDPOINT_URL, S3_ACCESS_KEY and S3_SECRET_KEY")
	}
	c, err := New(Config{Endpoint: kv["S3_ENDPOINT_URL"], Bucket: bucket, AccessKey: kv["S3_ACCESS_KEY"], SecretKey: kv["S3_SECRET_KEY"]})
	if err != nil {
		t.Fatal(err)
	}
	mb := 20
	if s := os.Getenv("SHOCK_S3_TEST_MB"); s != "" {
		if mb, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	const threshold, partSize = 8 << 20, 8 << 20
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	stamp := fmt.Sprintf("s3store-livetest-%d-%d", time.Now().Unix(), os.Getpid())

	// Objects an earlier run left behind (a crashed test) are removed first,
	// but only those older than an hour: a younger one may belong to a run
	// that is going on. At the end nothing of this run may be left.
	list := func(prefix string) (keys []string) {
		out, err := c.api.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: aws.String(prefix)})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		return keys
	}
	for _, key := range list("s3store-livetest-") {
		made, err := strconv.ParseInt(strings.SplitN(strings.TrimPrefix(key, "s3store-livetest-"), "-", 2)[0], 10, 64)
		if err != nil || time.Since(time.Unix(made, 0)) < time.Hour {
			t.Logf("not removing %s: not older than an hour", key)
			continue
		}
		t.Logf("removing %s, left by an earlier run", key)
		if err := c.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // registered first, so it runs after the deletes below
		if left := list(stamp + "-"); len(left) != 0 {
			t.Errorf("left in the bucket: %v", left)
		}
	})

	for _, tc := range []struct {
		name string
		size int
	}{{"small", 1 << 20}, {"multipart", mb<<20 + 12345}} {
		key := stamp + "-" + tc.name
		data := randomBytes(tc.size)
		t.Cleanup(func() {
			if err := c.Delete(context.Background(), key); err != nil {
				t.Errorf("clean-up of %s: %v", key, err)
			}
			if _, err := c.Head(context.Background(), key); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s after its delete: %v", key, err)
			}
		})
		if _, err := c.Head(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("head before the upload: %v", err)
		}
		start := time.Now()
		info, err := c.Upload(ctx, key, bytes.NewReader(data), int64(tc.size), threshold, partSize)
		if err != nil {
			t.Fatal(err)
		}
		up := time.Since(start)
		if want := expectedETag(data, threshold, partSize); info.Size != int64(tc.size) || info.ETag != want {
			t.Fatalf("%s: store reports %+v, want size %d ETag %s", tc.name, info, tc.size, want)
		}
		start = time.Now()
		sum := md5.New()
		got, err := c.Download(ctx, key, sum)
		if err != nil || got != info || !bytes.Equal(sum.Sum(nil), md5sum(data)) {
			t.Fatalf("%s: download %+v %v", tc.name, got, err)
		}
		down := time.Since(start)

		// ranges: first byte, last bytes, across a part boundary
		for _, r := range [][2]int64{{0, 1}, {int64(tc.size) - 100, 100}, {int64(min(tc.size, partSize)) - 5000, 9000}} {
			if r[0]+r[1] > int64(tc.size) {
				continue
			}
			body, err := c.OpenRange(ctx, key, r[0], r[1], info.ETag)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(body)
			body.Close()
			if err != nil || !bytes.Equal(b, data[r[0]:r[0]+r[1]]) {
				t.Fatalf("%s: range %v: %d bytes, %v", tc.name, r, len(b), err)
			}
		}
		if _, err := c.OpenRange(ctx, key, 0, 10, "0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrChanged) {
			t.Fatalf("%s: range with another ETag: %v", tc.name, err)
		}

		// 200 records of 4 KiB next to each other through the ReaderAt
		o := c.Object(ctx, key, info.Size, info.ETag)
		o.ReadAhead = 256 << 10
		start = time.Now()
		var out bytes.Buffer
		base := int64(tc.size / 3)
		records := min(200, (int64(tc.size)-base)/4096)
		for i := int64(0); i < records; i++ {
			if _, err := io.Copy(&out, io.NewSectionReader(o, base+i*4096, 4096)); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(out.Bytes(), data[base:base+records*4096]) {
			t.Fatalf("%s: records differ", tc.name)
		}
		t.Logf("%s: %d bytes, ETag %s, upload %s, download %s, %d records of 4 KiB %s", tc.name, tc.size, info.ETag, up.Round(time.Millisecond), down.Round(time.Millisecond), records, time.Since(start).Round(time.Millisecond))
	}
}

func md5sum(b []byte) []byte { s := md5.Sum(b); return s[:] }
