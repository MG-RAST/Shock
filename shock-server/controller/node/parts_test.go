package node

import "testing"

func TestIdxPartEntries(t *testing.T) {
	for _, c := range []struct {
		parts []string
		want  int64
	}{
		{nil, 0},
		{[]string{"7"}, 1},
		{[]string{"3-9"}, 7},
		{[]string{"3-9", "1", "2-2"}, 9},
		{[]string{"9-3", "x-4", "-", "0-5"}, 4}, // malformed parts count as one each
		{[]string{"1-1000000"}, 1000000},
	} {
		if got := idxPartEntries(c.parts); got != c.want {
			t.Errorf("%v: got %d, want %d", c.parts, got, c.want)
		}
	}
	for _, parts := range [][]string{{"1-1000001"}, {"1-1000000", "1"}, {"1-600000", "1-600000", "1-9223372036854775807"}} {
		if got := idxPartEntries(parts); got <= maxUploadedIndexEntries {
			t.Errorf("%v: got %d, want more than the limit", parts, got)
		}
	}
}
