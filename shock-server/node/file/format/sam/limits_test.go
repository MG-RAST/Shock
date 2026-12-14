package sam_test

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file/format/sam"
	"github.com/MG-RAST/Shock/shock-server/test/util"
	"github.com/stretchr/testify/assert"
)

// TestSeekChunkUnsupported checks that SeekChunk reports that SAM files have
// no chunkrecord index instead of returning a chunk of length 0.
func TestSeekChunkUnsupported(t *testing.T) {
	data := []byte("@HD\tVN:1.0\tSO:unsorted\nread1\t0\tref\t1\t60\t10M\t*\t0\t0\tATGCATGCAT\tIIIIIIIIII\n")
	r := sam.NewReader(util.NewInMemoryFile("test.sam", data))
	n, err := r.SeekChunk(0, true)
	assert.Equal(t, int64(0), n)
	if assert.Error(t, err) {
		assert.Equal(t, "chunkrecord index is not supported for SAM files", err.Error())
	}
}
