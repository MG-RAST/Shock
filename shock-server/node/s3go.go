package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/s3store"
)

// With [Cache] s3_go_client the HEAD and delete requests to S3 locations
// (S3Head, S3DeleteObject) are sent by the server itself with package
// s3store; without it by the boto3 scripts, as uploads and downloads are in
// both cases. Both ways report the same outcomes.

// s3ClientKey is what a client of s3store depends on.
type s3ClientKey struct {
	url, region, bucket, authKey, secretKey string
}

// s3Clients holds one client per S3 address and credentials, so that
// requests share connections.
var s3Clients = struct {
	sync.Mutex
	m map[s3ClientKey]*s3store.Client
}{m: map[s3ClientKey]*s3store.Client{}}

// s3GoClient returns the client for an S3 location. Bucket and URL are the
// ones the scripts get (s3Address), and so is the region (up to the first
// white space). The location needs AuthKey and SecretKey: unlike boto3 the
// client looks for credentials nowhere else.
func s3GoClient(location *conf.LocationConfig) (*s3store.Client, error) {
	bucket, url := s3Address(location)
	if url == "" && location.URL != "" {
		// not a request to AWS with the keys of this location
		return nil, fmt.Errorf("location %s: the URL starts with white space", location.ID)
	}
	if location.AuthKey == "" || location.SecretKey == "" {
		return nil, fmt.Errorf("location %s: s3_go_client needs AuthKey and SecretKey in Locations.yaml", location.ID)
	}
	region := ""
	if f := strings.Fields(location.Region); len(f) > 0 {
		region = f[0]
	}
	key := s3ClientKey{url, region, bucket, location.AuthKey, location.SecretKey}
	s3Clients.Lock()
	defer s3Clients.Unlock()
	if c := s3Clients.m[key]; c != nil {
		return c, nil
	}
	c, err := s3store.New(s3store.Config{
		Endpoint:  url,
		Region:    region,
		Bucket:    bucket,
		AccessKey: location.AuthKey,
		SecretKey: location.SecretKey,
	})
	if err != nil {
		return nil, fmt.Errorf("location %s: %w", location.ID, err)
	}
	s3Clients.m[key] = c
	return c, nil
}

// s3GoErrText is the text of err on one line, its end if it is longer than
// 500 bytes (as scriptErr bounds what a script wrote): the answer of a store
// can be long.
func s3GoErrText(err error) string {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if len(msg) > 500 {
		msg = msg[len(msg)-500:]
	}
	return msg
}

// s3GoErr turns the error of a request that ran under ctx with the time
// limit timeout into what the script callers report: "no answer within"
// after the time limit, errS3ObjectError for a client error of the store
// (among them "precondition failed"), a plain error otherwise (no answer).
func s3GoErr(ctx context.Context, timeout time.Duration, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("no answer within %s", timeout)
	}
	if errors.Is(err, s3store.ErrRefused) || errors.Is(err, s3store.ErrChanged) {
		return fmt.Errorf("%w: %s", errS3ObjectError, s3GoErrText(err))
	}
	return errors.New(s3GoErrText(err))
}

// s3HeadGo is S3Head for the object name without the script.
func s3HeadGo(name string, location *conf.LocationConfig) (out string, found bool, err error) {
	c, err := s3GoClient(location)
	if err != nil {
		return "", false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), s3HeadTimeout)
	defer cancel()
	info, err := c.Head(ctx, name)
	if errors.Is(err, s3store.ErrNotFound) && ctx.Err() == nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, s3GoErr(ctx, s3HeadTimeout, err)
	}
	if info.ETag == "" {
		return fmt.Sprintf("%d\n", info.Size), true, nil
	}
	return fmt.Sprintf("%d %s\n", info.Size, info.ETag), true, nil
}

// s3DeleteGo is S3DeleteObject without the script.
func s3DeleteGo(name string, location *conf.LocationConfig) error {
	c, err := s3GoClient(location)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), s3DeleteTimeout)
	defer cancel()
	if err = c.Delete(ctx, name); err != nil {
		return s3GoErr(ctx, s3DeleteTimeout, err)
	}
	return nil
}
