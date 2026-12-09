package integration_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// idxrLineNode uploads content and builds its line index; it returns the node id and the index info.
func idxrLineNode(t *testing.T, content string) (string, map[string]interface{}) {
	t.Helper()
	id := nodesB4Upload(t, "idxr.txt", []byte(content))
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	if rep.Status != http.StatusOK {
		t.Fatalf("line index: status %d errors %v", rep.Status, rep.Errors)
	}
	n := nodesB4Poll(t, id, nodesB4HasIndex("line"))
	return id, nodesB4Sub(t, nodesB4Sub(t, n, "indexes"), "line")
}

// idxrParts downloads the given part parameters of an index and returns status and body.
func idxrParts(t *testing.T, id, idx string, parts ...string) (int, string) {
	t.Helper()
	code, body := dataIdxGet(t, "/node/"+id+"?download&index="+idx+"&part="+strings.Join(parts, "&part="))
	return code, string(body)
}

// TestIdxrUploadedIndexRange checks that a range of an uploaded index returns its entries one by one.
func TestIdxrUploadedIndexRange(t *testing.T) {
	content := []byte("The quick brown fox jumps over the lazy dog.\n") // 45 bytes
	id := nodesB4Upload(t, "fox.txt", content)
	// reverse order, a gap, overlaps, two adjacent entries and a zero-length entry
	recs := [][2]int64{{40, 5}, {31, 4}, {4, 11}, {0, 9}, {20, 5}, {25, 5}, {10, 0}, {16, 14}}
	var flat []int64
	for _, r := range recs {
		flat = append(flat, r[0], r[1])
	}
	rep := dataIdxUpload(t, id, "chunks", "", user1Auth, dataIdxEntries(flat...))
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	assert.Equal(t, true, nodesB4Obj(t, rep)["uploaded"])
	want := func(a, b int) string {
		s := ""
		for k := a; k <= b; k++ {
			s += string(content[recs[k-1][0] : recs[k-1][0]+recs[k-1][1]])
		}
		return s
	}

	n := len(recs)
	for a := 1; a <= n; a++ {
		for b := a; b <= n; b++ {
			var singles []string
			for k := a; k <= b; k++ {
				singles = append(singles, fmt.Sprint(k))
			}
			code, single := idxrParts(t, id, "chunks", singles...)
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, want(a, b), single, "single parts %d..%d", a, b)
			code, ranged := idxrParts(t, id, "chunks", fmt.Sprintf("%d-%d", a, b))
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, single, ranged, "part=%d-%d", a, b)
		}
	}
	// ranges and single parts mixed, in request order
	code, body := idxrParts(t, id, "chunks", "3-4", "1", "1-2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, want(3, 4)+want(1, 1)+want(1, 2), body)

	for _, p := range []string{"2-1", "8-1", "0-2", "1-9", "x-2", "1-"} {
		code, _ = idxrParts(t, id, "chunks", p)
		assert.Equal(t, http.StatusBadRequest, code, p)
	}
}

// TestIdxrBuiltIndexRange checks that a range of a line index is still the span from the first to the
// last entry, and that a range with start > end is rejected for every kind of index.
func TestIdxrBuiltIndexRange(t *testing.T) {
	lines := dataIdxLines()
	all := make([]int, len(lines))
	for i := range all {
		all[i] = i + 1
	}
	id, info := idxrLineNode(t, string(dataIdxPick(lines, all...)))
	assert.Equal(t, json.Number("20"), info["total_units"])
	assert.Nil(t, info["uploaded"])

	for _, c := range [][2]int{{1, 1}, {1, 20}, {2, 4}, {7, 7}, {19, 20}} {
		code, body := idxrParts(t, id, "line", fmt.Sprintf("%d-%d", c[0], c[1]))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, strings.Join(lines[c[0]-1:c[1]], ""), body, "part=%d-%d", c[0], c[1])
	}
	code, body := idxrParts(t, id, "line", "19-20", "1-2", "5")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, 19, 20, 1, 2, 5)), body)

	// start > end: line index, virtual size index
	for _, p := range []string{"2-1", "20-1", "4-3"} {
		code, _ = idxrParts(t, id, "line", p)
		assert.Equal(t, http.StatusBadRequest, code, "line "+p)
	}
	code, _ = dataIdxGet(t, "/node/"+id+"?download&index=size&chunk_size=10&part=3-2")
	assert.Equal(t, http.StatusBadRequest, code)
	code, raw := dataIdxGet(t, "/node/"+id+"?download&index=size&chunk_size=10&part=2-3")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, all...)[10:30]), string(raw))

	// start > end: subset index on the node and the index of a subset node; valid ranges keep working
	sel := []int{2, 3, 5, 8}
	rep := dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "line"}, {"index_name", "picked"}}, dataIdxSubsetList(sel...))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	nodesB4Poll(t, id, dataIdxSubsetDone("picked", "4"))
	rep = nodesB4Create(t, [][2]string{{"parent_node", id}, {"parent_index", "line"}},
		[]nodesB4File{{"subset_indices", "s.txt", dataIdxSubsetList(sel...)}})
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	sid := nodesB4ID(t, rep)
	for _, c := range [][2]string{{id, "picked"}, {sid, "line"}} {
		code, body = idxrParts(t, c[0], c[1], "2-4")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, string(dataIdxPick(lines, 3, 5, 8)), body, c[1])
		code, body = idxrParts(t, c[0], c[1], "3-3")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, lines[4], body, c[1])
		for _, p := range []string{"2-1", "4-2"} {
			code, _ = idxrParts(t, c[0], c[1], p)
			assert.Equal(t, http.StatusBadRequest, code, c[1]+" "+p)
		}
	}
}

