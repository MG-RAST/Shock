// Package s3store is an S3 client that runs inside the server: upload,
// download, HEAD, delete, and reads of a byte range of an object.
//
// DRAFT: nothing in the server calls this package yet. The server still
// transfers S3 objects with the boto3 scripts in shock-server/plug-ins.
//
// It is written for S3-compatible stores as well as AWS: requests use the
// endpoint and path-style addressing given in Config, and they carry no
// checksum trailers (some stores refuse them), so the caller confirms an
// upload by the size and ETag that Upload returns.
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

var (
	// ErrNotFound: the store answered that there is no such object.
	ErrNotFound = errors.New("no such object")
	// ErrChanged: the object no longer has the ETag the caller expects.
	ErrChanged = errors.New("object has another ETag")
)

// MaxParts is the most parts S3 allows in one multipart upload.
const MaxParts = 10000

// DefaultReadAhead is the read-ahead of an Object without one of its own.
const DefaultReadAhead = 8 << 20

// Config describes one bucket of one store.
type Config struct {
	Endpoint  string // e.g. https://s3.example.org:18082; empty means AWS
	Region    string // empty means us-east-1
	Bucket    string
	AccessKey string
	SecretKey string
	// VirtualHostStyle addresses the bucket as a host name (bucket.endpoint).
	// The default is path style (endpoint/bucket), which S3-compatible
	// stores expect.
	VirtualHostStyle bool
	// PartConcurrency is the number of parts of a multipart upload sent at
	// the same time; values < 1 mean 4.
	PartConcurrency int
	// HTTPClient replaces the client of the SDK if not nil.
	HTTPClient *http.Client
}

// Info is what the store reports about an object.
type Info struct {
	Size int64
	ETag string // without the quotes; "<md5>" or "<md5 of the part md5s>-<parts>"
}

// Client talks to one bucket.
type Client struct {
	api    *s3.Client
	bucket string
	conc   int
}

// New returns a client for cfg. It sends no request.
func New(cfg Config) (*Client, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3store: no bucket")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("s3store: no access key or secret key")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := s3.Options{
		Region:       region,
		UsePathStyle: !cfg.VirtualHostStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		// no checksum trailers on uploads and no checksum mode on downloads
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if cfg.Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	if cfg.HTTPClient != nil {
		opts.HTTPClient = cfg.HTTPClient
	}
	conc := cfg.PartConcurrency
	if conc < 1 {
		conc = 4
	}
	return &Client{api: s3.New(opts), bucket: cfg.Bucket, conc: conc}, nil
}

// wrap names the failed operation and maps the answers "not found" (404) and
// "precondition failed" (412) to ErrNotFound and ErrChanged.
func wrap(op string, key string, err error) error {
	if err == nil {
		return nil
	}
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotFound:
			return fmt.Errorf("s3 %s %s: %w", op, key, ErrNotFound)
		case http.StatusPreconditionFailed:
			return fmt.Errorf("s3 %s %s: %w", op, key, ErrChanged)
		}
	}
	return fmt.Errorf("s3 %s %s: %w", op, key, err)
}

func etag(s *string) string {
	return strings.Trim(aws.ToString(s), `"`)
}

// Head returns size and ETag of the object key.
func (c *Client) Head(ctx context.Context, key string) (Info, error) {
	out, err := c.api.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		return Info{}, wrap("head", key, err)
	}
	return Info{Size: aws.ToInt64(out.ContentLength), ETag: etag(out.ETag)}, nil
}

// Delete deletes the object key. A store answers a delete of an object that
// does not exist like any other, so that is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	_, err := c.api.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: &key})
	return wrap("delete", key, err)
}

// Upload stores the first size bytes of r as the object key and returns what
// the store then reports about it (a HEAD request). An object of fewer than
// threshold bytes goes up in one request; any other in parts of partSize
// bytes (the last one shorter), so that its ETag is the one the caller can
// compute from the content with the same two numbers. A multipart upload
// that fails is aborted, so that the store keeps none of its parts.
func (c *Client) Upload(ctx context.Context, key string, r io.ReaderAt, size int64, threshold int64, partSize int64) (Info, error) {
	if size < 0 {
		return Info{}, fmt.Errorf("s3 upload %s: size %d", key, size)
	}
	if size == 0 || size < threshold {
		_, err := c.api.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &c.bucket, Key: &key,
			Body: io.NewSectionReader(r, 0, size), ContentLength: aws.Int64(size),
		})
		if err != nil {
			return Info{}, wrap("upload", key, err)
		}
		return c.Head(ctx, key)
	}
	if partSize < 1 || (size+partSize-1)/partSize > MaxParts {
		return Info{}, fmt.Errorf("s3 upload %s: %d bytes in parts of %d bytes is not possible (at most %d parts)", key, size, partSize, MaxParts)
	}
	created, err := c.api.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		return Info{}, wrap("upload", key, err)
	}
	parts, err := c.uploadParts(ctx, key, created.UploadId, r, size, partSize)
	if err == nil {
		_, err = c.api.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: &c.bucket, Key: &key, UploadId: created.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
	}
	if err != nil {
		// not with ctx: it may be the reason of the failure
		_, aerr := c.api.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{Bucket: &c.bucket, Key: &key, UploadId: created.UploadId})
		if aerr != nil {
			return Info{}, fmt.Errorf("%w (and the multipart upload could not be aborted: %v)", wrap("upload", key, err), aerr)
		}
		return Info{}, wrap("upload", key, err)
	}
	return c.Head(ctx, key)
}

