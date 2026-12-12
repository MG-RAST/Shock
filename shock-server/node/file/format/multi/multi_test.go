package multi_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/multi"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/sam"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
	"github.com/MG-RAST/Shock/shock-server/test/util"
	"github.com/stretchr/testify/assert"
)

const (
	fastaData = ">seq1 first\nACGT\nAC\n>seq2\nTGCA\n"
	fastqData = "@seq1\nACGT\n+\nIIII\n@seq2\nTGCA\n+\nHHHH\n"
	samData   = "@HD\tVN:1.0\tSO:unsorted\n@SQ\tSN:ref\tLN:45\n" +
		"read1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII\n" +
		"read2\t0\tref\t5\t60\t10M\t*\t0\t0\tTTTTAAAACC\tIIIIIIIIII\n"
)

// record is what a Read returned.
type record struct {
	ID, Seq, Qual string
	Err           error
}

// readAll calls Read until it returns an error (at most 100 times).
func readAll(r *multi.Reader) (recs []record) {
	for i := 0; i < 100; i++ {
		s, err := r.Read()
		rec := record{Err: err}
		if s != nil {
			rec.ID, rec.Seq, rec.Qual = string(s.ID), string(s.Seq), string(s.Qual)
		}
		recs = append(recs, rec)
		if err != nil {
			return
		}
	}
	return
}

// offsets calls GetReadOffset until it returns an error (at most 100 times).
func offsets(r *multi.Reader) (ns []int, err error) {
	for i := 0; i < 100; i++ {
		var n int
		n, err = r.GetReadOffset()
		ns = append(ns, n)
		if err != nil {
			return
		}
	}
	return
}

func newReader(name, data string) *multi.Reader {
	return multi.NewReader(util.NewInMemoryFile(name, []byte(data)))
}

// The fasta reader returns the last record together with io.EOF.
func TestDetermineFormatFasta(t *testing.T) {
	r := newReader("reads.fa", fastaData)
	assert.Equal(t, "", r.FileFormat())
	assert.NoError(t, r.DetermineFormat())
	assert.Equal(t, "fasta", r.FileFormat())
	assert.Equal(t, []record{
		{ID: "seq1 first", Seq: "ACGTAC"},
		{ID: "seq2", Seq: "TGCA", Err: io.EOF},
	}, readAll(r))
}

func TestDetermineFormatFastq(t *testing.T) {
	r := newReader("reads.fq", fastqData)
	assert.NoError(t, r.DetermineFormat())
	assert.Equal(t, "fastq", r.FileFormat())
	assert.Equal(t, []record{
		{ID: "seq1", Seq: "ACGT", Qual: "IIII"},
		{ID: "seq2", Seq: "TGCA", Qual: "HHHH"},
		{Err: io.EOF},
	}, readAll(r))
}

// A SAM file that starts with an @HD line is not matched by sam.Regex; it
// is recognised by its header. The record holds the whole alignment line,
// and no empty record comes with io.EOF.
func TestDetermineFormatSam(t *testing.T) {
	assert.False(t, sam.Regex.MatchString(samData), "sam.Regex matches; the @HD fallback is not what is tested")
	r := newReader("aln.sam", samData)
	assert.NoError(t, r.DetermineFormat())
	assert.Equal(t, "sam", r.FileFormat())
	assert.Equal(t, []record{
		{ID: "read1", Seq: "read1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII"},
		{ID: "read2", Seq: "read2\t0\tref\t5\t60\t10M\t*\t0\t0\tTTTTAAAACC\tIIIIIIIIII"},
		{Err: io.EOF},
	}, readAll(r))
}

func TestInvalidFormat(t *testing.T) {
	// below 50 bytes
	err := newReader("x.txt", "This is not a valid sequence format file").DetermineFormat()
	if assert.Error(t, err) {
		assert.Equal(t, "File too small to determine format", err.Error())
	}
	err = newReader("x.txt", strings.Repeat("This is not a valid sequence format file. ", 3)).DetermineFormat()
	if assert.Error(t, err) {
		assert.Equal(t, e.InvalidFileTypeForFilter, err.Error())
	}
}

func TestEmptyFile(t *testing.T) {
	r := newReader("empty.fasta", "")
	err := r.DetermineFormat()
	if assert.Error(t, err) {
		assert.Equal(t, "Empty file or unable to read file content", err.Error())
	}
	s, err := r.Read()
	assert.Nil(t, s)
	assert.Error(t, err)
	assert.Equal(t, "", r.FileFormat())
}

// The lengths of the records, as the record indexer stores them.
func TestGetReadOffset(t *testing.T) {
	ns, err := offsets(newReader("reads.fq", fastqData))
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, []int{18, 18, 0}, ns)
	assert.Equal(t, len(fastqData), 18+18)

	ns, err = offsets(newReader("aln.sam", samData))
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, []int{len(samData) - 49, 49, 0}, ns)
}

// On a file smaller than a chunk, SeekChunk reports the end of the file.
func TestSeekChunk(t *testing.T) {
	n, err := newReader("reads.fq", fastqData).SeekChunk(0, true)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, int64(0), n)

	// fasta.SeekChunk answers 10 for every offset below 100, whatever the
	// file holds (pinned as it is, see fasta.go)
	n, err = newReader("reads.fa", fastaData).SeekChunk(0, true)
	assert.NoError(t, err)
	assert.Equal(t, int64(10), n)
}

