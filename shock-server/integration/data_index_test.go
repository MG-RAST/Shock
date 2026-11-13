package integration_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// dataIdxGet does a GET as user1 and returns the status code and the raw body.
func dataIdxGet(t *testing.T, path string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", path, user1Auth, nil, "")
	defer resp.Body.Close()
	b, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return resp.StatusCode, b
}

// dataIdxLines returns 20 JSONL lines of different lengths.
func dataIdxLines() []string {
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, fmt.Sprintf(`{"i":%d,"text":%q}`+"\n", i, strings.Repeat(string(rune('a'+i%26)), (i*7)%23)))
	}
	return lines
}

// dataIdxPick concatenates the 1-based entries nums of lines.
func dataIdxPick(lines []string, nums ...int) []byte {
	var b bytes.Buffer
	for _, n := range nums {
		b.WriteString(lines[n-1])
	}
	return b.Bytes()
}

// dataIdxSubsetList renders 1-based entry numbers as a subset_indices file.
func dataIdxSubsetList(nums ...int) []byte {
	var b bytes.Buffer
	for _, n := range nums {
		fmt.Fprintf(&b, "%d\n", n)
	}
	return b.Bytes()
}

// TestSubsetOfSubset builds a subset node from a line index, then a subset of that subset node,
// and checks the content of both, including single-entry reads.
func TestSubsetOfSubset(t *testing.T) {
	lines := dataIdxLines()
	content := dataIdxPick(lines, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20)
	parentID := nodesB4Upload(t, "chunks.jsonl", content)
	rep := nodesB4Do(t, "PUT", "/node/"+parentID+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	nodesB4Poll(t, parentID, nodesB4HasIndex("line"))

	// first level: lines 2,3,5,8,13,14,20 of the parent
	sub1 := []int{2, 3, 5, 8, 13, 14, 20}
	rep = nodesB4Create(t, [][2]string{{"parent_node", parentID}, {"parent_index", "line"}},
		[]nodesB4File{{"subset_indices", "s1.txt", dataIdxSubsetList(sub1...)}})
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	s1 := nodesB4ID(t, rep)
	want1 := dataIdxPick(lines, sub1...)
	n1 := nodesB4Get(t, s1)
	assert.Equal(t, "subset", n1["type"])
	assert.Equal(t, json.Number(fmt.Sprint(len(want1))), nodesB4Sub(t, n1, "file")["size"])
	// the subset node's index keeps the name of the parent index and has one entry per subset line
	idx1 := nodesB4Sub(t, n1, "indexes")
	assert.Equal(t, []string{"line", "size"}, nodesB4Keys(idx1))
	assert.Equal(t, json.Number("7"), nodesB4Sub(t, idx1, "line")["total_units"])
	// a subset node carries no checksums of its own (neither of the subset nor of the parent content)
	assert.Equal(t, map[string]interface{}{}, nodesB4Sub(t, nodesB4Sub(t, n1, "file"), "checksum"))

	code, body := dataIdxGet(t, "/node/"+s1+"?download")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(want1), string(body))

	// single entries and several part parameters (kept in request order) via the subset node's index
	for k, p := range sub1 {
		code, body = dataIdxGet(t, fmt.Sprintf("/node/%s?download&index=line&part=%d", s1, k+1))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, lines[p-1], string(body), "part %d", k+1)
	}
	code, body = dataIdxGet(t, "/node/"+s1+"?download&index=line&part=7&part=1&part=4")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, 20, 2, 8)), string(body))
	code, body = dataIdxGet(t, "/node/"+s1+"?download&index=line&part=1-3")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, 2, 3, 5)), string(body))
	code, _ = dataIdxGet(t, "/node/"+s1+"?download&index=line&part=8")
	assert.Equal(t, http.StatusBadRequest, code)
	// there is no index named "subset" on a subset node
	code, _ = dataIdxGet(t, "/node/"+s1+"?download&index=subset&part=1")
	assert.Equal(t, http.StatusBadRequest, code)

	// second level: entries 1,3,4,7 of the first subset = parent lines 2,5,8,20
	rep = nodesB4Create(t, [][2]string{{"parent_node", s1}, {"parent_index", "subset"}},
		[]nodesB4File{{"subset_indices", "s2.txt", dataIdxSubsetList(1, 3, 4, 7)}})
	assert.Equal(t, http.StatusBadRequest, rep.Status, "the subset node has no index named subset")
	rep = nodesB4Create(t, [][2]string{{"parent_node", s1}, {"parent_index", "line"}},
		[]nodesB4File{{"subset_indices", "s2.txt", dataIdxSubsetList(1, 3, 4, 7)}})
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	s2 := nodesB4ID(t, rep)
	want2 := dataIdxPick(lines, 2, 5, 8, 20)
	n2 := nodesB4Get(t, s2)
	assert.Equal(t, "subset", n2["type"])
	assert.Equal(t, json.Number(fmt.Sprint(len(want2))), nodesB4Sub(t, n2, "file")["size"])
	assert.Equal(t, json.Number("4"), nodesB4Sub(t, nodesB4Sub(t, n2, "indexes"), "line")["total_units"])
	code, body = dataIdxGet(t, "/node/"+s2+"?download")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(want2), string(body))
	for k, p := range []int{2, 5, 8, 20} {
		code, body = dataIdxGet(t, fmt.Sprintf("/node/%s?download&index=line&part=%d", s2, k+1))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, lines[p-1], string(body), "part %d", k+1)
	}

	// subset indices out of range or unsorted are rejected
	for _, list := range [][]byte{dataIdxSubsetList(1, 8), dataIdxSubsetList(3, 2)} {
		rep = nodesB4Create(t, [][2]string{{"parent_node", s1}, {"parent_index", "line"}},
			[]nodesB4File{{"subset_indices", "bad.txt", list}})
		assert.Equal(t, http.StatusBadRequest, rep.Status, "%q", list)
	}
}

