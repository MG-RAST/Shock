package node

import "testing"

// TestIdxPartEntriesSameParsing checks that idxPartEntries parses parts as the
// index reader does (a part with two "-" is malformed and counts as one) and
// that a huge range cannot make the sum overflow below the limit.
func TestIdxPartEntriesSameParsing(t *testing.T) {
	if got := idxPartEntries([]string{"1-1000000-x", "1-5-9"}); got != 2 {
		t.Errorf("malformed parts: got %d, want 2", got)
	}
	for _, parts := range [][]string{
		{"1-5", "1-9223372036854775807"},
		{"1-9223372036854775807", "1-9223372036854775807"},
	} {
		if got := idxPartEntries(parts); got <= maxUploadedIndexEntries {
			t.Errorf("%v: got %d, want more than the limit", parts, got)
		}
	}
}