// TestIdxrSubsetIndicesLineEndings checks subset_indices lists without a final newline and with CRLF.
func TestIdxrSubsetIndicesLineEndings(t *testing.T) {
	lines := dataIdxLines()
	all := make([]int, len(lines))
	for i := range all {
		all[i] = i + 1
	}
	id, _ := idxrLineNode(t, string(dataIdxPick(lines, all...)))

	for i, c := range []struct {
		name string
		list string
		sel  []int
	}{
		{"no trailing newline", "2\n5\n12", []int{2, 5, 12}},
		{"one digit only", "7", []int{7}},
		{"last line one digit", "12\n13\n14\n15\n16\n17\n18\n19", []int{12, 13, 14, 15, 16, 17, 18, 19}},
		{"crlf", "2\r\n5\r\n12\r\n", []int{2, 5, 12}},
		{"crlf no trailing newline", "3\r\n4\r\n20", []int{3, 4, 20}},
		{"trailing empty lines", "2\n5\n12\n\n\r\n", []int{2, 5, 12}},
		{"not a number", "2\n5x\n", nil},
		{"not a number last line", "2\n5x", nil},
		{"blank after number", "2 \n5\n", nil},
		{"only a newline", "\n", nil},
		{"only crlf lines", "\r\n\r\n", nil},
	} {
		// subset node
		rep := nodesB4Create(t, [][2]string{{"parent_node", id}, {"parent_index", "line"}},
			[]nodesB4File{{"subset_indices", "s.txt", []byte(c.list)}})
		if c.sel == nil {
			assert.Equal(t, http.StatusBadRequest, rep.Status, c.name)
			continue
		}
		if !assert.Equal(t, http.StatusOK, rep.Status, "%s: %v", c.name, rep.Errors) {
			continue
		}
		sid := nodesB4ID(t, rep)
		want := string(dataIdxPick(lines, c.sel...))
		sn := nodesB4Get(t, sid)
		assert.Equal(t, json.Number(fmt.Sprint(len(want))), nodesB4Sub(t, sn, "file")["size"], c.name)
		assert.Equal(t, json.Number(fmt.Sprint(len(c.sel))), nodesB4Sub(t, nodesB4Sub(t, sn, "indexes"), "line")["total_units"], c.name)
		code, body := dataIdxGet(t, "/node/"+sid+"?download")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, want, string(body), c.name)
		code, last := idxrParts(t, sid, "line", fmt.Sprint(len(c.sel)))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, lines[c.sel[len(c.sel)-1]-1], last, c.name)

		// subset index on the parent node
		name := fmt.Sprintf("sel%d", i)
		rep = dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "line"}, {"index_name", name}}, []byte(c.list))
		assert.Equal(t, http.StatusOK, rep.Status, "%s: %v", c.name, rep.Errors)
		nodesB4Poll(t, id, dataIdxSubsetDone(name, fmt.Sprint(len(c.sel))))
		code, got := idxrParts(t, id, name, fmt.Sprintf("1-%d", len(c.sel)))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, want, got, c.name)
	}
}

// TestIdxrLineIndexUnits checks that a line index has one entry per line, with and without a final newline.
func TestIdxrLineIndexUnits(t *testing.T) {
	for _, c := range []struct {
		name    string
		content string
		lines   []string
	}{
		{"newline terminated", "l1\nl2\nline three\nl4\n", []string{"l1\n", "l2\n", "line three\n", "l4\n"}},
		{"not terminated", "l1\nl2\nline three\nl4", []string{"l1\n", "l2\n", "line three\n", "l4"}},
		{"one line", "only\n", []string{"only\n"}},
		{"one line not terminated", "only", []string{"only"}},
		{"empty last lines", "a\n\n\n", []string{"a\n", "\n", "\n"}},
	} {
		id, info := idxrLineNode(t, c.content)
		n := len(c.lines)
		assert.Equal(t, json.Number(fmt.Sprint(n)), info["total_units"], c.name)
		assert.Equal(t, json.Number(fmt.Sprint(len(c.content)/n)), info["average_unit_size"], c.name)
		for k, l := range c.lines {
			code, body := idxrParts(t, id, "line", fmt.Sprint(k+1))
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, l, body, "%s: part %d", c.name, k+1)
		}
		code, body := idxrParts(t, id, "line", fmt.Sprintf("1-%d", n))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, c.content, body, c.name)
		code, _ = idxrParts(t, id, "line", fmt.Sprint(n+1))
		assert.Equal(t, http.StatusBadRequest, code, c.name)
	}

	// a larger file
	content := strings.Repeat("0123456789\n", 6000)
	id, info := idxrLineNode(t, content)
	assert.Equal(t, json.Number("6000"), info["total_units"])
	code, body := idxrParts(t, id, "line", "6000")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "0123456789\n", body)
}
