package node

// A plain download of a data file that is being fetched from S3 reads the
// file while it is written, so the first byte does not wait for the last
// (FileStream). The fetch itself is S3Download as before: it does not depend
// on any reader, and FMOpen callers wait for it to end.

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/s3store"
)

// s3Fetch is one running S3Download with s3_go_client. All methods accept a
// nil receiver (no fetch to follow).
type s3Fetch struct {
	uuid string
	size int64  // of the node
	md5  string // of the node
	etag string // of the object as recorded at the release, "" if none
	f    *os.File

	mu       sync.Mutex
	written  int64         // bytes of the current try in the file
	asStored int           // the store announced the recorded object: 0 not yet, 1 yes, -1 no
	done     bool          // the fetch ended; err says how
	err      error         //
	refs     int           // readers using f
	wake     chan struct{} // closed and replaced at every change
}

var s3Fetches = struct {
	sync.Mutex
	m map[string]*s3Fetch
}{m: map[string]*s3Fetch{}}

// s3FetchStart registers the download of the data file of node n (the data
// owner, id uuid) from location locID into the file tmp. It returns nil,
// nothing to follow, without s3_go_client or if tmp cannot be opened.
func s3FetchStart(uuid string, tmp string, n *Node, locID string) *s3Fetch {
	if !conf.S3_GO_CLIENT {
		return nil
	}
	f, err := os.Open(tmp)
	if err != nil {
		return nil
	}
	ft := &s3Fetch{uuid: uuid, size: n.File.Size, md5: n.File.Checksum["md5"], f: f, wake: make(chan struct{})}
	for _, loc := range n.Locations {
		if loc.ID == locID {
			ft.etag = loc.ETag
		}
	}
	s3Fetches.Lock()
	s3Fetches.m[uuid] = ft
	s3Fetches.Unlock()
	return ft
}

func s3FetchLookup(uuid string) *s3Fetch {
	s3Fetches.Lock()
	defer s3Fetches.Unlock()
	return s3Fetches.m[uuid]
}

// changed wakes the waiting readers; the caller holds mu.
func (ft *s3Fetch) changed() {
	close(ft.wake)
	ft.wake = make(chan struct{})
}

// begin starts a try: the file is about to be truncated.
func (ft *s3Fetch) begin() {
	if ft == nil {
		return
	}
	ft.mu.Lock()
	ft.written, ft.asStored = 0, 0
	ft.changed()
	ft.mu.Unlock()
}

// announced takes what the store says about the object it is about to send.
// Bytes are handed out before the whole file is checked only if that is the
// size of the node and the ETag this server recorded when it released the
// data file.
func (ft *s3Fetch) announced(info s3store.Info) {
	if ft == nil {
		return
	}
	ft.mu.Lock()
	ft.asStored = -1
	if ft.etag != "" && strings.EqualFold(info.ETag, ft.etag) && info.Size == ft.size {
		ft.asStored = 1
	}
	ft.changed()
	ft.mu.Unlock()
}

// Write counts bytes written to the file (it is the last writer of the
// io.MultiWriter of s3DownloadOnce).
func (ft *s3Fetch) Write(p []byte) (int, error) {
	if ft == nil {
		return len(p), nil
	}
	ft.mu.Lock()
	ft.written += int64(len(p))
	ft.changed()
	ft.mu.Unlock()
	return len(p), nil
}

// finish ends the fetch: with nil the file is complete and has the md5 of
// the node. Only the first call counts.
func (ft *s3Fetch) finish(err error) {
	if ft == nil {
		return
	}
	ft.mu.Lock()
	if ft.done {
		ft.mu.Unlock()
		return
	}
	ft.done, ft.err = true, err
	ft.changed()
	if ft.refs == 0 {
		ft.f.Close()
	}
	ft.mu.Unlock()
	s3Fetches.Lock()
	if s3Fetches.m[ft.uuid] == ft {
		delete(s3Fetches.m, ft.uuid)
	}
	s3Fetches.Unlock()
}

func (ft *s3Fetch) release() {
	ft.mu.Lock()
	ft.refs--
	if ft.done && ft.refs == 0 {
		ft.f.Close()
	}
	ft.mu.Unlock()
}

// follow returns a reader of the file being fetched for a download of node
// n, or nil if the fetch cannot be followed (now): it ended, the store has
// not yet announced the object or announced another one than recorded, or
// the node does not describe the same content as the data owner.
func (ft *s3Fetch) follow(ctx context.Context, n *Node) *s3Stream {
	if ft == nil {
		return nil
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.done || ft.asStored != 1 || n.File.Size != ft.size || !strings.EqualFold(n.File.Checksum["md5"], ft.md5) {
		return nil
	}
	ft.refs++
	s := &s3Stream{ft: ft, ctx: ctx, md5: md5.New(), closed: make(chan struct{})}
	if want := n.File.Checksum["sha256"]; want != "" {
		s.sha256, s.wantSHA256 = sha256.New(), want
	}
	return s
}

// errS3StreamClosed is the error of a Read after or during Close.
var errS3StreamClosed = errors.New("stream closed")

// s3Stream reads the data file a fetch is writing, from the start. It hands
// out the last bytes only after the fetch ended well and what it handed out
// (with them) has the checksums of the node; otherwise Read fails, and Err
// reports that after a consumer that hides read errors (request.Streamer).
type s3Stream struct {
	ft         *s3Fetch
	ctx        context.Context
	off        int64
	md5        hash.Hash
	sha256     hash.Hash // nil if the node has no sha256
	wantSHA256 string

	closeOnce sync.Once
	closed    chan struct{}

	mu  sync.Mutex
	err error
}

func (s *s3Stream) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
	return s.err
}