func TestFormat(t *testing.T) {
	for _, c := range []struct{ data, want string }{
		{fastaData, ">seq1 first\nACGTAC\n"},
		{fastqData, "@seq1\nACGT\n+\nIIII\n"},
		{samData, "read1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII\n"},
	} {
		r := newReader("data", c.data)
		s, err := r.Read()
		assert.NoError(t, err)
		var buf bytes.Buffer
		n, err := r.Format(s, &buf)
		assert.NoError(t, err)
		assert.Equal(t, c.want, buf.String())
		assert.Equal(t, len(c.want), n)
	}
	_, err := newReader("reads.fq", fastqData).Format(nil, io.Discard)
	assert.Error(t, err)
}

// Read determines the format itself.
func TestReadWithoutDetermineFormat(t *testing.T) {
	r := newReader("reads.fq", fastqData)
	s, err := r.Read()
	assert.NoError(t, err)
	assert.Equal(t, "seq1", string(s.ID))
	assert.Equal(t, "fastq", r.FileFormat())
}

// Without a determined format, Format fails whatever the file is called.
func TestUnknownFormat(t *testing.T) {
	sequence := seq.New([]byte("test"), []byte("ACGT"), []byte("IIII"))
	for _, name := range []string{"test.fasta", "test.txt", "x.data"} {
		r := newReader(name, fastaData)
		var buf bytes.Buffer
		_, err := r.Format(sequence, &buf)
		if assert.Error(t, err, name) {
			assert.Equal(t, "unknown sequence format", err.Error(), name)
		}
		assert.Empty(t, buf.String(), name)
	}
}

// The name of a file does not change what Read, GetReadOffset, SeekChunk
// or Format return.
func TestNameDoesNotMatter(t *testing.T) {
	for _, data := range []string{fastaData, fastqData, samData} {
		wantRecs := readAll(newReader("x.data", data))
		wantOffsets, wantErr := offsets(newReader("x.data", data))
		wantChunk, wantChunkErr := newReader("x.data", data).SeekChunk(0, true)
		for _, name := range []string{"test.fasta", "test.txt", "large.fastq"} {
			assert.Equal(t, wantRecs, readAll(newReader(name, data)), name)
			ns, err := offsets(newReader(name, data))
			assert.Equal(t, wantOffsets, ns, name)
			assert.Equal(t, wantErr, err, name)
			n, err := newReader(name, data).SeekChunk(0, true)
			assert.Equal(t, wantChunk, n, name)
			assert.Equal(t, wantChunkErr, err, name)

			r := newReader(name, data)
			s, err := r.Read()
			assert.NoError(t, err, name)
			var got, want bytes.Buffer
			_, err = r.Format(s, &got)
			assert.NoError(t, err, name)
			ref := newReader("x.data", data)
			rs, _ := ref.Read()
			_, _ = ref.Format(rs, &want)
			assert.Equal(t, want.String(), got.String(), name)
		}
	}
}

// Readers share no state: two readers used at the same time return their
// own records (run with -race).
func TestConcurrentReaders(t *testing.T) {
	var a, b bytes.Buffer
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&a, "@a%d\nACGT\n+\nIIII\n", i)
		fmt.Fprintf(&b, ">b%d\nTTGG\n", i)
	}
	var wg sync.WaitGroup
	got := make([][]record, 2)
	for k, data := range []string{a.String(), b.String()} {
		wg.Add(1)
		go func(k int, data string) {
			defer wg.Done()
			r := newReader("test.fasta", data)
			for i := 0; i < 1000; i++ {
				s, err := r.Read()
				if s != nil {
					got[k] = append(got[k], record{ID: string(s.ID), Seq: string(s.Seq), Qual: string(s.Qual)})
				}
				if err != nil {
					got[k] = append(got[k], record{Err: err})
					return
				}
			}
		}(k, data)
	}
	wg.Wait()
	for k, prefix := range []string{"a", "b"} {
		if !assert.Len(t, got[k], 501, prefix) {
			continue
		}
		for i := 0; i < 500; i++ {
			assert.Equal(t, fmt.Sprintf("%s%d", prefix, i), got[k][i].ID)
		}
		assert.Equal(t, io.EOF, got[k][500].Err, prefix)
	}
}

// A fastq file whose first header is "@", one capital letter and a blank
// also matches sam.Regex: it is fastq every time, whatever order a map
// would give.
func TestFastqThatLooksLikeSamIsFastq(t *testing.T) {
	data := "@A 1\nACGT\n+\nIIII\n@B 2\nTTTT\n+\nIIII\n"
	assert.True(t, sam.Regex.MatchString(data), "the input must match sam.Regex for this test to mean anything")
	for i := 0; i < 100; i++ {
		r := multi.NewReader(util.NewInMemoryFile("reads.fastq", []byte(data)))
		if !assert.NoError(t, r.DetermineFormat()) {
			return
		}
		if !assert.Equal(t, "fastq", r.FileFormat()) {
			return
		}
	}
}
