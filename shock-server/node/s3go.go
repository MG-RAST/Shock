package node

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/s3store"
)

// With [Cache] s3_go_client the server talks to S3 locations itself with
// package s3store (HEAD, delete, upload, download); without it the boto3
// scripts do. Both ways report the same outcomes.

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

// An upload through the Go client ends if nothing was read from the file
// for s3UploadStall: a store that stops taking data would hold it up for
// ever. The limit is far above the time the requests without data take (the
// end of a multipart upload, the HEAD after it). Replaced in tests.
var s3UploadStall = 10 * time.Minute

// aliveReaderAt reads from r and tells alive about every read.
type aliveReaderAt struct {
	r     io.ReaderAt
	alive func()
}

func (a aliveReaderAt) ReadAt(p []byte, off int64) (int, error) {
	a.alive()
	return a.r.ReadAt(p, off)
}

// s3UploadGo is one run of boto-s3-upload.py without the script: it uploads
// the size bytes of filepath (or of kept, if not nil) as the object itemkey,
// with the multipart threshold and part size the script is told, and
// returns what the script prints ("<size> <etag>" of the object in the
// store). It is an error if the file does not have size bytes when the
// upload is done. With timeout > 0 the upload ends after timeout with an
// error wrapping errArchiveScriptTimeout.
func s3UploadGo(itemkey string, filepath string, kept *os.File, size int64, location *conf.LocationConfig, timeout time.Duration) ([]byte, error) {
	c, err := s3GoClient(location)
	if err != nil {
		return nil, err
	}
	f := kept
	if f == nil {
		if f, err = os.Open(filepath); err != nil {
			return nil, err
		}
		defer f.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(s3UploadStall, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	info, err := c.Upload(ctx, itemkey, aliveReaderAt{f, func() { timer.Reset(s3UploadStall) }}, size, s3MultipartThreshold, s3PartSize(size))
	if err != nil && stalled.Load() {
		return nil, fmt.Errorf("upload of %s: the store took no data for %s", itemkey, s3UploadStall)
	}
	if timeout > 0 && ctx.Err() != nil {
		return nil, fmt.Errorf("upload of %s: %w (%s)", itemkey, errArchiveScriptTimeout, timeout)
	}
	if err != nil {
		// only the text: an error of the store is never the data file's
		// fs.ErrNotExist
		return nil, errors.New(s3GoErrText(err))
	}
	// a file that grew meanwhile went up only in part
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if fi.Size() != size {
		return nil, fmt.Errorf("upload of %s: the file has %d bytes now, %d were uploaded", itemkey, fi.Size(), size)
	}
	if info.Size != size {
		return nil, fmt.Errorf("size mismatch: local=%d, remote=%d", size, info.Size)
	}
	if info.ETag == "" {
		return []byte(fmt.Sprintf("%d\n", info.Size)), nil
	}
	return []byte(fmt.Sprintf("%d %s\n", info.Size, info.ETag)), nil
}

// A download through the Go client is tried s3DownloadTries times from the
// start, s3DownloadRetryWait apart, and one try ends if no byte arrived for
// s3DownloadStall (the scripts leave this to boto3). Replaced in tests.
var (
	s3DownloadTries     = 3
	s3DownloadRetryWait = 2 * time.Second
	s3DownloadStall     = 5 * time.Minute
)

// errS3LocalFile marks a download that failed at the local file (cannot
// open it, cannot write: disk full): trying again does not help.
var errS3LocalFile = errors.New("local file")

// stallWriter writes to w, tells alive about every write and keeps the
// first error of w.
type stallWriter struct {
	w     io.Writer
	alive func()
	err   error
}

func (s *stallWriter) Write(p []byte) (int, error) {
	s.alive()
	n, err := s.w.Write(p)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

// s3DownloadOnce downloads the object name into the existing file path,
// replacing its content, and returns the md5 (hex) of what it wrote. An
// error of the file wraps errS3LocalFile.
func s3DownloadOnce(ctx context.Context, c *s3store.Client, name string, path string, fetch *s3Fetch) (md5sum string, err error) {
	fetch.begin() // before the file is truncated
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errS3LocalFile, err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(s3DownloadStall, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	h := md5.New()
	w := &stallWriter{w: f, alive: func() { timer.Reset(s3DownloadStall) }}
	_, err = c.DownloadAnnounced(ctx, name, io.MultiWriter(w, h, fetch), fetch.announced)
	if err != nil {
		if w.err != nil {
			return "", fmt.Errorf("%w: %w", errS3LocalFile, w.err)
		}
		if stalled.Load() {
			return "", fmt.Errorf("download of %s: no data for %s", name, s3DownloadStall)
		}
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", fmt.Errorf("%w: %w", errS3LocalFile, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// s3DownloadGo is s3DownloadObject without the script. fetch (may be nil) is
// told how far the file is written, for readers that follow it (s3stream.go).
func s3DownloadGo(name string, path string, location *conf.LocationConfig, timeout time.Duration, fetch *s3Fetch) (md5sum string, err error) {
	c, err := s3GoClient(location)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.Background(), context.CancelFunc(func() {})
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	for try := 1; ; try++ {
		if md5sum, err = s3DownloadOnce(ctx, c, name, path, fetch); err == nil {
			return md5sum, nil
		}
		if timeout > 0 && ctx.Err() != nil {
			return "", fmt.Errorf("download of %s not finished within %s", name, timeout)
		}
		// an answer of the store about this object does not change, nor
		// does a full disk
		if try >= s3DownloadTries || errors.Is(err, s3store.ErrNotFound) || errors.Is(err, s3store.ErrRefused) || errors.Is(err, errS3LocalFile) {
			return "", errors.New(s3GoErrText(err))
		}
		logger.Infof("(S3Download) download of %s failed, trying again: %s", name, s3GoErrText(err))
		select {
		case <-time.After(s3DownloadRetryWait):
		case <-ctx.Done():
		}
	}
}
