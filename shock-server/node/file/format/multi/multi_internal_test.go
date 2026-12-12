package multi

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// callerStub is a seq.ReadRewinder that records whether it was called by
// the goroutine of the test.
type callerStub struct {
	t *testing.T
}

func (s *callerStub) check(what string) {
	stack := make([]byte, 16384)
	stack = stack[:runtime.Stack(stack, false)]
	// the goroutine of a test starts in testing.tRunner
	if !bytes.Contains(stack, []byte("testing.tRunner")) {
		s.t.Errorf("%s called from another goroutine", what)
	}
}

func (s *callerStub) Read() (*seq.Seq, error) {
	s.check("Read")
	return seq.New([]byte("id"), []byte("ACGT"), nil), nil
}

func (s *callerStub) GetReadOffset() (int, error) {
	s.check("GetReadOffset")
	return 7, nil
}

func (s *callerStub) SeekChunk(int64, bool) (int64, error) {
	s.check("SeekChunk")
	return 9, nil
}

func (s *callerStub) Rewind() error { return nil }

// Read, GetReadOffset and SeekChunk call the format reader directly, so
// nothing is left running when they return.
func TestCallsAreSynchronous(t *testing.T) {
	r := &Reader{r: &callerStub{t: t}, format: "fasta"}
	s, err := r.Read()
	if err != nil || string(s.ID) != "id" {
		t.Fatalf("Read: %v, %v", s, err)
	}
	if n, err := r.GetReadOffset(); n != 7 || err != nil {
		t.Fatalf("GetReadOffset: %d, %v", n, err)
	}
	if n, err := r.SeekChunk(0, true); n != 9 || err != nil {
		t.Fatalf("SeekChunk: %d, %v", n, err)
	}
}
