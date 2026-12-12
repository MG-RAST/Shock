// Package anonymize is the download filter that replaces the sequence IDs of
// a fasta or fastq file with their record numbers (1, 2, 3, ...).
package anonymize

import (
	"bytes"
	"io"
	"strconv"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/multi"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// ReaderAt is an alias for file.ReaderAt
type ReaderAt = file.ReaderAt

// Reader is not safe for concurrent use.
type Reader struct {
	f       file.SectionReader
	r       seq.ReadFormater
	counter int
	// pending is formatted output that has not been returned yet
	pending []byte
	// err ends the stream; it is returned once pending is empty
	err     error
	started bool
}

func NewReader(f file.SectionReader) io.Reader {
	return &Reader{
		f:       f,
		r:       multi.NewReader(f),
		counter: 1,
	}
}

// Read fills p with anonymized records. A record that does not fit is
// continued by the next call. An error of the underlying reader is returned
// after all output before it.
func (r *Reader) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !r.started {
		r.started = true
		// an empty file has no format to detect and nothing to anonymize
		if ra, ok := r.f.(ReaderAt); ok {
			if fi, serr := ra.Stat(); serr == nil && fi != nil && fi.Size() == 0 {
				r.err = io.EOF
			}
		}
	}
	for n < len(p) {
		if len(r.pending) == 0 {
			if r.err != nil {
				break
			}
			r.next()
			continue
		}
		c := copy(p[n:], r.pending)
		n += c
		r.pending = r.pending[c:]
	}
	if n > 0 {
		return n, nil
	}
	return 0, r.err
}

// next reads one record into pending, or sets err.
func (r *Reader) next() {
	sequence, err := r.r.Read()
	// the fasta reader returns the last record together with io.EOF
	if sequence != nil && (err == nil || err == io.EOF) {
		sequence.ID = []byte(strconv.Itoa(r.counter))
		buf := bytes.NewBuffer(nil)
		if _, ferr := r.r.Format(sequence, buf); ferr != nil {
			r.err = ferr
			return
		}
		r.counter++
		r.pending = buf.Bytes()
	}
	if err != nil {
		r.err = err
	}
}

func (r *Reader) Close() error {
	// Close the underlying file.SectionReader if it implements io.Closer
	if closer, ok := r.f.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
