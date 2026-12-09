package index_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/stretchr/testify/assert"
)

func TestValidateCustomName(t *testing.T) {
	for _, name := range []string{"a", "chunks", "rag_chunks.v1-2", "A.B_c-9", strings.Repeat("x", 64), "column_x", "columns", "Line", "sizes", "..."} {
		assert.NoError(t, index.ValidateCustomName(name), name)
	}
	for _, name := range []string{"", ".", "..", strings.Repeat("x", 65), "a/b", "../x", "a b", "a\\b", "a%2F", "größe", "a\x00"} {
		err := index.ValidateCustomName(name)
		if assert.Error(t, err, "%q", name) {
			assert.Contains(t, err.Error(), "invalid index name", "%q", name)
		}
	}
	for _, name := range []string{"size", "line", "record", "chunkrecord", "subset", "bai", "column", "column1", "column12"} {
		err := index.ValidateCustomName(name)
		if assert.Error(t, err, name) {
			assert.Equal(t, name+" is a reserved index name", err.Error())
		}
	}
}

// writeIdx writes (offset, length) pairs as a binary index file.
func writeIdx(t *testing.T, recs ...int64) string {
	t.Helper()
	b := make([]byte, 8*len(recs))
	for i, v := range recs {
		binary.LittleEndian.PutUint64(b[8*i:], uint64(v))
	}
	p := filepath.Join(t.TempDir(), "u.idx")
	if err := os.WriteFile(p, b, 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestValidateUploadedIndex(t *testing.T) {
	// overlapping, gapped, zero-length and full-file entries are accepted
	p := writeIdx(t, 0, 10, 5, 10, 50, 0, 90, 10, 0, 100, 100, 0)
	count, sum, err := index.ValidateUploadedIndex(p, 100)
	assert.NoError(t, err)
	assert.Equal(t, int64(6), count)
	raw, _ := os.ReadFile(p)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), sum)

	bad := []struct {
		name string
		recs []int64
		msg  string
	}{
		{"past end", []int64{0, 10, 95, 6}, "index entry 2 (offset 95, length 6) is outside the data file of 100 bytes"},
		{"offset past end", []int64{101, 0}, "index entry 1"},
		{"negative offset", []int64{-1, 5}, "index entry 1"},
		{"negative length", []int64{10, -1}, "index entry 1"},
		{"overflow", []int64{math.MaxInt64, math.MaxInt64}, "index entry 1"},
		{"overflow offset", []int64{math.MaxInt64 - 5, 10}, "index entry 1"},
		{"length past end", []int64{0, 101}, "index entry 1"},
	}
	for _, c := range bad {
		_, _, err := index.ValidateUploadedIndex(writeIdx(t, c.recs...), 100)
		if assert.Error(t, err, c.name) {
			assert.Contains(t, err.Error(), c.msg, c.name)
		}
	}

	// an empty data file only allows (0, 0) entries
	_, _, err = index.ValidateUploadedIndex(writeIdx(t, 0, 0), 0)
	assert.NoError(t, err)
	_, _, err = index.ValidateUploadedIndex(writeIdx(t, 0, 1), 0)
	assert.Error(t, err)

	// the file size must be a positive multiple of 16
	for _, size := range []int{0, 8, 15, 17, 33} {
		p := filepath.Join(t.TempDir(), "s.idx")
		if err := os.WriteFile(p, make([]byte, size), 0644); err != nil {
			t.Fatal(err)
		}
		_, _, err := index.ValidateUploadedIndex(p, 100)
		if assert.Error(t, err, size) {
			assert.Contains(t, err.Error(), "not a positive multiple of 16 bytes", size)
		}
	}

	_, _, err = index.ValidateUploadedIndex(filepath.Join(t.TempDir(), "missing.idx"), 100)
	assert.Error(t, err)
}
