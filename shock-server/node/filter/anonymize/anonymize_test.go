package anonymize_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/filter/anonymize"
	"github.com/MG-RAST/Shock/shock-server/test/util"
	"github.com/stretchr/testify/assert"
)

// fastq returns n fastq records with the IDs read<i> and what the filter
// makes of them.
func fastq(n int) (in, want []byte) {
	var a, b bytes.Buffer
	for i := 1; i <= n; i++ {
		seq := "ACGTACGT" + bases(i)
		qual := strings.Repeat("I", len(seq))
		fmt.Fprintf(&a, "@read%d some description\n%s\n+\n%s\n", i, seq, qual)
		fmt.Fprintf(&b, "@%d\n%s\n+\n%s\n", i, seq, qual)
	}
	return a.Bytes(), b.Bytes()
}

func fasta(n int) (in, want []byte) {
	var a, b bytes.Buffer
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&a, ">contig%d some description\nACGTACGT\n%s\n", i, bases(i))
		fmt.Fprintf(&b, ">%d\nACGTACGT%s\n", i, bases(i))
	}
	return a.Bytes(), b.Bytes()
}

// bases spells i with the letters ACGT, so that every record differs.
func bases(i int) string {
	b := make([]byte, 8)
	for k := range b {
		b[k] = "ACGT"[i%4]
		i /= 4
	}
	return string(b)
}

func readAll(t *testing.T, name string, in []byte) ([]byte, error) {
	t.Helper()
	return io.ReadAll(anonymize.NewReader(util.NewInMemoryFile(name, in)))
}

// TestReadFastq pins the whole output: every record, in order, with its
// record number as ID.
func TestReadFastq(t *testing.T) {
	in, want := fastq(3)
	out, err := readAll(t, "reads.fastq", in)
	assert.NoError(t, err)
	assert.Equal(t, string(want), string(out))
}

// TestReadFasta: multi-line sequences come out on one line, and the last
// record, which the fasta reader returns together with io.EOF, is not lost.
func TestReadFasta(t *testing.T) {
	in, want := fasta(3)
	out, err := readAll(t, "contigs.fasta", in)
	assert.NoError(t, err)
	assert.Equal(t, string(want), string(out))
}

// The file name must not matter.
func TestReadIgnoresFileName(t *testing.T) {
	in, want := fastq(5)
	for _, name := range []string{"large.fastq", "x.data", ""} {
		out, err := readAll(t, name, in)
		assert.NoError(t, err, name)
		assert.Equal(t, string(want), string(out), name)
	}
}

// TestReadSmallBuffers reads through buffers smaller than a record: the
// pieces must add up to the same bytes, and no call may return more than the
// buffer holds.
func TestReadSmallBuffers(t *testing.T) {
	in, want := fastq(100)
	for _, size := range []int{1, 7, 30, 50, 4096} {
		r := anonymize.NewReader(util.NewInMemoryFile("reads.fastq", in))
		buf := make([]byte, size)
		var got bytes.Buffer
		for {
			n, err := r.Read(buf)
			if n > size {
				t.Fatalf("buffer of %d bytes: Read returned %d", size, n)
			}
			got.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("buffer of %d bytes: %v", size, err)
			}
			if n == 0 {
				t.Fatalf("buffer of %d bytes: Read returned 0, nil", size)
			}
		}
		assert.Equal(t, string(want), got.String(), "buffer of %d bytes", size)
	}
}

// A buffer with room for several records gets several records in one call.
func TestReadFillsBuffer(t *testing.T) {
	in, want := fastq(100)
	r := anonymize.NewReader(util.NewInMemoryFile("reads.fastq", in))
	buf := make([]byte, 1000)
	n, err := r.Read(buf)
	assert.NoError(t, err)
	assert.Equal(t, 1000, n)
	assert.Equal(t, string(want[:1000]), string(buf[:n]))
}

func TestReadZeroLengthBuffer(t *testing.T) {
	in, want := fastq(2)
	r := anonymize.NewReader(util.NewInMemoryFile("reads.fastq", in))
	n, err := r.Read(nil)
	assert.Equal(t, 0, n)
	assert.NoError(t, err)
	out, err := io.ReadAll(r)
	assert.NoError(t, err)
	assert.Equal(t, string(want), string(out))
}

func TestEmptyData(t *testing.T) {
	out, err := readAll(t, "empty.fastq", []byte{})
	assert.NoError(t, err)
	assert.Empty(t, out)
}

func TestInvalidData(t *testing.T) {
	out, err := readAll(t, "invalid.txt", []byte("This is not a valid sequence file, and it is long enough to be sure"))
	assert.Error(t, err)
	assert.Empty(t, out)
}

// A broken record ends the stream with an error, after the records before it.
func TestTruncatedFastq(t *testing.T) {
	in, want := fastq(3)
	in = append(in, []byte("@read4\nACGT\n")...)
	out, err := readAll(t, "reads.fastq", in)
	assert.Error(t, err)
	assert.NotEqual(t, io.EOF, err)
	assert.Equal(t, string(want), string(out))
}

func TestClose(t *testing.T) {
	in, _ := fastq(1)
	f := util.NewInMemoryFile("reads.fastq", in)
	r := anonymize.NewReader(f)
	assert.NoError(t, r.(io.Closer).Close())
	_, err := f.Read(make([]byte, 1))
	assert.Error(t, err, "the underlying file is closed")
}
