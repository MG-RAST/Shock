package index_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/stretchr/testify/assert"
)

// recordIndex builds a record index of data stored under name and returns
// its entries.
func recordIndex(t *testing.T, dir, name string, data []byte) (int64, [][]int64) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ix := index.NewRecordIndexer(f, "basic", "", "")
	defer ix.Close()
	idxPath := filepath.Join(dir, name+".idx")
	count, format, err := ix.Create(idxPath)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	assert.Equal(t, "array", format)
	return count, readsEntries(t, idxPath)
}

// The record index holds the offset and length of every record, whatever
// the data file is called.
func TestRecordIndexIgnoresFileName(t *testing.T) {
	dir := readsDataDir(t)
	fastq := []byte("@r1\nACGT\n+\nIIII\n@r2\nTTGCA\n+\nHHHHH\n@r3\nGG\n+\nII\n")
	sam := []byte("@HD\tVN:1.6\n" +
		"r1\t0\tref\t1\t60\t4M\t*\t0\t0\tACGT\tIIII\n" +
		"r2\t0\tref\t5\t60\t4M\t*\t0\t0\tTTGG\tIIII\n")
	for _, name := range []string{"x.data", "test.fasta", "test.txt", "large.fastq"} {
		count, recs := recordIndex(t, filepath.Join(dir, "fastq"), name, fastq)
		assert.Equal(t, int64(3), count, name)
		assert.Equal(t, [][]int64{{0, 16}, {16, 18}, {34, 12}}, recs, name)

		count, recs = recordIndex(t, filepath.Join(dir, "sam"), name, sam)
		assert.Equal(t, int64(2), count, name)
		assert.Equal(t, [][]int64{{0, 44}, {44, 33}}, recs, name)
	}
}