// uploadParts sends all parts, c.conc at a time, and returns them in order.
// The first error stops the parts not yet started.
func (c *Client) uploadParts(ctx context.Context, key string, uploadID *string, r io.ReaderAt, size int64, partSize int64) ([]types.CompletedPart, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	count := int((size + partSize - 1) / partSize)
	parts := make([]types.CompletedPart, count)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	sem := make(chan struct{}, c.conc)
	for i := 0; i < count; i++ {
		sem <- struct{}{}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			off := int64(i) * partSize
			n := min(partSize, size-off)
			out, err := c.api.UploadPart(ctx, &s3.UploadPartInput{
				Bucket: &c.bucket, Key: &key, UploadId: uploadID,
				PartNumber: aws.Int32(int32(i + 1)),
				Body:       io.NewSectionReader(r, off, n), ContentLength: aws.Int64(n),
			})
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("part %d: %w", i+1, err)
				}
				mu.Unlock()
				cancel()
				return
			}
			parts[i] = types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(int32(i + 1))}
		}(i)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parts, nil
}

// Download writes the whole object key to w and returns its size and ETag.
// It is an error if the store sends fewer bytes than it announced.
func (c *Client) Download(ctx context.Context, key string, w io.Writer) (Info, error) {
	out, err := c.api.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		return Info{}, wrap("download", key, err)
	}
	defer out.Body.Close()
	info := Info{Size: aws.ToInt64(out.ContentLength), ETag: etag(out.ETag)}
	n, err := io.Copy(w, out.Body)
	if err != nil {
		return Info{}, wrap("download", key, err)
	}
	if n != info.Size {
		return Info{}, fmt.Errorf("s3 download %s: got %d of %d bytes", key, n, info.Size)
	}
	return info, nil
}

// OpenRange returns the length bytes of the object key that start at offset
// off, as one streamed request. With an ETag the request fails with
// ErrChanged if the object has another one. The caller closes the reader.
func (c *Client) OpenRange(ctx context.Context, key string, off int64, length int64, ifETag string) (io.ReadCloser, error) {
	if off < 0 || length < 1 {
		return nil, fmt.Errorf("s3 read %s: range of %d bytes at offset %d", key, length, off)
	}
	in := &s3.GetObjectInput{Bucket: &c.bucket, Key: &key, Range: aws.String(fmt.Sprintf("bytes=%d-%d", off, off+length-1))}
	if ifETag != "" {
		in.IfMatch = aws.String(`"` + ifETag + `"`)
	}
	out, err := c.api.GetObject(ctx, in)
	if err != nil {
		return nil, wrap("read", key, err)
	}
	return out.Body, nil
}

// Object is an io.ReaderAt on one object, for reads of parts of it (the
// records of an index, an HTTP range). Reads are served from one buffer
// that holds the bytes last fetched: a read outside of it fetches at least
// ReadAhead bytes, so that reads which follow each other in the file cost
// one request per ReadAhead bytes and not one each. It is safe for use by
// several goroutines, which then share the buffer and wait for each other.
type Object struct {
	// ReadAhead is the least number of bytes one request fetches (fewer at
	// the end of the object); values < 1 mean DefaultReadAhead.
	ReadAhead int64

	c    *Client
	ctx  context.Context
	key  string
	size int64
	etag string

	mu     sync.Mutex
	buf    []byte
	bufOff int64
}

// Object returns a reader on the object key of size bytes. Every request it
// sends uses ctx, and with an ETag fails with ErrChanged once the object has
// another one, so that a read never mixes two versions of an object. It
// sends no request by itself: size and ETag come from the caller (the node
// record) or from Head.
func (c *Client) Object(ctx context.Context, key string, size int64, ifETag string) *Object {
	return &Object{c: c, ctx: ctx, key: key, size: size, etag: ifETag}
}

// Size returns the size the Object was made with.
func (o *Object) Size() int64 { return o.size }

// ReadAt implements io.ReaderAt.
func (o *Object) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("s3 read %s: offset %d", o.key, off)
	}
	if off >= o.size {
		return 0, io.EOF
	}
	want := int(min(int64(len(p)), o.size-off))
	if want == 0 {
		return 0, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !(off >= o.bufOff && off+int64(want) <= o.bufOff+int64(len(o.buf))) {
		ahead := o.ReadAhead
		if ahead < 1 {
			ahead = DefaultReadAhead
		}
		if int64(want) >= ahead {
			// larger than the buffer would be: straight into p
			if err := o.fetch(p[:want], off); err != nil {
				return 0, err
			}
			return want, eofIfShort(want, len(p))
		}
		n := min(ahead, o.size-off)
		if int64(cap(o.buf)) < n {
			o.buf = make([]byte, n)
		}
		o.buf = o.buf[:n]
		if err := o.fetch(o.buf, off); err != nil {
			o.buf = o.buf[:0]
			return 0, err
		}
		o.bufOff = off
	}
	copy(p[:want], o.buf[off-o.bufOff:])
	return want, eofIfShort(want, len(p))
}

// eofIfShort: a ReaderAt that returns fewer bytes than asked for must say why.
func eofIfShort(n int, asked int) error {
	if n < asked {
		return io.EOF
	}
	return nil
}

// fetch fills b with the bytes of the object that start at off.
func (o *Object) fetch(b []byte, off int64) error {
	body, err := o.c.OpenRange(o.ctx, o.key, off, int64(len(b)), o.etag)
	if err != nil {
		return err
	}
	defer body.Close()
	if _, err := io.ReadFull(body, b); err != nil {
		return fmt.Errorf("s3 read %s: %d bytes at offset %d: %w", o.key, len(b), off, err)
	}
	return nil
}
