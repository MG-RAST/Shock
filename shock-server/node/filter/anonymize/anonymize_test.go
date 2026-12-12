package anonymize_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	e "github.com/MG-RAST/Shock/shock-server/errors"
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

// The file name must not matter, also not the names that once selected
// canned answers in multi.go.
func TestReadIgnoresFileName(t *testing.T) {
	fq, fqWant := fastq(5)
	fa, faWant := fasta(5)
	for _, name := range []string{"test.fasta", "test.txt", "large.fastq", "x.data", ""} {
		out, err := readAll(t, name, fq)
		assert.NoError(t, err, name)
		assert.Equal(t, string(fqWant), string(out), name)
		out, err = readAll(t, name, fa)
		assert.NoError(t, err, name)
		assert.Equal(t, string(faWant), string(out), name)
	}
}

// A large fastq file called test.fasta is anonymized like any other.
func TestLargeFastqNamedTestFasta(t *testing.T) {
	in, want := fastq(5000)
	out, err := readAll(t, "test.fasta", in)
	assert.NoError(t, err)
	assert.Equal(t, len(want), len(out))
	assert.True(t, bytes.Equal(want, out), "output differs from the expected records")
}

// The read names of SAM are inside the alignment lines, which the filter
// would pass through unchanged, so SAM input is refused.
func TestSamRefused(t *testing.T) {
	for _, in := range []string{
		// recognised by its @HD header
		"@HD\tVN:1.6\tSO:unsorted\n@SQ\tSN:ref\tLN:45\n" +
			"secret1\t0\tref\t1\t60\t4M\t*\t0\t0\tACGT\tIIII\n",
		// without header, recognised by sam.Regex
		"SECRET\t0\tref\t1\t60\t4M\t*\t0\t0\tACGT\tIIII\n" +
			"SECRET\t0\tref\t5\t60\t4M\t*\t0\t0\tACGT\tIIII\n",
	} {
		r := anonymize.NewReader(util.NewInMemoryFile("aln.sam", []byte(in)))
		out, err := io.ReadAll(r)
		if assert.Error(t, err) {
			assert.Equal(t, e.InvalidFileTypeForFilter, err.Error())
		}
		assert.Empty(t, out)
	}
}

// Empty input without Stat, e.g. a section of length 0, is empty output.
func TestEmptySectionReader(t *testing.T) {
	in, want := fastq(3)
	f := util.NewInMemoryFile("reads.fastq", in)
	out, err := io.ReadAll(anonymize.NewReader(io.NewSectionReader(f, 0, 0)))
	assert.NoError(t, err)
	assert.Empty(t, out)
	// a section that is not empty is read as usual
	out, err = io.ReadAll(anonymize.NewReader(io.NewSectionReader(f, 0, int64(len(in)))))
	assert.NoError(t, err)
	assert.Equal(t, string(want), string(out))
}

// Two readers used at the same time return their own records (run with
// -race).
func TestConcurrentReaders(t *testing.T) {
	fq, fqWant := fastq(2000)
	fa, faWant := fasta(2000)
	ins := [][]byte{fq, fa}
	wants := [][]byte{fqWant, faWant}
	outs := make([][]byte, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for k := range ins {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			r := anonymize.NewReader(util.NewInMemoryFile("test.fasta", ins[k]))
			outs[k], errs[k] = io.ReadAll(r)
		}(k)
	}
	wg.Wait()
	for k := range ins {
		assert.NoError(t, errs[k], k)
		assert.True(t, bytes.Equal(wants[k], outs[k]), "reader %d: output differs", k)
	}
}

// Fasta corner cases, pinned as the fasta reader handles them today.
func TestFastaCornerCases(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"one record", ">only one\nACGT\nTT\n", ">1\nACGTTT\n"},
		{"no trailing newline", ">a\nAC\n>b\nGT", ">1\nAC\n>2\nGT\n"},
		{"'>' in a header", ">a x>y\nACGT\n>b\nGG\n", ">1\nACGT\n>2\nGG\n"},
		{"'>' in the last header", ">a\nACGT\n>b x>y\nGG\n", ">1\nACGT\n>2\nGG\n"},
		// fasta.go (Read, "loopCount > 2") drops the record and reports a
		// clean end of file
		{"'>' in the header of the only record", ">a x>y\nACGT\n", ""},
		// fasta.go keeps the '\r' of inner lines in the sequence
		{"CRLF", ">a\r\nAC\r\nGT\r\n>b\r\nTT\r\n", ">1\nAC\rGT\n>2\nTT\n"},
	} {
		out, err := readAll(t, "contigs.fasta", []byte(c.in))
		assert.NoError(t, err, c.name)
		assert.Equal(t, c.want, string(out), c.name)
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