// TestQueryOpenRange checks open-ended range bounds on integer attributes.
func TestQueryOpenRange(t *testing.T) {
	tag := nodesB4Tag(t)
	ids := map[int]string{}
	for _, year := range []int{2018, 2020, 2022} {
		ids[year] = nodesB4ID(t, nodesB4Create(t, [][2]string{{"attributes_str", fmt.Sprintf(`{"b4q":%q,"year":%d}`, tag, year)}}, nil))
	}
	base := "b4q=" + url.QueryEscape(tag) + "&order=year&direction=asc&year="
	cases := []struct {
		rng  string
		want []int
	}{
		{"[2020;]", []int{2020, 2022}},
		{"]2020;]", []int{2022}},
		{"[;2020]", []int{2018, 2020}},
		{"[;2020[", []int{2018}},
		{"![2020;]", []int{2018}},
		{"![;2020]", []int{2022}},
		{"[2019;2021]", []int{2020}},
	}
	for _, c := range cases {
		got, total := nodesB4QueryIDs(t, base+url.QueryEscape(c.rng))
		var want []string
		for _, y := range c.want {
			want = append(want, ids[y])
		}
		assert.Equal(t, want, got, c.rng)
		assert.Equal(t, fmt.Sprint(len(want)), total, c.rng)
	}
	rep := nodesB4Do(t, "GET", "/node?query&"+base+url.QueryEscape("[;]"), user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rep.Status)
	assert.Equal(t, []string{"invalid query: attributes.year: range without bounds"}, rep.Errors)
}

// dataIdxEntries renders (offset, length) pairs in the uploaded index format.
func dataIdxEntries(recs ...int64) []byte {
	b := make([]byte, 8*len(recs))
	for i, v := range recs {
		binary.LittleEndian.PutUint64(b[8*i:], uint64(v))
	}
	return b
}

func dataIdxUpload(t *testing.T, id, name, query, auth string, idx []byte) nodesB4Reply {
	t.Helper()
	return nodesB4Do(t, "PUT", "/node/"+id+"/index/"+name+"?upload"+query, auth, nil, []nodesB4File{{"upload", name + ".idx", idx}})
}

