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
	"sync"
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

// TestUploadedIndexWriteOnce checks that an uploaded index can only be replaced or deleted by an admin,
// the node owner or a delegate with write access to the node, not by a user who only has write access.
func TestUploadedIndexWriteOnce(t *testing.T) {
	content := []byte("0123456789abcdefghij\n")
	id := nodesB4Upload(t, "w.txt", content)
	// user2 gets write access to the node, the delegate only read access
	delUUID, delAuth := delegateUser(t)
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/acl/write?users="+user2UUID, user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/acl/read?users="+delUUID, user1Auth, nil, nil)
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
	third := dataIdxEntries(0, 1, 1, 1, 2, 1)
	subsetOver := [][2]string{{"parent_index", "chunks"}, {"index_name", "chunks"}}
	writeOnce := []string{"This index was uploaded and can only be replaced or deleted by an admin, the node owner or a delegate with write access to the node."}
	subsetOnce := []string{"chunks is an uploaded index and can only be replaced by an admin, the node owner or a delegate with write access to the node."}
	// a user with write access only may not replace or delete it, nor take its name for a custom subset index
	for _, q := range []string{"", "&force_rebuild=1"} {
		rep = dataIdxUpload(t, id, "chunks", q, user2Auth, second)
		assert.Equal(t, http.StatusUnauthorized, rep.Status)
		assert.Equal(t, writeOnce, rep.Errors)
	}
	rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", user2Auth, nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	assert.Equal(t, writeOnce, rep.Errors)
	rep = dataIdxPutSubset(t, id, user2Auth, subsetOver, []byte("1\n"))
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	assert.Equal(t, subsetOnce, rep.Errors)
	// a delegate without write access to the node gets nothing
	rep = dataIdxUpload(t, id, "chunks", "&force_rebuild=1", delAuth, second)
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", delAuth, nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	rep = dataIdxPutSubset(t, id, delAuth, subsetOver, []byte("1\n"))
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	n := nodesB4Get(t, id)
	assert.Equal(t, []string{"chunks", "size"}, nodesB4Keys(nodesB4Sub(t, n, "indexes")), "no subset build was started")
	got = nodesB4Sub(t, nodesB4Sub(t, n, "indexes"), "chunks")
	assert.Equal(t, nodesB4SHA256(first), got["sha256"])
	assert.Equal(t, json.Number("2"), got["total_units"])
	code, body := dataIdxGet(t, "/node/"+id+"?download&index=chunks&part=2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "56789", string(body))

	// the owner may replace it (force_rebuild=1)
	rep = dataIdxUpload(t, id, "chunks", "", user1Auth, second)
	assert.Equal(t, http.StatusBadRequest, rep.Status, "an existing index needs force_rebuild=1")
	rep = dataIdxUpload(t, id, "chunks", "&force_rebuild=1", user1Auth, second)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	got = nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "chunks")
	assert.Equal(t, nodesB4SHA256(second), got["sha256"])
	assert.Equal(t, json.Number("1"), got["total_units"])
	assert.Equal(t, true, got["uploaded"])

	// a delegate with write access may replace it too
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/acl/write?users="+delUUID, user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	rep = dataIdxUpload(t, id, "chunks", "", delAuth, third)
	assert.Equal(t, http.StatusBadRequest, rep.Status, "an existing index needs force_rebuild=1")
	rep = dataIdxUpload(t, id, "chunks", "&force_rebuild=1", delAuth, third)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	got = nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "chunks")
	assert.Equal(t, nodesB4SHA256(third), got["sha256"])
	assert.Equal(t, json.Number("3"), got["total_units"])
	assert.Equal(t, true, got["uploaded"])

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

	// the owner and a delegate with write access may delete it; any writer may upload a new name
	for _, auth := range []string{user1Auth, delAuth} {
		rep = dataIdxUpload(t, id, "chunks", "", user2Auth, first)
		assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
		rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", user2Auth, nil, nil)
		assert.Equal(t, http.StatusUnauthorized, rep.Status)
		rep = nodesB4Do(t, "DELETE", "/node/"+id+"/index/chunks", auth, nil, nil)
		assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
		assert.NotContains(t, nodesB4Keys(nodesB4Sub(t, nodesB4Get(t, id), "indexes")), "chunks")
	}

	// the owner and a delegate with write access may take the name for a custom subset index
	rep = dataIdxUpload(t, id, "base", "", user1Auth, first)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	for _, auth := range []string{user1Auth, delAuth} {
		q := ""
		if _, has := nodesB4Sub(t, nodesB4Get(t, id), "indexes")["chunks"]; has {
			q = "&force_rebuild=1"
		}
		rep = dataIdxUpload(t, id, "chunks", q, user1Auth, first)
		assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
		rep = dataIdxPutSubset(t, id, auth, [][2]string{{"parent_index", "base"}, {"index_name", "chunks"}}, []byte("2\n"))
		assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
		got = nodesB4Sub(t, nodesB4Sub(t, nodesB4Poll(t, id, dataIdxSubsetDone("chunks", "1")), "indexes"), "chunks")
		assert.Nil(t, got["uploaded"])
		assert.Nil(t, got["sha256"])
		code, body = dataIdxGet(t, "/node/"+id+"?download&index=chunks&part=1")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "56789", string(body))
	}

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

