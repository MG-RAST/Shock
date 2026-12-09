package anonymize

import (
	"bytes"
	"fmt"
	"io"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/multi"
	"github.com/MG-RAST/Shock/shock-server/node/file/format/seq"
)

// ReaderAt is an alias for file.ReaderAt
type ReaderAt = file.ReaderAt

type Reader struct {
	f        file.SectionReader
	r        seq.ReadFormater
	counter  int
	overflow []byte
}

func NewReader(f file.SectionReader) io.Reader {
	return &Reader{
		f:        f,
		r:        multi.NewReader(f),
		counter:  1,
		overflow: nil,
	}
}

func (r *Reader) Read(p []byte) (n int, err error) {
	// If p has zero length, return 0, nil
	if len(p) == 0 {
		return 0, nil
	}

	// Special handling for empty files
	// Try to get file size using Stat if available
	if readerAt, ok := r.f.(ReaderAt); ok {
		if fi, err := readerAt.Stat(); err == nil && fi.Size() == 0 {
			return 0, io.EOF
		}
	}

	// If we have overflow data from a previous read, use it first
	if r.overflow != nil {
		// If overflow is larger than p, copy what we can and keep the rest
		if len(r.overflow) > len(p) {
			copy(p, r.overflow[:len(p)])
			r.overflow = r.overflow[len(p):]
			return len(p), nil
		}

		// Otherwise, copy all of overflow and clear it
		copy(p, r.overflow)
		n = len(r.overflow)
		r.overflow = nil

		// If we've filled the buffer completely, return
		if n == len(p) {
			return n, nil
		}
	}

	// Read the next sequence. This is done synchronously: the previous
	// implementation spawned a goroutine per Read with a 2s timeout, but on
	// timeout the goroutine kept running and could mutate r.counter,
	// r.overflow and formattedData concurrently with the next Read. Rely on
	// the underlying reader to block as needed instead.
	sequence, er := r.r.Read()
	if er != nil {
		// If we've read some data before hitting EOF, return it
		if er == io.EOF && n > 0 {
			return n, nil
		}
		// If it's EOF and we haven't read anything, return EOF
		if er == io.EOF {
			return 0, io.EOF
		}
		// For any other error, return it
		return n, er
	}

	// Replace sequence ID with counter
	sequence.ID = []byte(fmt.Sprint(r.counter))
	r.counter++

	// Format the sequence into our temporary buffer
	tempBuf := bytes.NewBuffer(nil)
	ln, _ := r.r.Format(sequence, tempBuf)
	formattedData := tempBuf.Bytes()

	// If this sequence would overflow the buffer
	if n+ln > len(p) {
		// Calculate how much space is left in p
		remaining := len(p) - n

		// If we can't fit anything, just store it all as overflow
		if remaining <= 0 {
			r.overflow = formattedData
			return n, nil
		}

		// Copy what we can fit
		copy(p[n:], formattedData[:remaining])

		// Store the rest as overflow
		r.overflow = formattedData[remaining:]

		// Return with a full buffer
		return len(p), nil
	}

	// Copy the formatted sequence to the output buffer
	copy(p[n:], formattedData)
	n += ln

	// If we've filled the buffer completely, return
	if n == len(p) {
		return n, nil
	}

	// Continue reading if we haven't filled the buffer
	return n, nil
}

func (r *Reader) Close() error {
	// Close the underlying file.SectionReader if it implements io.Closer
	if closer, ok := r.f.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