// TestUploadedIndexValidation checks the checks on the uploaded index file and its name.
func TestUploadedIndexValidation(t *testing.T) {
	content := []byte("0123456789abcdefghij\n") // 21 bytes
	id := nodesB4Upload(t, "u.txt", content)

	bad := []struct {
		name, query string
		idx         []byte
		msg         string
	}{
		{"empty", "", []byte{}, "invalid index file: index file size 0 is not a positive multiple of 16 bytes"},
		{"short", "", dataIdxEntries(0, 1)[:12], "invalid index file: index file size 12 is not a positive multiple of 16 bytes"},
		{"ragged", "", append(dataIdxEntries(0, 1), 0), "invalid index file: index file size 17 is not a positive multiple of 16 bytes"},
		{"past_end", "", dataIdxEntries(0, 21, 20, 2), "invalid index file: index entry 2 (offset 20, length 2) is outside the data file of 21 bytes"},
		{"offset_past_end", "", dataIdxEntries(22, 0), "invalid index file: index entry 1 (offset 22, length 0) is outside the data file of 21 bytes"},
		{"negative_offset", "", dataIdxEntries(-1, 2), "invalid index file: index entry 1 (offset -1, length 2) is outside the data file of 21 bytes"},
		{"negative_length", "", dataIdxEntries(1, -2), "invalid index file: index entry 1 (offset 1, length -2) is outside the data file of 21 bytes"},
		{"overflow", "", dataIdxEntries(9223372036854775807, 9223372036854775807), "invalid index file: index entry 1 (offset 9223372036854775807, length 9223372036854775807) is outside the data file of 21 bytes"},
		{"units", "&totalUnits=3", dataIdxEntries(0, 1, 1, 1), "totalUnits 3 does not match the 2 entries in the index file"},
		{"units_bad", "&totalUnits=x", dataIdxEntries(0, 1), `Could not parse totalUnits: strconv.ParseInt: parsing "x": invalid syntax`},
	}
	for _, c := range bad {
		rep := dataIdxUpload(t, id, c.name, c.query, user1Auth, c.idx)
		assert.Equal(t, http.StatusBadRequest, rep.Status, c.name)
		assert.Equal(t, []string{c.msg}, rep.Errors, c.name)
	}

	names := []struct{ name, msg string }{
		{strings.Repeat("x", 65), `invalid index name "` + strings.Repeat("x", 65) + `", it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..`},
		{"a%20b", `invalid index name "a b", it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..`},
		{"a$b", `invalid index name "a$b", it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..`},
		{"size", "size is a reserved index name"},
		{"line", "line is a reserved index name"},
		{"record", "record is a reserved index name"},
		{"chunkrecord", "chunkrecord is a reserved index name"},
		{"subset", "subset is a reserved index name"},
		{"bai", "bai is a reserved index name"},
		{"column", "column is a reserved index name"},
		{"column3", "column3 is a reserved index name"},
	}
	for _, c := range names {
		rep := dataIdxUpload(t, id, c.name, "", user1Auth, dataIdxEntries(0, 1))
		assert.Equal(t, http.StatusBadRequest, rep.Status, c.name)
		assert.Equal(t, []string{c.msg}, rep.Errors, c.name)
	}

	// nothing was stored by the rejected uploads
	assert.Equal(t, []string{"size"}, nodesB4Keys(nodesB4Sub(t, nodesB4Get(t, id), "indexes")))

	// a client totalUnits that matches the file is accepted; zero-length and whole-file entries are valid
	idx := dataIdxEntries(0, 21, 21, 0, 3, 0)
	rep := dataIdxUpload(t, id, "ok.v1", "&totalUnits=3", user1Auth, idx)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	info := nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "ok.v1")
	assert.Equal(t, json.Number("3"), info["total_units"])
	assert.Equal(t, nodesB4SHA256(idx), info["sha256"])
	assert.Equal(t, true, info["uploaded"])
}

