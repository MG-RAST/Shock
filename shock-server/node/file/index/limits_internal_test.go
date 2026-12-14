package index

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// limStuckReader is a seq.Reader whose SeekChunk returns a chunk of length 0
// without an error stuck times, then io.EOF.
type limStuckReader struct {
	stuck int
	calls int
}

func (r *limStuckReader) Read() (*seq.Seq, error)     { return nil, io.EOF }
func (r *limStuckReader) GetReadOffset() (int, error) { return 0, io.EOF }
func (r *limStuckReader) SeekChunk(int64, bool) (int64, error) {
	r.calls++
	if r.calls > r.stuck {
		return 0, io.EOF
	}
	return 0, nil
}

// TestChunkRecordNoProgress checks that a chunkrecord build fails when a chunk
// does not advance the position before the end of the file, and that it
// leaves neither the temporary nor the final index file behind.
func TestChunkRecordNoProgress(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "temp"), 0700); err != nil {
		t.Fatal(err)
	}
	old := conf.PATH_DATA
	conf.PATH_DATA = dir
	t.Cleanup(func() { conf.PATH_DATA = old })

	r := &limStuckReader{stuck: 3}
	i := &chunkRecord{r: r, t: "basic", Index: New(), size: 100}
	out := filepath.Join(dir, "chunkrecord.idx")
	_, _, err := i.Create(out)
	if err == nil {
		t.Fatal("want an error for a chunk without progress")
	}
	if r.calls != 1 {
		t.Errorf("SeekChunk called %d times, want 1", r.calls)
	}
	if _, serr := os.Stat(out); !os.IsNotExist(serr) {
		t.Errorf("index file %s exists after the failed build", out)
	}
	if des, _ := os.ReadDir(filepath.Join(dir, "temp")); len(des) != 0 {
		t.Errorf("temporary files left: %v", des)
	}
}
