package index_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/stretchr/testify/assert"
)

// readsDataDir points conf.PATH_DATA at a temporary directory with a temp/ subdirectory.
func readsDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "temp"), 0700); err != nil {
		t.Fatal(err)
	}
	old := conf.PATH_DATA
	conf.PATH_DATA = dir
	t.Cleanup(func() { conf.PATH_DATA = old })
	return dir
}

// readsWriteIdx writes (offset, length) pairs as an index file and returns its path.
func readsWriteIdx(t *testing.T, dir string, recs ...int64) string {
	t.Helper()
	b := make([]byte, 8*len(recs))
	for i, v := range recs {
		binary.LittleEndian.PutUint64(b[8*i:], uint64(v))
	}
	path := filepath.Join(dir, "in.idx")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// readsEntries reads an index file as [offset, length] pairs.
func readsEntries(t *testing.T, path string) [][]int64 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b)%16 != 0 {
		t.Fatalf("index file size %d is not a multiple of 16", len(b))
	}
	recs := [][]int64{}
	for i := 0; i < len(b); i += 16 {
		recs = append(recs, []int64{int64(binary.LittleEndian.Uint64(b[i:])), int64(binary.LittleEndian.Uint64(b[i+8:]))})
	}
	return recs
}

func TestRangeStartAfterEnd(t *testing.T) {
	path := readsWriteIdx(t, t.TempDir(), 0, 10, 10, 10, 20, 10)
	idx := index.New()
	for _, p := range []string{"2-1", "3-1", "3-2"} {
		_, _, err := idx.Part(p, path, 3)
		if assert.Error(t, err, "Part %s", p) {
			assert.Equal(t, "Invalid index record range", err.Error())
		}
		_, err = idx.Range(p, path, 3)
		if assert.Error(t, err, "Range %s", p) {
			assert.Equal(t, "Invalid index record range", err.Error())
		}
	}
	// start == end stays valid
	pos, length, err := idx.Part("2-2", path, 3)
	assert.NoError(t, err)
	assert.Equal(t, []int64{10, 10}, []int64{pos, length})
	recs, err := idx.Range("2-2", path, 3)
	assert.NoError(t, err)
	assert.Equal(t, [][]int64{{10, 10}}, recs)

	v := index.NewVirtual("size", "", 100, 10)
	_, _, err = v.Part("3-2", "", 0)
	if assert.Error(t, err) {
		assert.Equal(t, "Invalid index record range", err.Error())
	}
	pos, length, err = v.Part("2-3", "", 0)
	assert.NoError(t, err)
	assert.Equal(t, []int64{10, 20}, []int64{pos, length})
}

// TestRangeUnorderedEntries pins what the download of a range of an uploaded index relies on:
// Range returns the entries in index order and only joins entries that are exactly adjacent.
func TestRangeUnorderedEntries(t *testing.T) {
	// gap, overlap, reverse order, adjacent, zero length
	path := readsWriteIdx(t, t.TempDir(), 40, 5, 0, 9, 4, 11, 15, 3, 30, 0, 20, 5)
	recs, err := index.New().Range("1-6", path, 6)
	assert.NoError(t, err)
	assert.Equal(t, [][]int64{{40, 5}, {0, 9}, {4, 14}, {30, 0}, {20, 5}}, recs)
}

func TestLineIndexEntries(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    [][]int64
	}{
		{"newline terminated", "ab\nc\n\ndef\n", [][]int64{{0, 3}, {3, 2}, {5, 1}, {6, 4}}},
		{"not terminated", "ab\nc", [][]int64{{0, 3}, {3, 1}}},
		{"one line", "ab\n", [][]int64{{0, 3}}},
		{"one line not terminated", "ab", [][]int64{{0, 2}}},
		{"only a newline", "\n", [][]int64{{0, 1}}},
		{"crlf", "a\r\nb\r\n", [][]int64{{0, 3}, {3, 3}}},
		// unchanged: an empty file gets one zero-length entry
		{"empty", "", [][]int64{{0, 0}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := readsDataDir(t)
			data := filepath.Join(dir, "data")
			if err := os.WriteFile(data, []byte(c.content), 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(data)
			if err != nil {
				t.Fatal(err)
			}
			idxer := index.NewLineIndexer(f, "basic", "", "")
			defer idxer.Close()
			out := filepath.Join(dir, "line.idx")
			count, format, err := idxer.Create(out)
			assert.NoError(t, err)
			assert.Equal(t, "array", format)
			assert.Equal(t, int64(len(c.want)), count)
			assert.Equal(t, c.want, readsEntries(t, out))
		})
	}
}