// TestUploadedIndexWriteOnce checks that an uploaded index can only be replaced or deleted by an admin.
func TestUploadedIndexWriteOnce(t *testing.T) {
	content := []byte("0123456789abcdefghij\n")
	id := nodesB4Upload(t, "w.txt", content)
	// user2 gets write access to the node
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/acl/write?users="+user2UUID, user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)

	first := dataIdxEntries(0, 5, 5, 5)
	rep = dataIdxUpload(t, id, "chunks", "", user1Auth, first)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	info := nodesB4Obj(t, rep)
	assert.Equal(t, true, info["uploaded"])
	assert.Equal(t, nodesB4SHA256(first), info["sha256"])
	assert.Equal(t, json.Number("2"), info["total_units"])

	g := nodesB4Do(t, "GET", "/node/"+id+"/index/chunks", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, g.Status)
	got := nodesB4Sub(t, nodesB4Obj(t, g), "chunks")
	assert.Equal(t, []string{"average_unit_size", "created_on", "locked", "sha256", "total_units", "uploaded"}, nodesB4Keys(got))
	assert.Equal(t, nodesB4SHA256(first), got["sha256"])
	assert.Equal(t, true, got["uploaded"])

	second := dataIdxEntries(0, 21)
	writeOnce := []string{"This index was uploaded and can only be replaced or deleted by an admin."}
	for _, auth := range []string{user1Auth, user2Auth} {
		for _, q := range []string{"", "&force_rebuild=1"} {
			rep = dataIdxUpload(t, id, "chunks", q, auth, second)
			assert.Equal(t, http.StatusUnauthorized, rep.Status)
			assert.Equal(t, writeOnce, rep.Errors)
		}
		rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", auth, nil, nil)
		assert.Equal(t, http.StatusUnauthorized, rep.Status)
		assert.Equal(t, writeOnce, rep.Errors)
	}
	// a custom subset index cannot take the name of an uploaded index either
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/index/subset", user1Auth,
		[][2]string{{"parent_index", "chunks"}, {"index_name", "chunks"}}, []nodesB4File{{"subset_indices", "s.txt", []byte("1\n")}})
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) // the subset index is built asynchronously
	n := nodesB4Poll(t, id, func(n map[string]interface{}) bool {
		s, _ := nodesB4Sub2(n, "indexes")["subset"].(map[string]interface{})
		l, _ := s["locked"].(map[string]interface{})
		return l != nil && l["error"] != ""
	})
	// the asynchronous indexer usually cannot read the form any more because the request has already
	// been answered; either way the uploaded index stays unchanged
	assert.Contains(t, []interface{}{
		"chunks is an uploaded index and cannot be replaced by a subset index.",
		"(ParseMultipartForm) reader.NextPart returned: multipart: NextPart: http: invalid Read on closed Body",
	}, nodesB4Sub(t, nodesB4Sub(t, nodesB4Sub(t, n, "indexes"), "subset"), "locked")["error"])
	got = nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "chunks")
	assert.Equal(t, nodesB4SHA256(first), got["sha256"])
	assert.Equal(t, json.Number("2"), got["total_units"])
	code, body := dataIdxGet(t, "/node/"+id+"?download&index=chunks&part=2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "56789", string(body))

	// an admin may replace it (force_rebuild=1) and delete it
	rep = dataIdxUpload(t, id, "chunks", "", adminAuth, second)
	assert.Equal(t, http.StatusBadRequest, rep.Status, "an existing index needs force_rebuild=1")
	rep = dataIdxUpload(t, id, "chunks", "&force_rebuild=1", adminAuth, second)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	got = nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "chunks")
	assert.Equal(t, nodesB4SHA256(second), got["sha256"])
	assert.Equal(t, json.Number("1"), got["total_units"])
	assert.Equal(t, true, got["uploaded"])
	code, body = dataIdxGet(t, "/node/"+id+"?download&index=chunks&part=1")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(content), string(body))

	rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", adminAuth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	assert.NotContains(t, nodesB4Keys(nodesB4Sub(t, nodesB4Get(t, id), "indexes")), "chunks")

	// built indexes stay deletable by writers
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user2Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	nodesB4Poll(t, id, nodesB4HasIndex("line"))
	rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/line", user2Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
}

// TestUploadedIndexRead reads entries of an uploaded index with overlapping and gapped entries and
// builds a subset node from it.
func TestUploadedIndexRead(t *testing.T) {
	content := []byte("The quick brown fox jumps over the lazy dog.\n") // 45 bytes
	id := nodesB4Upload(t, "fox.txt", content)
	type rec struct{ off, n int64 }
	recs := []rec{{0, 9}, {4, 11}, {20, 5}, {16, 14}, {40, 5}, {44, 1}} // overlapping and gapped, not sorted
	var flat []int64
	for _, r := range recs {
		flat = append(flat, r.off, r.n)
	}
	rep := dataIdxUpload(t, id, "chunks", "&indexFormat=array&avgUnitSize=8", user1Auth, dataIdxEntries(flat...))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	info := nodesB4Obj(t, rep)
	assert.Equal(t, json.Number("6"), info["total_units"])
	assert.Equal(t, json.Number("8"), info["average_unit_size"])

	part := func(k int) string { r := recs[k-1]; return string(content[r.off : r.off+r.n]) }
	for k := 1; k <= len(recs); k++ {
		code, body := dataIdxGet(t, fmt.Sprintf("/node/%s?download&index=chunks&part=%d", id, k))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, part(k), string(body), "part %d", k)
	}
	code, body := dataIdxGet(t, "/node/"+id+"?download&index=chunks&part=4&part=2&part=1&part=4")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, part(4)+part(2)+part(1)+part(4), string(body))
	for _, p := range []string{"0", "7", "x"} {
		code, _ = dataIdxGet(t, "/node/"+id+"?download&index=chunks&part="+p)
		assert.Equal(t, http.StatusBadRequest, code, p)
	}

	rep = nodesB4Create(t, [][2]string{{"parent_node", id}, {"parent_index", "chunks"}},
		[]nodesB4File{{"subset_indices", "s.txt", dataIdxSubsetList(2, 3, 5)}})
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	sid := nodesB4ID(t, rep)
	want := part(2) + part(3) + part(5)
	assert.Equal(t, json.Number(fmt.Sprint(len(want))), nodesB4Sub(t, nodesB4Get(t, sid), "file")["size"])
	code, body = dataIdxGet(t, "/node/"+sid+"?download")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, want, string(body))
	code, body = dataIdxGet(t, "/node/"+sid+"?download&index=chunks&part=3&part=1")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, part(5)+part(2), string(body))
}
