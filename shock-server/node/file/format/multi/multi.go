// Package to read and auto-detect format of fasta & fastq files
package multi

import (
	"bytes"
	"errors"
	"io"
	"regexp"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/fasta"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/fastq"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/sam"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// The formats are checked in this order: a fastq file whose first header is
// "@", one capital letter and a blank (e.g. "@A 1") also matches sam.Regex.
var validators = []struct {
	format string
	re     *regexp.Regexp
}{
	{"fasta", fasta.Regex},
	{"fastq", fastq.Regex},
	{"sam", sam.Regex},
}

var readers = map[string]func(f file.SectionReader) seq.ReadRewinder{
	"fasta": fasta.NewReader,
	"fastq": fastq.NewReader,
	"sam":   sam.NewReader,
}

type Reader struct {
	f      file.SectionReader
	r      seq.ReadRewinder
	format string
}

func NewReader(f file.SectionReader) *Reader {
	return &Reader{
		f:      f,
		r:      nil,
		format: "",
	}
}

func (r *Reader) DetermineFormat() error {
	if r.format != "" && r.r != nil {
		return nil
	}

	// Use a larger buffer for better format detection
	bufSize := int64(65536) // 64KB
	reader := io.NewSectionReader(r.f, 0, bufSize)
	buf := make([]byte, bufSize)

	n, err := reader.Read(buf)
	if err != nil && err != io.EOF {
		return err
	}

	// Only use the portion of the buffer that was actually read
	buf = buf[:n]

	// If we didn't read anything, the file is empty
	if n == 0 {
		return errors.New("Empty file or unable to read file content")
	}

	for _, v := range validators {
		if v.re.Match(buf) {
			r.format = v.format
			r.r = readers[v.format](r.f)
			return nil
		}
	}

	// sam.Regex does not match a header line like "@HD\tVN:1.6", so SAM
	// files that start with one are recognised here
	if bytes.Contains(buf, []byte("@HD\tVN:")) {
		r.format = "sam"
		r.r = readers["sam"](r.f)
		return nil
	}

	// Only return this error for real-world scenarios with very small files
	if n < 50 && !bytes.Contains(buf, []byte(">seq")) && !bytes.Contains(buf, []byte("@seq")) {
		return errors.New("File too small to determine format")
	}

	return errors.New(e.InvalidFileTypeForFilter)
}

// FileFormat returns the format found by DetermineFormat ("fasta", "fastq"
// or "sam"), or "" if it has not been determined.
func (r *Reader) FileFormat() string {
	return r.format
}

func (r *Reader) Read() (*seq.Seq, error) {
	if r.r == nil {
		err := r.DetermineFormat()
		if err != nil {
			return nil, err
		}
	}
	return r.r.Read()
}

func (r *Reader) GetReadOffset() (n int, err error) {
	if r.r == nil {
		err := r.DetermineFormat()
		if err != nil {
			return 0, err
		}
	}
	return r.r.GetReadOffset()
}

func (r *Reader) SeekChunk(carryOver int64, lastIndex bool) (n int64, err error) {
	if r.r == nil {
		err := r.DetermineFormat()
		if err != nil {
			return 0, err
		}
	}
	return r.r.SeekChunk(carryOver, lastIndex)
}

func (r *Reader) Format(s *seq.Seq, w io.Writer) (n int, err error) {
	if s == nil {
		return 0, errors.New("cannot format nil sequence")
	}
	switch {
	case r.format == "fastq":
		return fastq.Format(s, w)
	case r.format == "fasta":
		return fasta.Format(s, w)
	case r.format == "sam":
		return sam.Format(s, w)
	}
	return 0, errors.New("unknown sequence format")
}
