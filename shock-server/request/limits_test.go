package request

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestValidSamtoolsRegion checks which region values are passed to samtools.
func TestValidSamtoolsRegion(t *testing.T) {
	for _, region := range []string{
		"chr1", "chr1:1", "chr1:1-20000", "chr1:1,000-2,000", "chr1:100-",
		"1", "chrUn_gl000220", "HLA-A*01:01", "NC_000913.3:5-9", "ref|x|", "a=b",
		"*", // the unmapped reads
	} {
		assert.True(t, ValidSamtoolsRegion(region), "region %q", region)
	}
	for _, region := range []string{
		"", "-o/tmp/x", "--output=/tmp/x", "-", "**", "*:1-2", "*chr1", " *", "* ", "=x", "chr1 2", "chr1\n",
		"chr1:1,000-2,000x", "chr1\t1", "{chr1}:1-2", "chr1:,5", `chr"1`, "chr1\x00",
	} {
		assert.False(t, ValidSamtoolsRegion(region), "region %q", region)
	}
}

// TestSamtoolsViewArgs checks that the file path and the region follow "--",
// after the options.
func TestSamtoolsViewArgs(t *testing.T) {
	assert.Equal(t, []string{"view", "-c", "-q", "5", "--", "/data/x.data", "chr1:1-9"},
		samtoolsViewArgs("/data/x.data", "chr1:1-9", []string{"-c", "-q", "5"}))
	assert.Equal(t, []string{"view", "--", "/data/x.data"}, samtoolsViewArgs("/data/x.data", "", nil))
}

// TestStreamSamtoolsInvalidRegion checks that StreamSamtools refuses an
// invalid region before samtools is run.
func TestStreamSamtoolsInvalidRegion(t *testing.T) {
	s := &Streamer{}
	err := s.StreamSamtools("/nonexistent/x.data", "-o/tmp/out")
	if assert.Error(t, err) {
		assert.True(t, strings.Contains(err.Error(), "invalid region"), "error: %s", err.Error())
	}
}
