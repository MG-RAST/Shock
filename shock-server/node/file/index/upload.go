package index

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"regexp"
)

// uploadNameRegex is the allowed form of the name of a custom index.
var uploadNameRegex = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// builtinColumnRegex matches the names of column indexes (column<N>).
var builtinColumnRegex = regexp.MustCompile(`^column[0-9]+$`)

// ValidateCustomName checks the name of an uploaded index or a custom subset
// index: it must match ^[A-Za-z0-9_.-]{1,64}$, must not be "." or "..", and
// must not be the name of an index Shock builds itself.
func ValidateCustomName(name string) error {
	if !uploadNameRegex.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("invalid index name %q, it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..", name)
	}
	if IsBuiltinName(name) {
		return fmt.Errorf("%s is a reserved index name", name)
	}
	return nil
}

// IsBuiltinName reports whether name is the name of an index Shock builds
// itself (size, line, record, chunkrecord, subset, bai, column, column<N>).
func IsBuiltinName(name string) bool {
	if _, has := Indexers[name]; has || Has(name) {
		return true
	}
	switch name {
	case "subset", "bai", "column":
		return true
	}
	return builtinColumnRegex.MatchString(name)
}

// ValidateUploadedIndex checks an uploaded index file against the size of the
// node's data file. The file must be a non-empty sequence of 16-byte entries,
// each a little-endian int64 offset followed by a little-endian int64 length,
// with offset >= 0, length >= 0 and offset+length <= dataSize. Entries may
// overlap and need not cover the data file. It returns the number of entries
// and the hex sha256 of the index file.
func ValidateUploadedIndex(path string, dataSize int64) (count int64, sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	size := fi.Size()
	if size <= 0 || size%16 != 0 {
		err = fmt.Errorf("index file size %d is not a positive multiple of 16 bytes", size)
		return
	}

	h := sha256.New()
	r := bufio.NewReader(io.TeeReader(f, h))
	var rec [16]byte
	for n := int64(1); n <= size/16; n++ {
		if _, err = io.ReadFull(r, rec[:]); err != nil {
			err = fmt.Errorf("reading index entry %d: %s", n, err.Error())
			return
		}
		offset := int64(binary.LittleEndian.Uint64(rec[0:8]))
		length := int64(binary.LittleEndian.Uint64(rec[8:16]))
		if offset < 0 || length < 0 || length > dataSize || offset > dataSize-length {
			err = fmt.Errorf("index entry %d (offset %d, length %d) is outside the data file of %d bytes", n, offset, length, dataSize)
			return
		}
	}
	count = size / 16
	sum = fmt.Sprintf("%x", h.Sum(nil))
	return
}
