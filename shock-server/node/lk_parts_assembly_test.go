package node

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// lkWriteParts writes the parts of id (1..n) into its parts directory.
func lkWriteParts(t *testing.T, id string, parts ...[]byte) {
	t.Helper()
	dir := filepath.Join(getPath(id), "parts")
	mustOK(t, os.MkdirAll(dir, 0700))
	for i, p := range parts {
		mustOK(t, os.WriteFile(filepath.Join(dir, string(rune('1'+i))), p, 0600))
	}
}

// lkOpenFiles counts the open file descriptors of the process (Linux only).
func lkOpenFiles(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	mustOK(t, err)
	return len(entries)
}

// lkAssemble runs SetFileFromParts and reports whether it returned in time.
func lkAssemble(id string, compress string, numParts int) bool {
	done := make(chan struct{})
	go func() {
		SetFileFromParts(id, compress, numParts, false)
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(10 * time.Second):
		return false
	}
}

// TestSetFileFromPartsUndecodablePart checks that assembling a parts node
// whose first part is not valid compressed data, and larger than one read of
// the decompressor, returns: the error is recorded on the file lock (which is
// kept), no data file is left, the parts are kept and no file stays open.
func TestSetFileFromPartsUndecodablePart(t *testing.T) {
	useLogger()
	padding := make([]byte, 256<<10)
	for _, c := range []struct {
		compress string
		head     []byte
	}{
		// gzip header, then a deflate block of the reserved type 3
		{"gzip", []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff, 0x07}},
		// bzip2 stream header, then no block magic
		{"bzip2", []byte("BZh9")},
	} {
		t.Run(c.compress, func(t *testing.T) {
			id := uid("lk-parts-undecodable-" + c.compress)
			t.Cleanup(func() { os.RemoveAll(getPath(id)) })
			lkWriteParts(t, id, append(append([]byte{}, c.head...), padding...), []byte("second part"))
			locker.FileLockMgr.Add(id)
			t.Cleanup(func() { locker.FileLockMgr.Remove(id) })

			fds := 0
			if runtime.GOOS == "linux" {
				fds = lkOpenFiles(t)
			}
			if !lkAssemble(id, c.compress, 2) {
				t.Fatal("SetFileFromParts did not return after the part failed to decompress")
			}

			info := locker.FileLockMgr.Get(id)
			if assert.NotNil(t, info, "the file lock is kept") {
				assert.NotEmpty(t, info.Error, "the error is recorded on the file lock")
			}
			_, err := os.Stat(filepath.Join(getPath(id), id+".data"))
			assert.True(t, os.IsNotExist(err), "no data file is left")
			for _, p := range []string{"1", "2"} {
				_, err := os.Stat(filepath.Join(getPath(id), "parts", p))
				assert.NoError(t, err, "part %s is kept", p)
			}
			if runtime.GOOS == "linux" {
				assert.LessOrEqual(t, lkOpenFiles(t), fds, "no file stays open")
			}
		})
	}
}

// TestSetFileFromPartsGzipAcrossParts checks that a gzip stream split over
// two parts is still assembled into the uncompressed data.
func TestSetFileFromPartsGzipAcrossParts(t *testing.T) {
	useLogger()
	id := uid("lk-parts-gzip-ok")
	s, _ := useMemStore(t, id)
	s.nodes[id].File.Checksum = map[string]string{}
	want := bytes.Repeat([]byte("assembled data line\n"), 20000)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err := zw.Write(want)
	mustOK(t, err)
	mustOK(t, zw.Close())
	half := gz.Len() / 2
	lkWriteParts(t, id, gz.Bytes()[:half], gz.Bytes()[half:])
	locker.FileLockMgr.Add(id)
	t.Cleanup(func() { locker.FileLockMgr.Remove(id) })

	if !lkAssemble(id, "gzip", 2) {
		t.Fatal("SetFileFromParts did not return")
	}
	assert.Nil(t, locker.FileLockMgr.Get(id), "parts closed without error")
	got, err := os.ReadFile(filepath.Join(getPath(id), id+".data"))
	mustOK(t, err)
	assert.True(t, bytes.Equal(want, got), "data file holds the uncompressed data")
	n, err := s.Load(id)
	mustOK(t, err)
	assert.Equal(t, int64(len(want)), n.File.Size)
}

// lkPartsGoroutines counts the goroutines started by SetFileFromParts that
// are still running.
func lkPartsGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, g := range bytes.Split(buf, []byte("\n\n")) {
		if bytes.Contains(g, []byte("node.SetFileFromParts.func")) {
			count++
		}
	}
	return count
}

// TestSetFileFromPartsShortCompressedPart checks that assembling a gzip or
// bzip2 parts node whose single part is empty or too short for the stream
// header returns with the error recorded on the file lock and leaves no
// goroutine running. Each case runs several times, since the goroutine may
// finish before the setup error is seen.
func TestSetFileFromPartsShortCompressedPart(t *testing.T) {
	useLogger()
	for _, compress := range []string{"gzip", "bzip2"} {
		for _, part := range [][]byte{{}, {0x1f, 0x8b, 8}} {
			t.Run(fmt.Sprintf("%s-%d-bytes", compress, len(part)), func(t *testing.T) {
				id := uid(fmt.Sprintf("lk-parts-short-%s-%d", compress, len(part)))
				t.Cleanup(func() { os.RemoveAll(getPath(id)) })
				lkWriteParts(t, id, part)
				locker.FileLockMgr.Add(id)
				t.Cleanup(func() { locker.FileLockMgr.Remove(id) })

				before := lkPartsGoroutines()
				for i := 0; i < 20; i++ {
					if !lkAssemble(id, compress, 1) {
						t.Fatal("SetFileFromParts did not return")
					}
				}
				deadline := time.Now().Add(2 * time.Second)
				for lkPartsGoroutines() > before && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				assert.Equal(t, before, lkPartsGoroutines(), "no goroutine of SetFileFromParts left")
				if info := locker.FileLockMgr.Get(id); assert.NotNil(t, info, "the file lock is kept") {
					assert.NotEmpty(t, info.Error, "the error is recorded on the file lock")
				}
			})
		}
	}
}