// dataIdxPutSubset PUTs /node/{id}/index/subset with the form fields and, unless nil, a subset_indices file.
func dataIdxPutSubset(t *testing.T, id, auth string, fields [][2]string, indices []byte) nodesB4Reply {
	t.Helper()
	var files []nodesB4File
	if indices != nil {
		files = []nodesB4File{{"subset_indices", "s.txt", indices}}
	}
	return nodesB4Do(t, "PUT", "/node/"+id+"/index/subset", auth, fields, files)
}

// dataIdxSubsetDone reports whether index name has units entries and no subset build is pending.
func dataIdxSubsetDone(name, units string) func(n map[string]interface{}) bool {
	return func(n map[string]interface{}) bool {
		idx := nodesB4Sub2(n, "indexes")
		i, ok := idx[name].(map[string]interface{})
		_, pending := idx["subset"]
		return ok && !pending && i["total_units"] == json.Number(units)
	}
}

// TestSubsetIndexPut builds custom subset indexes with PUT /node/{id}/index/subset and reads through them.
func TestSubsetIndexPut(t *testing.T) {
	lines := dataIdxLines()
	content := dataIdxPick(lines, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20)
	id := nodesB4Upload(t, "lines.jsonl", content)
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	nodesB4Poll(t, id, nodesB4HasIndex("line"))

	// the form is checked before the request is answered
	one := dataIdxSubsetList(1)
	for _, c := range []struct {
		fields  [][2]string
		indices []byte
		msg     string
	}{
		{[][2]string{{"index_name", "picked"}}, one, "Index type subset requires parent_index param."},
		{[][2]string{{"parent_index", "record"}, {"index_name", "picked"}}, one, "Node " + id + " does not have index of type record."},
		{[][2]string{{"parent_index", "line"}}, one, "Index type subset requires index_name param."},
		{[][2]string{{"parent_index", "line"}, {"index_name", "line"}}, one, "line is a reserved index name and cannot be used to create a custom subset index."},
		{[][2]string{{"parent_index", "line"}, {"index_name", "column2"}}, one, "column2 is a reserved index name"},
		{[][2]string{{"parent_index", "line"}, {"index_name", "a/b"}}, one, `invalid index name "a/b", it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..`},
		{[][2]string{{"parent_index", "line"}, {"index_name", "picked"}}, nil, "Index type subset requires subset_indices file."},
	} {
		rep = dataIdxPutSubset(t, id, user1Auth, c.fields, c.indices)
		assert.Equal(t, http.StatusBadRequest, rep.Status, c.msg)
		assert.Equal(t, []string{c.msg}, rep.Errors)
	}
	assert.Equal(t, []string{"line", "size"}, nodesB4Keys(nodesB4Sub(t, nodesB4Get(t, id), "indexes")))

	// lines 2,5,8,20 as index "picked"
	sel := []int{2, 5, 8, 20}
	rep = dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "line"}, {"index_name", "picked"}}, dataIdxSubsetList(sel...))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	idx := nodesB4Sub(t, nodesB4Poll(t, id, dataIdxSubsetDone("picked", "4")), "indexes")
	assert.Equal(t, []string{"line", "picked", "size"}, nodesB4Keys(idx))
	picked := nodesB4Sub(t, idx, "picked")
	assert.Equal(t, json.Number(fmt.Sprint(len(dataIdxPick(lines, sel...))/len(sel))), picked["average_unit_size"])
	assert.Nil(t, picked["uploaded"])
	for k, p := range sel {
		code, body := dataIdxGet(t, fmt.Sprintf("/node/%s?download&index=picked&part=%d", id, k+1))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, lines[p-1], string(body), "part %d", k+1)
	}
	code, body := dataIdxGet(t, "/node/"+id+"?download&index=picked&part=4&part=1-2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, 20, 2, 5)), string(body))

	// a built subset index is replaced by a new build of the same name, and can be a parent itself
	rep = dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "line"}, {"index_name", "picked"}}, dataIdxSubsetList(1, 3))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	nodesB4Poll(t, id, dataIdxSubsetDone("picked", "2"))
	rep = dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "picked"}, {"index_name", "picked.2"}}, dataIdxSubsetList(2))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	nodesB4Poll(t, id, dataIdxSubsetDone("picked.2", "1"))
	code, body = dataIdxGet(t, "/node/"+id+"?download&index=picked&part=1&part=2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(dataIdxPick(lines, 1, 3)), string(body))
	code, body = dataIdxGet(t, "/node/"+id+"?download&index=picked.2&part=1")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, lines[2], string(body))

	// an admin may replace an uploaded index by a subset index, a user with write access only may not; the result is a built index
	rep = dataIdxUpload(t, id, "up", "", user1Auth, dataIdxEntries(0, 1, 1, 1))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/acl/write?users="+user2UUID, user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	rep = dataIdxPutSubset(t, id, user2Auth, [][2]string{{"parent_index", "line"}, {"index_name", "up"}}, dataIdxSubsetList(4))
	assert.Equal(t, http.StatusUnauthorized, rep.Status)
	assert.Equal(t, []string{"up is an uploaded index and can only be replaced by an admin, the node owner or a delegate with write access to the node."}, rep.Errors)
	rep = dataIdxPutSubset(t, id, adminAuth, [][2]string{{"parent_index", "line"}, {"index_name", "up"}}, dataIdxSubsetList(4))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	up := nodesB4Sub(t, nodesB4Sub(t, nodesB4Poll(t, id, dataIdxSubsetDone("up", "1")), "indexes"), "up")
	assert.Nil(t, up["uploaded"])
	assert.Nil(t, up["sha256"])
	code, body = dataIdxGet(t, "/node/"+id+"?download&index=up&part=1")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, lines[3], string(body))

	// errors found while building are reported on the pending subset entry; the index stays as it was
	rep = dataIdxPutSubset(t, id, user1Auth, [][2]string{{"parent_index", "line"}, {"index_name", "picked"}}, dataIdxSubsetList(99))
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	n := nodesB4Poll(t, id, func(n map[string]interface{}) bool {
		s, _ := nodesB4Sub2(n, "indexes")["subset"].(map[string]interface{})
		l, _ := s["locked"].(map[string]interface{})
		return l != nil && l["error"] != ""
	})
	idx = nodesB4Sub(t, n, "indexes")
	assert.Equal(t, "Subset index: 99 does not exist in parent index file.", nodesB4Sub(t, nodesB4Sub(t, idx, "subset"), "locked")["error"])
	assert.Equal(t, json.Number("2"), nodesB4Sub(t, idx, "picked")["total_units"])
	code, body = dataIdxGet(t, "/node/"+id+"?download&index=picked&part=2")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, lines[2], string(body))
}

