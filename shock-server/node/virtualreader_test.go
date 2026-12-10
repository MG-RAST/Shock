package node

import (
	"io"
	"os"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// useTempData points conf.PATH_DATA to a temporary directory for the test.
func useTempData(t *testing.T) {
	t.Helper()
	saved := conf.PATH_DATA
	conf.PATH_DATA = t.TempDir()
	t.Cleanup(func() { conf.PATH_DATA = saved })
}

// dataNode returns a node with id whose data file in PATH_DATA holds data.
func dataNode(t *testing.T, id string, data string) *Node {
	t.Helper()
	n := New("")
	n.Id = id
	if err := os.MkdirAll(getPath(id), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(getPath(id)+"/"+id+".data", []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	return n
}

// A virtual node with a virtual source reads the bytes of the inner sources
// in order; it used to panic on the nil FileInfo of the inner reader. Close
// closes the files at every depth.
func TestFileReaderNestedVirtual(t *testing.T) {
	useTempData(t)
	a := dataNode(t, "nested-a", "aaaa\n")
	b := dataNode(t, "nested-b", "bb\n")
	c := dataNode(t, "nested-c", "cccccc\n")
	v1 := virtualOver("nested-v1", "nested-a", "nested-b")
	v2 := virtualOver("nested-v2", "nested-v1", "nested-c")
	v3 := virtualOver("nested-v3", "nested-c", "nested-v2")
	useIDStore(t, a, b, c, v1, v2, v3)

	before := openFDs(t)
	for _, tc := range []struct {
		n    *Node
		want string
	}{{v2, "aaaa\nbb\ncccccc\n"}, {v3, "cccccc\naaaa\nbb\ncccccc\n"}} {
		r, err := tc.n.FileReader()
		if !assert.NoError(t, err, tc.n.Id) {
			continue
		}
		fi, err := r.Stat()
		if assert.NoError(t, err) {
			assert.Equal(t, int64(len(tc.want)), fi.Size(), tc.n.Id)
		}
		got, err := io.ReadAll(io.NewSectionReader(r, 0, int64(len(tc.want))))
		assert.NoError(t, err)
		assert.Equal(t, tc.want, string(got), tc.n.Id)
		got, err = io.ReadAll(io.NewSectionReader(r, 3, 9))
		assert.NoError(t, err)
		assert.Equal(t, tc.want[3:12], string(got), tc.n.Id)
		assert.NoError(t, r.Close())

		// Read, as for the checksum of a new virtual node
		r, err = tc.n.FileReader()
		if assert.NoError(t, err, tc.n.Id) {
			got, err = io.ReadAll(r)
			assert.NoError(t, err)
			assert.Equal(t, tc.want, string(got), tc.n.Id)
			assert.NoError(t, r.Close())
		}
	}
	assert.Equal(t, before, openFDs(t), "no file descriptors leaked")
}

// A virtual node whose source node is gone (also all of them, or of a nested
// virtual source) gives an error and closes what it opened; with no source
// node at all the reader list was empty and MultiReaderAt panicked.
func TestFileReaderVirtualSourceGone(t *testing.T) {
	useTempData(t)
	a := dataNode(t, "gone-a", "aaaa\n")
	some := virtualOver("gone-some", "gone-a", "gone-missing")
	all := virtualOver("gone-all", "gone-missing")
	nested := virtualOver("gone-nested", "gone-a", "gone-all")
	none := virtualOver("gone-none")
	useIDStore(t, a, some, all, nested, none)

	before := openFDs(t)
	for _, n := range []*Node{some, all, nested} {
		r, err := n.FileReader()
		assert.ErrorContains(t, err, "source nodes not found", n.Id)
		assert.Nil(t, r, n.Id)
	}
	assert.Equal(t, before, openFDs(t), "no file descriptors leaked")

	// no sources: an empty file
	r, err := none.FileReader()
	if assert.NoError(t, err) {
		got, err := io.ReadAll(io.NewSectionReader(r, 0, 10))
		assert.NoError(t, err)
		assert.Empty(t, got)
		assert.NoError(t, r.Close())
	}
}