func TestSubsetIndicesLineEndings(t *testing.T) {
	// parent index with 12 entries of 10 bytes each
	var parent []int64
	for i := int64(0); i < 12; i++ {
		parent = append(parent, i*10, 10)
	}
	e := func(nums ...int64) [][]int64 {
		recs := [][]int64{}
		for _, n := range nums {
			recs = append(recs, []int64{(n - 1) * 10, 10})
		}
		return recs
	}
	cases := []struct {
		name string
		list string
		want [][]int64 // nil: the list is rejected
		co   [][]int64 // entries of the compressed index
	}{
		{"trailing newline", "2\n5\n12\n", e(2, 5, 12), e(2, 5, 12)},
		{"no trailing newline", "2\n5\n12", e(2, 5, 12), e(2, 5, 12)},
		{"single digit last line", "2\n5", e(2, 5), e(2, 5)},
		{"one number no newline", "7", e(7), e(7)},
		{"crlf", "2\r\n5\r\n12\r\n", e(2, 5, 12), e(2, 5, 12)},
		{"crlf no trailing newline", "2\r\n3\r\n12", e(2, 3, 12), [][]int64{{10, 20}, {110, 10}}},
		{"trailing empty lines", "2\n5\n\n\r\n\n", e(2, 5), e(2, 5)},
		{"empty line in the list", "2\n\n5\n", e(2, 5), e(2, 5)},
		{"not a number", "2\nx\n", nil, nil},
		{"not a number last line", "2\n5x", nil, nil},
		{"blank in line", "2 \n5\n", nil, nil},
		{"lone carriage return", "2\r5\n", nil, nil},
		{"two numbers on a line", "2,5\n", nil, nil},
		{"not sorted", "5\n2", nil, nil},
		{"out of range", "2\n13", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := readsDataDir(t)
			ifile := readsWriteIdx(t, dir, parent...)
			list := filepath.Join(dir, "list.txt")
			if err := os.WriteFile(list, []byte(c.list), 0600); err != nil {
				t.Fatal(err)
			}
			open := func() *os.File {
				f, err := os.Open(list)
				if err != nil {
					t.Fatal(err)
				}
				return f
			}

			s := index.NewSubsetIndexer(open())
			out := filepath.Join(dir, "out.idx")
			count, size, err := index.CreateSubsetIndex(&s, out, ifile, "array", 12)
			s.Close()
			if c.want == nil {
				assert.Error(t, err)
			} else if assert.NoError(t, err) {
				assert.Equal(t, int64(len(c.want)), count)
				assert.Equal(t, int64(10*len(c.want)), size)
				assert.Equal(t, c.want, readsEntries(t, out))
			}

			s = index.NewSubsetIndexer(open())
			nout := filepath.Join(dir, "nout.idx")
			cout := filepath.Join(dir, "cout.idx")
			coCount, oCount, oSize, err := index.CreateSubsetNodeIndexes(&s, cout, nout, ifile, "array", 12)
			s.Close()
			if c.want == nil {
				assert.Error(t, err)
			} else if assert.NoError(t, err) {
				assert.Equal(t, int64(len(c.co)), coCount)
				assert.Equal(t, int64(len(c.want)), oCount)
				assert.Equal(t, int64(10*len(c.want)), oSize)
				assert.Equal(t, c.want, readsEntries(t, nout))
				assert.Equal(t, c.co, readsEntries(t, cout))
			}
		})
	}
}
