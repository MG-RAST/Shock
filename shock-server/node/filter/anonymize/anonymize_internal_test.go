package anonymize

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// stub is a seq.ReadFormater with scripted answers.
type stub struct {
	reads     int
	formatErr error
	onRead    func()
}

func (s *stub) Read() (*seq.Seq, error) {
	if s.onRead != nil {
		s.onRead()
	}
	s.reads++
	if s.reads > 2 {
		return nil, io.EOF
	}
	return seq.New([]byte("secret"), []byte("ACGT"), nil), nil
}

func (s *stub) Format(q *seq.Seq, w io.Writer) (int, error) {
	if s.formatErr != nil {
		return 0, s.formatErr
	}
	return w.Write([]byte(">" + string(q.ID) + "\n" + string(q.Seq) + "\n"))
}

// An error of Format is returned, not dropped.
func TestFormatError(t *testing.T) {
	boom := errors.New("boom")
	r := &Reader{r: &stub{formatErr: boom}, counter: 1}
	out, err := io.ReadAll(r)
	if err != boom {
		t.Fatalf("got error %v, want %v", err, boom)
	}
	if len(out) != 0 {
		t.Fatalf("got output %q with a failing Format", out)
	}
}

// The underlying reader is called by the goroutine that calls Read, so
// nothing can be left running that touches the reader's state later.
func TestReadIsSynchronous(t *testing.T) {
	s := &stub{}
	s.onRead = func() {
		stack := make([]byte, 16384)
		stack = stack[:runtime.Stack(stack, false)]
		// the goroutine of a test starts in testing.tRunner
		if !bytes.Contains(stack, []byte("testing.tRunner")) {
			t.Error("underlying Read called from another goroutine")
		}
	}
	r := &Reader{r: s, counter: 1}
	out, err := io.ReadAll(r)
	if err != nil || string(out) != ">1\nACGT\n>2\nACGT\n" {
		t.Fatalf("got %q, %v", out, err)
	}
}
