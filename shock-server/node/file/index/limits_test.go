package index_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/stretchr/testify/assert"
)

// TestPartBounds checks how a part parameter is parsed.
func TestPartBounds(t *testing.T) {
	for _, c := range []struct {
		part       string
		start, end int64
		isRange    bool
		ok         bool
	}{
		{"7", 7, 7, false, true},
		{"3-9", 3, 9, true, true},
		{"9-3", 9, 3, true, true}, // order is checked by the readers
		{"1-3-5", 0, 0, true, false},
		{"1-3-x", 0, 0, true, false},
		{"1--3", 0, 0, true, false},
		{"-3", 0, 0, true, false},
		{"3-", 0, 0, true, false},
		{"-", 0, 0, true, false},
		{"x", 0, 0, false, false},
		{"", 0, 0, false, false},
	} {
		start, end, isRange, err := index.PartBounds(c.part)
		assert.Equal(t, c.isRange, isRange, "part %q", c.part)
		if c.ok {
			assert.NoError(t, err, "part %q", c.part)
			assert.Equal(t, []int64{c.start, c.end}, []int64{start, end}, "part %q", c.part)
		} else {
			assert.Error(t, err, "part %q", c.part)
		}
	}
}

// TestPartAndRangeRejectExtraDash checks that Part and Range refuse a part
// with more than one "-" instead of reading the range before the second one.
func TestPartAndRangeRejectExtraDash(t *testing.T) {
	path := readsWriteIdx(t, t.TempDir(), 0, 10, 10, 10, 20, 10, 30, 10)
	idx := index.New()
	for _, part := range []string{"1-3-x", "1-3-4", "1-4-", "2--3"} {
		_, err := idx.Range(part, path, 4)
		if assert.Error(t, err, "Range %q", part) {
			assert.Contains(t, err.Error(), "Invalid index record range", "Range %q", part)
		}
		_, _, err = idx.Part(part, path, 4)
		if assert.Error(t, err, "Part %q", part) {
			assert.Contains(t, err.Error(), "Invalid index record range", "Part %q", part)
		}
	}
	// a plain range still reads
	recs, err := idx.Range("1-3", path, 4)
	assert.NoError(t, err)
	assert.Equal(t, [][]int64{{0, 30}}, recs)
	pos, length, err := idx.Part("2-4", path, 4)
	assert.NoError(t, err)
	assert.Equal(t, []int64{10, 30}, []int64{pos, length})
}

// TestSizePartRejectExtraDash checks that the size index refuses a part with
// more than one "-" instead of reading the range before the second one, and
// reads single parts and ranges as before.
func TestSizePartRejectExtraDash(t *testing.T) {
	v := index.NewVirtual("size", "", 25, 10)
	for _, part := range []string{"1-2-x", "1-2-3", "1--2", "1-2-", "-1-2"} {
		_, _, err := v.Part(part, "", 0)
		if assert.Error(t, err, "part %q", part) {
			assert.Equal(t, "Invalid index record range", err.Error(), "part %q", part)
		}
	}
	for part, want := range map[string]string{
		"x": "Index record out of bounds", "0": "Index record out of bounds", "4": "Index record out of bounds",
		"3-2": "Invalid index record range", "0-2": "Invalid index record range", "1-4": "Invalid index record range", "1-x": "Invalid index record range",
	} {
		_, _, err := v.Part(part, "", 0)
		if assert.Error(t, err, "part %q", part) {
			assert.Equal(t, want, err.Error(), "part %q", part)
		}
	}
	for part, want := range map[string][]int64{
		"1": {0, 10}, "3": {20, 5}, "1-2": {0, 20}, "2-3": {10, 15}, "1-3": {0, 25}, "3-3": {20, 5},
	} {
		pos, length, err := v.Part(part, "", 0)
		assert.NoError(t, err, "part %q", part)
		assert.Equal(t, want, []int64{pos, length}, "part %q", part)
	}
}

// TestChunkRecordSam checks that a chunkrecord index of a SAM file fails
// with an error naming SAM and leaves no temporary file.
func TestChunkRecordSam(t *testing.T) {
	dir := readsDataDir(t)
	data := filepath.Join(dir, "in.sam")
	sam := "@HD\tVN:1.0\tSO:unsorted\n@SQ\tSN:ref\tLN:45\nread1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII\n"
	if err := os.WriteFile(data, []byte(sam), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idxer := index.NewChunkRecordIndexer(f, "basic", "", "")
	out := filepath.Join(dir, "chunkrecord.idx")
	_, _, err = idxer.Create(out)
	if assert.Error(t, err) {
		assert.True(t, strings.Contains(err.Error(), "SAM"), "error %q does not name SAM", err.Error())
	}
	_, serr := os.Stat(out)
	assert.True(t, os.IsNotExist(serr), "index file exists after the failed build")
	des, _ := os.ReadDir(filepath.Join(dir, "temp"))
	assert.Empty(t, des, "temporary files left")
}
