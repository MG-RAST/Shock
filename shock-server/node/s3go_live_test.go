//go:build s3live

package node

// HEAD and delete with s3_go_client against a real store. Not part of the
// normal tests:
//
//	SHOCK_S3_TEST_CONF=/path/to/file SHOCK_S3_TEST_BUCKET=bucket go test -tags s3live -run TestS3GoLive ./shock-server/node/
//
// The file is the one of the live test of package s3store. The one object
// it makes is named s3store-livetest-<time>-<pid>-node.data and is deleted.

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

func TestS3GoLive(t *testing.T) {
	path, bucket := os.Getenv("SHOCK_S3_TEST_CONF"), os.Getenv("SHOCK_S3_TEST_BUCKET")
	if path == "" || bucket == "" {
		t.Skip("SHOCK_S3_TEST_CONF and SHOCK_S3_TEST_BUCKET are not set")
	}
	raw, err := os.ReadFile(path)
	mustOK(t, err)
	kv := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "="); ok {
			kv[k] = strings.Trim(v, `"'`)
		}
	}
	if kv["S3_ENDPOINT_URL"] == "" || kv["S3_ACCESS_KEY"] == "" || kv["S3_SECRET_KEY"] == "" {
		t.Fatal("the file needs S3_ENDPOINT_URL, S3_ACCESS_KEY and S3_SECRET_KEY")
	}
	prev := conf.S3_GO_CLIENT
	t.Cleanup(func() { conf.S3_GO_CLIENT = prev })
	conf.S3_GO_CLIENT = true
	lc := &conf.LocationConfig{ID: "live", Type: "S3", Bucket: bucket, URL: kv["S3_ENDPOINT_URL"], AuthKey: kv["S3_ACCESS_KEY"], SecretKey: kv["S3_SECRET_KEY"]}
	id := fmt.Sprintf("s3store-livetest-%d-%d-node", time.Now().Unix(), os.Getpid())

	_, found, err := S3Head(id, lc)
	assert.NoError(t, err)
	assert.False(t, found, "not there yet")

	content := []byte("s3_go_client live test\n")
	c, err := s3GoClient(lc)
	mustOK(t, err)
	_, err = c.Upload(context.Background(), id+".data", bytes.NewReader(content), int64(len(content)), 8<<20, 8<<20)
	mustOK(t, err)
	t.Cleanup(func() { _ = c.Delete(context.Background(), id+".data") })

	out, found, err := S3Head(id, lc)
	assert.NoError(t, err)
	assert.True(t, found)
	sum := md5.Sum(content)
	assert.NoError(t, s3Confirms(out, int64(len(content)), func(string) (string, error) { return hex.EncodeToString(sum[:]), nil }))

	// another secret key: refused for this request, not "no answer"
	wrong := *lc
	wrong.SecretKey = "wrong" + lc.SecretKey
	_, _, err = S3Head(id, &wrong)
	assert.ErrorIs(t, err, errS3ObjectError)
	assert.ErrorIs(t, S3Delete(id, &wrong), errS3ObjectError)

	assert.NoError(t, S3Delete(id, lc))
	_, found, err = S3Head(id, lc)
	assert.NoError(t, err)
	assert.False(t, found, "deleted")
	assert.NoError(t, S3Delete(id, lc), "deleting it again is not an error")
}
