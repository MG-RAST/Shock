package index_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/stretchr/testify/assert"
)

// columnIndex builds the column index of data for column and returns the
// result and the path of the index file.
func columnIndex(t *testing.T, data string, column int) (int64, string, error) {
	t.Helper()
	dir := readsDataDir(t)
	in := filepath.Join(dir, "in.tsv")
	if err := os.WriteFile(in, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idxer := index.NewColumnIndexer(f)
	out := filepath.Join(dir, "column.idx")
	count, _, err := index.CreateColumnIndex(&idxer, column, out)
	if err != nil {
		// a failed build leaves no temp file behind
		left, _ := filepath.Glob(filepath.Join(dir, "temp", "*"))
		assert.Empty(t, left, "temp files left after a failed build")
	}
	return count, out, err
}

// A line with fewer fields than the column used to index past its fields
// (off by one in the check) and panic in the background indexer.
func TestCreateColumnIndexMissingColumn(t *testing.T) {
	data := "a\t1\tx\nb\t2\nc\t3\tz\n" // the second line has two fields
	for _, column := range []int{3, 4, 0, -1} {
		var err error
		assert.NotPanics(t, func() { _, _, err = columnIndex(t, data, column) }, "column %d", column)
		assert.EqualError(t, err, "Specified column does not exist for all lines in file.", "column %d", column)
	}

	// a column every line has
	count, out, err := columnIndex(t, data, 2)
	if assert.NoError(t, err) {
		assert.Equal(t, int64(3), count)
		assert.Equal(t, [][]int64{{0, 6}, {6, 4}, {10, 6}}, readsEntries(t, out))
	}
}