// TestUploadedIndexConcurrent sends index uploads to one node at the same time. Each request checks
// and saves the node as stored while it holds the node lock: no upload drops the entry of another,
// and of several uploads of one name exactly one succeeds.
func TestUploadedIndexConcurrent(t *testing.T) {
	content := []byte("0123456789abcdefghij\n")
	id := nodesB4Upload(t, "c.txt", content)
	const k = 8
	run := func(name func(i int) string) []nodesB4Reply {
		reps := make([]nodesB4Reply, k)
		var wg sync.WaitGroup
		for i := 0; i < k; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				reps[i] = dataIdxUpload(t, id, name(i), "", user1Auth, dataIdxEntries(0, int64(i+1)))
			}(i)
		}
		wg.Wait()
		return reps
	}

	reps := run(func(i int) string { return fmt.Sprintf("c%d", i) })
	want := []string{}
	for i, rep := range reps {
		assert.Equal(t, http.StatusOK, rep.Status, "c%d: %v", i, rep.Errors)
		want = append(want, fmt.Sprintf("c%d", i))
	}
	idx := nodesB4Sub(t, nodesB4Get(t, id), "indexes")
	assert.Equal(t, append(want, "size"), nodesB4Keys(idx))
	for i := 0; i < k; i++ {
		name := fmt.Sprintf("c%d", i)
		assert.Equal(t, nodesB4SHA256(dataIdxEntries(0, int64(i+1))), nodesB4Sub2(idx, name)["sha256"], name)
		code, body := dataIdxGet(t, "/node/"+id+"?download&index="+name+"&part=1")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, string(content[:i+1]), string(body), name)
	}

	reps = run(func(int) string { return "same" })
	winner := -1
	for i, rep := range reps {
		if rep.Status == http.StatusOK {
			assert.Equal(t, -1, winner, "more than one upload of the same name succeeded")
			winner = i
			continue
		}
		// the uploads are sent by the node owner, who may replace the index but did not ask for it
		assert.Equal(t, http.StatusBadRequest, rep.Status)
		assert.Equal(t, []string{"This index already exists, please add the parameter 'force_rebuild=1' to force a rebuild of the existing index."}, rep.Errors)
	}
	if !assert.NotEqual(t, -1, winner, "no upload succeeded") {
		return
	}
	same := nodesB4Sub(t, nodesB4Sub(t, nodesB4Get(t, id), "indexes"), "same")
	assert.Equal(t, nodesB4SHA256(dataIdxEntries(0, int64(winner+1))), same["sha256"])
	code, body := dataIdxGet(t, "/node/"+id+"?download&index=same&part=1")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, string(content[:winner+1]), string(body))
}

// A column index is built in the background; the server must stay up and the
// index must appear as "column<N>".
func TestColumnIndexPut(t *testing.T) {
	id := nodesB4Upload(t, "table.tsv", []byte("a\t1\nb\t2\na\t3\n"))
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/column?number=1", user1Auth, nil, nil)
	if !assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors) {
		return
	}
	nodesB4Poll(t, id, nodesB4HasIndex("column1"))
	status, _ := dataIdxGet(t, "/node/"+id)
	assert.Equal(t, http.StatusOK, status, "server must still answer")
}