// Err returns the error that ended the stream, nil if it was read to the end
// or is still being read.
func (s *s3Stream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *s3Stream) Read(p []byte) (int, error) {
	if err := s.Err(); err != nil {
		return 0, err
	}
	ft := s.ft
	if s.off >= ft.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		ft.mu.Lock()
		written, asStored, done, ferr, wake := ft.written, ft.asStored, ft.done, ft.err, ft.wake
		ft.mu.Unlock()
		switch {
		case done && ferr != nil:
			return 0, s.fail(fmt.Errorf("download of %s failed: %w", ft.uuid, ferr))
		case done && written != ft.size:
			return 0, s.fail(fmt.Errorf("download of %s has %d bytes, the node has %d", ft.uuid, written, ft.size))
		case !done && asStored < 0:
			return 0, s.fail(fmt.Errorf("download of %s: the store now sends another object than recorded", ft.uuid))
		}
		// the last byte stays back until the fetch has ended well
		limit := ft.size
		if !done {
			limit = min(written, ft.size-1)
			if asStored != 1 {
				limit = 0 // between two tries
			}
		}
		if n := int(min(int64(len(p)), limit-s.off)); n > 0 {
			got, err := ft.f.ReadAt(p[:n], s.off)
			if got > 0 {
				return s.handOut(p[:got])
			}
			if err != nil && err != io.EOF {
				return 0, s.fail(fmt.Errorf("download of %s: reading the file: %w", ft.uuid, err))
			}
			if done {
				return 0, s.fail(fmt.Errorf("download of %s: the file ends at %d of %d bytes", ft.uuid, s.off, ft.size))
			}
			// a new try truncated the file: wait for it
		}
		select {
		case <-wake:
		case <-s.closed:
			return 0, s.fail(errS3StreamClosed)
		case <-s.ctx.Done():
			return 0, s.fail(s.ctx.Err())
		}
	}
}

// handOut returns p to the reader; if it ends the file, only with the
// checksums of the node.
func (s *s3Stream) handOut(p []byte) (int, error) {
	s.md5.Write(p)
	if s.sha256 != nil {
		s.sha256.Write(p)
	}
	if s.off+int64(len(p)) == s.ft.size {
		if got := hex.EncodeToString(s.md5.Sum(nil)); !strings.EqualFold(got, s.ft.md5) {
			return 0, s.fail(fmt.Errorf("download of %s: the bytes sent have md5 %s, the node has %s", s.ft.uuid, got, s.ft.md5))
		}
		if s.sha256 != nil {
			if got := hex.EncodeToString(s.sha256.Sum(nil)); !strings.EqualFold(got, s.wantSHA256) {
				return 0, s.fail(fmt.Errorf("download of %s: the bytes sent have sha256 %s, the node has %s", s.ft.uuid, got, s.wantSHA256))
			}
		}
	}
	s.off += int64(len(p))
	return len(p), nil
}

// ReadAt is there for file.SectionReader; a stream is read from the start.
func (s *s3Stream) ReadAt(p []byte, off int64) (int, error) {
	return 0, errors.New("a download that follows a fetch from S3 has no ReadAt")
}

// Close ends the stream and a Read that is waiting.
func (s *s3Stream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.ft.release()
		cache.Touch(s.ft.uuid)
	})
	return nil
}

// DataReader is what a download reads a data file from.
type DataReader interface {
	file.SectionReader
	io.Closer
}

// StreamErr returns the error that ended reading r, if r is a reader that
// keeps it (a FileStream reader that follows a fetch), else nil. A handler
// asks it after request.Streamer, which does not report an error of its
// source; with an error it has to cut the connection
// (panic(http.ErrAbortHandler)), so that the client does not take the bytes
// sent so far for the whole file.
func StreamErr(r DataReader) error {
	if s, ok := r.(interface{ Err() error }); ok {
		return s.Err()
	}
	return nil
}

// s3StreamPoll is how often FileStream looks for the fetch that s3StreamOpen
// (FMOpen) started; both replaced in tests.
var (
	s3StreamPoll = 10 * time.Millisecond
	s3StreamOpen = FMOpen
)

// FileStream is FileReader for a download of the whole data file from its
// start (no ReadAt). With s3_go_client, if the data file is missing and
// fetched from an S3 location, it returns a reader that follows the fetch
// (s3Stream) as soon as the store has announced the object this server
// recorded at the release; the caller must ask its Err when it has finished
// reading. In every other case it is FileReader: it returns when the file is
// in place. If ctx ends first it returns its error; the fetch goes on.
func (node *Node) FileStream(ctx context.Context) (DataReader, error) {
	if !conf.S3_GO_CLIENT || conf.PATH_CACHE == "" || node.File.Virtual || node.keptFile() || node.Type == "subset" ||
		node.File.Size <= 0 || node.File.Checksum["md5"] == "" {
		return node.FileReader()
	}
	p := node.FilePath()
	uuid := path.Base(strings.TrimSuffix(p, path.Ext(p))) // as FMOpen
	type opened struct {
		f   *os.File
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		f, err := s3StreamOpen(p)
		ch <- opened{f, err}
	}()
	// the file FMOpen returns is not needed once this request is gone
	drop := func() {
		go func() {
			if o := <-ch; o.f != nil {
				o.f.Close()
			}
		}()
	}
	tick := time.NewTicker(s3StreamPoll)
	defer tick.Stop()
	for {
		select {
		case o := <-ch:
			if o.err != nil {
				return nil, o.err
			}
			return o.f, nil
		case <-ctx.Done():
			drop()
			return nil, ctx.Err()
		case <-tick.C:
			if s := s3FetchLookup(uuid).follow(ctx, node); s != nil {
				drop()
				return s, nil
			}
		}
	}
}
