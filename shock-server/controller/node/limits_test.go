package node

import "testing"

// TestIdxPartEntriesNoOverflow checks that a huge range cannot make the sum
// of index entries overflow below the limit.
func TestIdxPartEntriesNoOverflow(t *testing.T) {
	for _, parts := range [][]string{
		{"1-5", "1-9223372036854775807"},
		{"1-9223372036854775807", "1-9223372036854775807"},
	} {
		if got := idxPartEntries(parts); got <= maxUploadedIndexEntries {
			t.Errorf("%v: got %d, want more than the limit", parts, got)
		}
	}
}
