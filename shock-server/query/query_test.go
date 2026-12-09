package query

import (
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type M = map[string]interface{}
type A = []map[string]interface{}

func mustTime(t *testing.T, layout, s string) time.Time {
	t.Helper()
	tm, err := time.Parse(layout, s)
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

// renderOne compiles a single attribute value in query mode and returns the
// rendered element of the top-level $and.
func renderOne(t *testing.T, value string) (M, error) {
	t.Helper()
	q, err := Compile(ModeQuery, url.Values{"query": {""}, "k": {value}})
	if err != nil {
		return nil, err
	}
	f, _ := Render(q)
	and, ok := f["$and"].(A)
	if !ok || len(and) != 1 {
		t.Fatalf("value %q: want top-level $and with one element, got %#v", value, f)
	}
	return and[0], nil
}

func TestCompileValues(t *testing.T) {
	const k = "attributes.k"
	d := func(s string) time.Time { return mustTime(t, shortDateForm, s) }
	l := func(s string) time.Time { return mustTime(t, longDateForm, s) }
	tests := []struct {
		name  string
		value string
		want  M
	}{
		// empty value
		{"empty is exists", "", M{k: M{"$exists": true}}},
		// plain strings
		{"string eq", "abc", M{k: "abc"}},
		{"string ne", "!abc", M{k: M{"$ne": "abc"}}},
		{"double bang strips one", "!!abc", M{k: M{"$ne": "!abc"}}},
		{"bool-looking is string", "true", M{k: "true"}},
		{"float is string", "5.5", M{k: "5.5"}},
		{"date outside range is string", "2020-01-01", M{k: "2020-01-01"}},
		{"interior star is literal eq", "a*b", M{k: "a*b"}},
		{"int overflow is string", "99999999999999999999", M{k: "99999999999999999999"}},
		{"bracket without semicolon is string", "[abc]", M{k: "[abc]"}},
		// numbers: string OR number
		{"int", "5", M{"$or": A{{k: "5"}, {k: 5}}}},
		{"negative int", "-5", M{"$or": A{{k: "-5"}, {k: -5}}}},
		{"plus int", "+5", M{"$or": A{{k: "+5"}, {k: 5}}}},
		{"leading zero int", "007", M{"$or": A{{k: "007"}, {k: 7}}}},
		{"not int", "!5", M{"$and": A{{k: M{"$ne": "5"}}, {k: M{"$ne": 5}}}}},
		{"not negative int", "!-5", M{"$and": A{{k: M{"$ne": "-5"}}, {k: M{"$ne": -5}}}}},
		{"double bang int is string ne", "!!5", M{k: M{"$ne": "!5"}}},
		// null
		{"null", "null", M{"$or": A{{k: "null"}, {k: nil}}}},
		{"not null", "!null", M{"$and": A{{k: M{"$ne": "null"}}, {k: M{"$ne": nil}}}}},
		{"NULL is a string", "NULL", M{k: "NULL"}},
		// ranges
		{"range [ ]", "[1;5]", M{"$and": A{{k: M{"$gte": 1}}, {k: M{"$lte": 5}}}}},
		{"range ] [", "]1;5[", M{"$and": A{{k: M{"$gt": 1}}, {k: M{"$lt": 5}}}}},
		{"range [ [", "[1;5[", M{"$and": A{{k: M{"$gte": 1}}, {k: M{"$lt": 5}}}}},
		{"range ] ]", "]1;5]", M{"$and": A{{k: M{"$gt": 1}}, {k: M{"$lte": 5}}}}},
		{"not range [ ]", "![1;5]", M{"$or": A{{k: M{"$lt": 1}}, {k: M{"$gt": 5}}}}},
		{"not range ] [", "!]1;5[", M{"$or": A{{k: M{"$lte": 1}}, {k: M{"$gte": 5}}}}},
		{"not range [ [", "![1;5[", M{"$or": A{{k: M{"$lt": 1}}, {k: M{"$gte": 5}}}}},
		{"not range ] ]", "!]1;5]", M{"$or": A{{k: M{"$lte": 1}}, {k: M{"$gt": 5}}}}},
		{"string range", "[a;m]", M{"$and": A{{k: M{"$gte": "a"}}, {k: M{"$lte": "m"}}}}},
		{"float bound stays string", "[1.5;3]", M{"$and": A{{k: M{"$gte": "1.5"}}, {k: M{"$lte": 3}}}}},
		{"short dates", "[2020-01-01;2020-12-31]",
			M{"$and": A{{k: M{"$gte": d("2020-01-01")}}, {k: M{"$lte": d("2020-12-31")}}}}},
		{"long dates", "]2020-01-01T00:00:00-05:00;2020-01-02T10:30:00+02:00[",
			M{"$and": A{{k: M{"$gt": l("2020-01-01T00:00:00-05:00")}}, {k: M{"$lt": l("2020-01-02T10:30:00+02:00")}}}}},
		{"Z date stays string", "[2020-01-01T00:00:00Z;2020-02-01]",
			M{"$and": A{{k: M{"$gte": "2020-01-01T00:00:00Z"}}, {k: M{"$lte": d("2020-02-01")}}}}},
		// an empty bound is an open end (intended change: it was the string "")
		{"empty upper bound", "[1;]", M{k: M{"$gte": 1}}},
		{"empty lower bound", "[;5]", M{k: M{"$lte": 5}}},
		{"empty upper bound exclusive", "]2020;[", M{k: M{"$gt": 2020}}},
		{"empty lower bound exclusive", "];2020[", M{k: M{"$lt": 2020}}},
		{"empty upper bound date", "[2020-01-01;]", M{k: M{"$gte": d("2020-01-01")}}},
		{"empty lower bound string", "[;m]", M{k: M{"$lte": "m"}}},
		{"empty upper bound float stays string", "[1.5;]", M{k: M{"$gte": "1.5"}}},
		{"not empty upper bound", "![1;]", M{k: M{"$lt": 1}}},
		{"not empty upper bound exclusive", "!]1;]", M{k: M{"$lte": 1}}},
		{"not empty lower bound", "![;5]", M{k: M{"$gt": 5}}},
		{"not empty lower bound exclusive", "![;5[", M{k: M{"$gte": 5}}},
		{"greedy split empty upper", "[a;b;]", M{k: M{"$gte": "a;b"}}},
		// CURRENT BEHAVIOUR (mirrored): the range splits at the last ';'.
		{"greedy split", "[a;b;c]", M{"$and": A{{k: M{"$gte": "a;b"}}, {k: M{"$lte": "c"}}}}},
		{"range beats wildcard", "[a*;b*]", M{"$and": A{{k: M{"$gte": "a*"}}, {k: M{"$lte": "b*"}}}}},
		// wildcards (no metacharacters: same regex as parseOption)
		{"prefix", "abc*", M{k: M{"$regex": "^abc"}}},
		{"suffix", "*abc", M{k: M{"$regex": "abc$"}}},
		{"contains", "*abc*", M{k: M{"$regex": "abc"}}},
		{"not prefix", "!abc*", M{k: M{"$regex": "^(?!abc).*$"}}},
		{"not suffix", "!*abc", M{k: M{"$regex": "^.*(?<!abc)$"}}},
		{"not contains", "!*abc*", M{k: M{"$regex": "^((?!abc).)*$"}}},
		{"double star matches any string", "**", M{k: M{"$regex": ""}}},
		{"not double star", "!**", M{k: M{"$regex": "^((?!).)*$"}}},
		{"numeric prefix", "12*", M{k: M{"$regex": "^12"}}},
		// wildcards with metacharacters: escaped (intended change)
		{"escaped prefix", "a.b(c)*", M{k: M{"$regex": `^a\.b\(c\)`}}},
		{"escaped suffix", "*a+b?", M{k: M{"$regex": `a\+b\?$`}}},
		{"escaped contains", "*[x]|^$*", M{k: M{"$regex": `\[x\]\|\^\$`}}},
		{"escaped not prefix", "!a.c*", M{k: M{"$regex": `^(?!a\.c).*$`}}},
		{"escaped not suffix", "!*.txt", M{k: M{"$regex": `^.*(?<!\.txt)$`}}},
		{"escaped not contains", "!*a{2}*", M{k: M{"$regex": `^((?!a\{2\}).)*$`}}},
		{"interior star literal", "a*b*", M{k: M{"$regex": `^a\*b`}}},
		{"extra leading star literal", "**abc", M{k: M{"$regex": `\*abc$`}}},
		{"dot star literal", "*.*", M{k: M{"$regex": `\.`}}},
		{"backslash literal", `*a\d*`, M{k: M{"$regex": `a\\d`}}},
		{"unicode untouched", "größe*", M{k: M{"$regex": "^größe"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderOne(t, tc.value)
			if err != nil {
				t.Fatalf("value %q: unexpected error %v", tc.value, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("value %q:\n got  %#v\n want %#v", tc.value, got, tc.want)
			}
		})
	}
}

func TestCompileValueAST(t *testing.T) {
	q, err := Compile(ModeQuery, url.Values{"query": {""}, "k": {"!*a.b"}})
	if err != nil {
		t.Fatal(err)
	}
	want := And{Cond{Field: "attributes.k", Op: OpNotLike, Like: Like{Literal: "a.b", Match: MatchSuffix}}}
	if !reflect.DeepEqual(q.Filter, Filter(want)) {
		t.Errorf("got %#v, want %#v", q.Filter, want)
	}
}

func TestCompileValueErrors(t *testing.T) {
	tests := []struct{ name, value, msg string }{
		// CURRENT BEHAVIOUR (possible bug): parseOption panics on these three.
		{"bare bang", "!", "negation without a value"},
		{"bare star", "*", "wildcard without a value"},
		{"bang star", "!*", "wildcard without a value"},
		{"long wildcard", strings.Repeat("a", MaxWildcardLen) + "*", "longer than"},
		{"long negated wildcard", "!*" + strings.Repeat("a", MaxWildcardLen-1), "longer than"},
		// would render a regex MongoDB refuses to compile
		{"nul in wildcard", "a\x00b*", "valid UTF-8 without NUL"},
		{"invalid utf8 in wildcard", "*\xffab", "valid UTF-8 without NUL"},
		{"invalid utf8 in negated wildcard", "!*a\xc3*", "valid UTF-8 without NUL"},
		{"range without bounds", "[;]", "range without bounds"},
		{"exclusive range without bounds", "];[", "range without bounds"},
		{"not range without bounds", "![;]", "range without bounds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := renderOne(t, tc.value)
			if err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("value %.20q...: want ErrInvalid containing %q, got %v", tc.value, tc.msg, err)
			}
		})
	}
	// boundary: exactly MaxWildcardLen bytes is accepted
	v := strings.Repeat("a", MaxWildcardLen-1) + "*"
	if _, err := renderOne(t, v); err != nil {
		t.Errorf("%d-byte wildcard rejected: %v", len(v), err)
	}
	// non-wildcard values are not length-limited (unchanged behaviour)
	v = strings.Repeat("a", 10*MaxWildcardLen)
	if _, err := renderOne(t, v); err != nil {
		t.Errorf("long plain value rejected: %v", err)
	}
}

func TestCompileMultiValueAndKeys(t *testing.T) {
	q, err := Compile(ModeQuery, url.Values{
		"query": {""},
		"b":     {"1", "x*", ""},
		"a":     {"foo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f, _ := Render(q)
	want := M{"$and": A{
		{"attributes.a": "foo"},
		{"$or": A{{"attributes.b": "1"}, {"attributes.b": 1}}},
		{"attributes.b": M{"$regex": "^x"}},
		{"attributes.b": M{"$exists": true}},
	}}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("got  %#v\nwant %#v", f, want)
	}
}

func TestCompileQueryNodeFields(t *testing.T) {
	q, err := Compile(ModeQueryNode, url.Values{
		"querynode":         {""},
		"file.size":         {"10"},
		"file.checksum.md5": {"abc"},
		"type":              {"!metadata"},
		"created_on":        {"[2020-01-01;2021-01-01["},
		"tags":              {""},
	})
	if err != nil {
		t.Fatal(err)
	}
	f, _ := Render(q)
	want := M{"$and": A{
		{"$and": A{
			{"created_on": M{"$gte": mustTime(t, shortDateForm, "2020-01-01")}},
			{"created_on": M{"$lt": mustTime(t, shortDateForm, "2021-01-01")}},
		}},
		{"file.checksum.md5": "abc"},
		{"$or": A{{"file.size": "10"}, {"file.size": 10}}},
		{"tags": M{"$exists": true}},
		{"type": M{"$ne": "metadata"}},
	}}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("got  %#v\nwant %#v", f, want)
	}
}

func TestReservedParams(t *testing.T) {
	common := url.Values{
		"limit": {"5"}, "offset": {"1"}, "order": {"x"}, "direction": {"asc"}, "distinct": {"x"},
		"download_url": {""}, "file_name": {"f"}, "archive": {"zip"},
	}
	acl := []string{"owner", "read", "write", "delete", "public_owner", "public_read", "public_write", "public_delete"}

	// query mode: the common list is reserved; ACL names and "querynode" are attributes
	p := url.Values{"query": {""}}
	for k, v := range common {
		p[k] = v
	}
	q, err := Compile(ModeQuery, p)
	if err != nil {
		t.Fatal(err)
	}
	if q.Filter != nil {
		t.Errorf("query mode: reserved params produced filter %#v", q.Filter)
	}
	for _, k := range append([]string{"querynode"}, acl...) {
		q, err := Compile(ModeQuery, url.Values{"query": {""}, k: {"v"}})
		if err != nil {
			t.Fatal(err)
		}
		f, _ := Render(q)
		want := M{"$and": A{{"attributes." + k: "v"}}}
		if !reflect.DeepEqual(f, want) {
			t.Errorf("query mode %s: got %#v want %#v", k, f, want)
		}
		if !q.ACL.Empty() {
			t.Errorf("query mode %s: ACL params parsed: %#v", k, q.ACL)
		}
	}

	// querynode mode: common list + ACL params reserved
	p = url.Values{"querynode": {""}}
	for k, v := range common {
		p[k] = v
	}
	p.Set("order", "type")
	for _, k := range acl {
		p[k] = []string{"u"}
	}
	q, err = Compile(ModeQueryNode, p)
	if err != nil {
		t.Fatal(err)
	}
	if q.Filter != nil {
		t.Errorf("querynode mode: reserved params produced filter %#v", q.Filter)
	}

	// no mode: nothing is a filter, ACL ignored
	q, err = Compile(ModeNone, url.Values{"foo": {"bar"}, "$where": {"1"}, "owner": {"u"}})
	if err != nil {
		t.Fatal(err)
	}
	if q.Filter != nil || !q.ACL.Empty() {
		t.Errorf("mode none: got filter %#v acl %#v", q.Filter, q.ACL)
	}
}

func TestFieldAllowlist(t *testing.T) {
	queryOK := []string{"a", "a-b", "0a", "_x", "a.b.c", "A_9", "querynode", "file.path", "é", "名前", "größe.ü",
		"नाम", "gro\u0308ße", "ชื่อ", "বাংলা"} // combining marks after the first character
	queryBad := []string{"", "\u0308a", "\u093eनाम", "$where", "a..b", ".a", "a.", "a b", "a$b", "-a", "a/b", "a\x00", "\xff", "a\u200bb", "＄where"}
	for _, k := range queryOK {
		if _, err := Compile(ModeQuery, url.Values{"query": {""}, k: {"v"}}); err != nil {
			t.Errorf("query mode key %q rejected: %v", k, err)
		}
	}
	for _, k := range queryBad {
		_, err := Compile(ModeQuery, url.Values{"query": {""}, k: {"v"}})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("query mode key %q: want ErrInvalid, got %v", k, err)
		}
	}

	nodeOK := []string{"id", "version", "type", "tags", "priority", "created_on", "last_modified",
		"expiration", "file.name", "file.size", "file.format", "file.virtual", "file.created_on",
		"file.checksum.md5", "file.checksum.sha256", "attributes.x", "attributes.x.y-z",
		"linkage.ids", "linkage.relation", "locations.id", "locations.stored", "attributes.नाम"}
	nodeBad := []string{"", "$where", "$or", "file.path", "file", "file.checksum", "file.virtual_parts",
		"revisions.x", "revisions", "acl", "acl.read", "acl.owner", "subset.parent.id", "indexes.x",
		"version_parts.x", "parts", "restore", "id.x", "attributes", "attributes.", "attributes..x",
		"attributes.$where", "a..b", "linkage", "locations", "Type", "_id"}
	for _, k := range nodeOK {
		if err := ValidateField(k); err != nil {
			t.Errorf("querynode field %q rejected: %v", k, err)
		}
		if _, err := Compile(ModeQueryNode, url.Values{"querynode": {""}, k: {"v"}}); err != nil {
			t.Errorf("querynode key %q rejected: %v", k, err)
		}
	}
	for _, k := range nodeBad {
		_, err := Compile(ModeQueryNode, url.Values{"querynode": {""}, k: {"v"}})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("querynode key %q: want ErrInvalid, got %v", k, err)
		}
		// empty value (exists) is validated too
		_, err = Compile(ModeQueryNode, url.Values{"querynode": {""}, k: {""}})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("querynode key %q (exists): want ErrInvalid, got %v", k, err)
		}
	}
	_, err := Compile(ModeQueryNode, url.Values{"querynode": {""}, "file.path": {"x"}})
	if err == nil || !strings.Contains(err.Error(), `"file.path" is not queryable`) {
		t.Errorf("unclear error for file.path: %v", err)
	}
}

func TestSortAndPaging(t *testing.T) {
	tests := []struct {
		name   string
		mode   string
		params url.Values
		order  []SortKey
		limit  int
		offset int
	}{
		{"defaults", ModeNone, url.Values{}, []SortKey{{"created_on", -1}}, 25, 0},
		{"defaults query", ModeQuery, url.Values{"query": {""}}, []SortKey{{"created_on", -1}}, 25, 0},
		{"query order is attribute", ModeQuery, url.Values{"query": {""}, "order": {"name"}},
			[]SortKey{{"attributes.name", -1}}, 25, 0},
		{"querynode order asc", ModeQueryNode, url.Values{"querynode": {""}, "order": {"file.size"}, "direction": {"asc"}},
			[]SortKey{{"file.size", 1}}, 25, 0},
		{"no mode order", ModeNone, url.Values{"order": {"attributes.x"}, "direction": {"desc"}},
			[]SortKey{{"attributes.x", -1}}, 25, 0},
		{"first order value wins", ModeNone, url.Values{"order": {"type", "id"}}, []SortKey{{"type", -1}}, 25, 0},
		{"limit", ModeNone, url.Values{"limit": {"10"}}, []SortKey{{"created_on", -1}}, 10, 0},
		{"limit max", ModeNone, url.Values{"limit": {"1000"}}, []SortKey{{"created_on", -1}}, 1000, 0},
		{"limit clamped", ModeNone, url.Values{"limit": {"1001"}}, []SortKey{{"created_on", -1}}, 1000, 0},
		{"limit huge clamped", ModeNone, url.Values{"limit": {"1000000000"}}, []SortKey{{"created_on", -1}}, 1000, 0},
		{"limit 0 means max", ModeNone, url.Values{"limit": {"0"}}, []SortKey{{"created_on", -1}}, 1000, 0},
		{"offset", ModeNone, url.Values{"offset": {"50"}}, []SortKey{{"created_on", -1}}, 25, 50},
		{"offset 0", ModeNone, url.Values{"offset": {"0"}}, []SortKey{{"created_on", -1}}, 25, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, err := Compile(tc.mode, tc.params)
			if err != nil {
				t.Fatal(err)
			}
			_, s := Render(q)
			if !reflect.DeepEqual(s, tc.order) || q.Limit != tc.limit || q.Offset != tc.offset {
				t.Errorf("got sort %v limit %d offset %d; want %v %d %d", s, q.Limit, q.Offset, tc.order, tc.limit, tc.offset)
			}
		})
	}

	bad := []struct {
		name   string
		mode   string
		params url.Values
	}{
		{"query order invalid", ModeQuery, url.Values{"query": {""}, "order": {"a..b"}}},
		{"query order empty", ModeQuery, url.Values{"query": {""}, "order": {""}}},
		{"query order operator", ModeQuery, url.Values{"query": {""}, "order": {"$natural"}}},
		{"querynode order hidden", ModeQueryNode, url.Values{"querynode": {""}, "order": {"file.path"}}},
		{"querynode order acl", ModeQueryNode, url.Values{"querynode": {""}, "order": {"acl.owner"}}},
		{"no mode order empty", ModeNone, url.Values{"order": {""}}},
		{"no mode order natural", ModeNone, url.Values{"order": {"$natural"}}},
		{"direction upper", ModeNone, url.Values{"direction": {"ASC"}}},
		{"direction empty", ModeNone, url.Values{"direction": {""}}},
		{"direction other", ModeNone, url.Values{"direction": {"descending"}}},
		{"limit negative", ModeNone, url.Values{"limit": {"-1"}}},
		{"limit text", ModeNone, url.Values{"limit": {"ten"}}},
		{"limit empty", ModeNone, url.Values{"limit": {""}}},
		{"limit float", ModeNone, url.Values{"limit": {"2.5"}}},
		{"offset negative", ModeNone, url.Values{"offset": {"-1"}}},
		{"offset text", ModeNone, url.Values{"offset": {"x"}}},
		{"unknown mode", "querysomething", url.Values{}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Compile(tc.mode, tc.params); !errors.Is(err, ErrInvalid) {
				t.Errorf("want ErrInvalid, got %v", err)
			}
		})
	}

	if got := (SortKey{"created_on", -1}).String(); got != "-created_on" {
		t.Errorf("SortKey.String desc = %q", got)
	}
	if got := (SortKey{"file.size", 1}).String(); got != "file.size" {
		t.Errorf("SortKey.String asc = %q", got)
	}
}

func TestACLParams(t *testing.T) {
	const uuid = "0b4a7e5c-2a52-4a2b-9f42-4c3d7e5e6f70"
	q, err := Compile(ModeQueryNode, url.Values{
		"querynode":     {""},
		"owner":         {"alice," + uuid, "ignored"},
		"read":          {""},
		"public_read":   {"false"},
		"public_delete": {""},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := ACLParams{
		Owner:        []string{"alice", uuid},
		Read:         []string{""},
		PublicRead:   true,
		PublicDelete: true,
	}
	if !reflect.DeepEqual(q.ACL, want) {
		t.Fatalf("ACL got %#v want %#v", q.ACL, want)
	}
	if q.Filter != nil {
		t.Errorf("ACL params produced option filter %#v", q.Filter)
	}

	resolve := func(s string) (string, error) {
		if s == "alice" {
			return "alice-uuid", nil
		}
		if s == "" {
			return "", errors.New("user not found")
		}
		return s, nil
	}
	if _, err := q.ACL.Filter(resolve); err == nil || err.Error() != "user not found" {
		t.Errorf("resolver error not propagated: %v", err)
	}

	acl := q.ACL
	acl.Read = []string{"bob"}
	acl.Write = []string{uuid}
	f, err := acl.Filter(resolve)
	if err != nil {
		t.Fatal(err)
	}
	wantMap := M{"$and": A{
		{"acl.owner": "alice-uuid"},
		{"acl.owner": uuid},
		{"acl.read": "bob"},
		{"acl.write": uuid},
		{"acl.read": "public"},
		{"acl.delete": "public"},
	}}
	if got := RenderFilter(f); !reflect.DeepEqual(got, wantMap) {
		t.Errorf("ACL filter got %#v want %#v", got, wantMap)
	}

	// no ACL params
	q, err = Compile(ModeQueryNode, url.Values{"querynode": {""}})
	if err != nil {
		t.Fatal(err)
	}
	if !q.ACL.Empty() {
		t.Errorf("unexpected ACL %#v", q.ACL)
	}
	if f, err := q.ACL.Filter(resolve); f != nil || err != nil {
		t.Errorf("empty ACL Filter = %#v, %v", f, err)
	}
}

// multi.go parses the ACL params whenever "querynode" is present, so with both
// flags (query mode wins) owner/read/... are attribute filters AND ACL filters.
func TestACLParamsQueryAndQuerynode(t *testing.T) {
	both := url.Values{"query": {""}, "querynode": {""}, "owner": {"alice"}, "public_read": {""}}
	q, err := Compile(ModeFromParams(both), both)
	if err != nil {
		t.Fatal(err)
	}
	if q.Mode != ModeQuery {
		t.Fatalf("mode %q", q.Mode)
	}
	want := ACLParams{Owner: []string{"alice"}, PublicRead: true}
	if !reflect.DeepEqual(q.ACL, want) {
		t.Errorf("ACL got %#v want %#v", q.ACL, want)
	}
	f, _ := Render(q)
	wantF := M{"$and": A{
		{"attributes.owner": "alice"},
		{"attributes.public_read": M{"$exists": true}},
		{"attributes.querynode": M{"$exists": true}},
	}}
	if !reflect.DeepEqual(f, wantF) {
		t.Errorf("filter got %#v want %#v", f, wantF)
	}

	// query mode alone and no mode: ACL params are not parsed
	for _, mode := range []string{ModeQuery, ModeNone} {
		q, err := Compile(mode, url.Values{"query": {""}, "owner": {"alice"}, "public_read": {""}})
		if err != nil {
			t.Fatal(err)
		}
		if !q.ACL.Empty() {
			t.Errorf("mode %q: unexpected ACL %#v", mode, q.ACL)
		}
	}
}

func TestModeFromParams(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{"", ModeNone},
		{"query", ModeQuery},
		{"querynode", ModeQueryNode},
		{"querynode&query", ModeQuery},
		{"foo=bar", ModeNone},
	} {
		v, _ := url.ParseQuery(tc.raw)
		if got := ModeFromParams(v); got != tc.want {
			t.Errorf("ModeFromParams(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestRenderFilter(t *testing.T) {
	if got := RenderFilter(nil); !reflect.DeepEqual(got, M{}) {
		t.Errorf("nil: %#v", got)
	}
	q, _ := Compile(ModeQuery, url.Values{"query": {""}})
	if f, _ := Render(q); !reflect.DeepEqual(f, M{}) {
		t.Errorf("no options: %#v", f)
	}
	f := Or{
		Cond{Field: "a", Op: OpIn, Values: []interface{}{"x", 1}},
		Cond{Field: "b", Op: OpExists, Value: false},
		Cond{Field: "c", Op: OpIn},
	}
	want := M{"$or": A{
		{"a": M{"$in": []interface{}{"x", 1}}},
		{"b": M{"$exists": false}},
		{"c": M{"$in": []interface{}{}}},
	}}
	if got := RenderFilter(f); !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v want %#v", got, want)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("unknown operator did not panic")
			}
		}()
		RenderFilter(Cond{Field: "a", Op: "bogus"})
	}()
}

// TestMatchesParseOption compares the renderer with a verbatim port of
// controller/node.parseOption (bson.M replaced by map[string]interface{}) for
// values whose wildcard literal has no regex metacharacters, where escaping
// must not change anything.
func TestMatchesParseOption(t *testing.T) {
	values := []string{
		"a", "!a", "abc def", "0", "-0", "1", "+1", "-12", "!7", "!-7", "007", "2147483648",
		"null", "!null", "Null", "[1;2]", "]1;2[", "[1;2[", "]1;2]", "![1;2]", "!]1;2[",
		"![a;b[", "!]a;b]", "[x;y;z]", "[2020-01-01;2020-02-01]",
		"[2020-01-01T01:02:03-07:00;2021-01-01T00:00:00+00:00]", "]1;2", "1;2]",
		"abc*", "*abc", "*abc*", "!abc*", "!*abc", "!*abc*", "**", "!**", "ab cd*", "1*", "*1",
		"!1*", "!!*", "!!a", "!!1", "a!", "!a!b",
	}
	for _, v := range values {
		got, err := renderOne(t, v)
		if err != nil {
			t.Errorf("value %q: %v", v, err)
			continue
		}
		want := refParseOption("attributes.k", v)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("value %q:\n got  %#v\n want %#v", v, got, want)
		}
	}
}

// copied from controller/node/multi.go RangeRegex
var refRangeRegex = regexp.MustCompile(`^([\[\]]{1})(.*);(.*)([\]\[]{1})$`)

func refParseOption(key string, value string) M {
	not := false
	if value[0] == '!' {
		value = value[1:]
		not = true
	}
	opt := M{}
	if numValue, err := strconv.Atoi(value); err == nil {
		if not {
			opt = M{"$and": A{M{key: M{"$ne": value}}, M{key: M{"$ne": numValue}}}}
		} else {
			opt = M{"$or": A{M{key: value}, M{key: numValue}}}
		}
	} else if value == "null" {
		if not {
			opt = M{"$and": A{M{key: M{"$ne": value}}, M{key: M{"$ne": nil}}}}
		} else {
			opt = M{"$or": A{M{key: value}, M{key: nil}}}
		}
	} else if matches := refRangeRegex.FindStringSubmatch(value); len(matches) > 0 {
		lowerBound := M{}
		upperBound := M{}
		var val1 interface{} = matches[2]
		var val2 interface{} = matches[3]
		refParseTypedValue(&val1)
		refParseTypedValue(&val2)
		if not {
			if matches[1] == "[" {
				lowerBound = M{key: M{"$lt": val1}}
			} else {
				lowerBound = M{key: M{"$lte": val1}}
			}
			if matches[4] == "]" {
				upperBound = M{key: M{"$gt": val2}}
			} else {
				upperBound = M{key: M{"$gte": val2}}
			}
			opt = M{"$or": A{lowerBound, upperBound}}
		} else {
			if matches[1] == "[" {
				lowerBound = M{key: M{"$gte": val1}}
			} else {
				lowerBound = M{key: M{"$gt": val1}}
			}
			if matches[4] == "]" {
				upperBound = M{key: M{"$lte": val2}}
			} else {
				upperBound = M{key: M{"$lt": val2}}
			}
			opt = M{"$and": A{lowerBound, upperBound}}
		}
	} else if string(value[0]) == "*" || string(value[len(value)-1]) == "*" {
		if not {
			if string(value[0]) != "*" {
				value = value[0 : len(value)-1]
				opt = M{key: M{"$regex": "^(?!" + value + ").*$"}}
			} else if string(value[len(value)-1]) != "*" {
				value = value[1:]
				opt = M{key: M{"$regex": "^.*(?<!" + value + ")$"}}
			} else {
				value = value[1 : len(value)-1]
				opt = M{key: M{"$regex": "^((?!" + value + ").)*$"}}
			}
		} else {
			if string(value[0]) != "*" {
				value = value[0 : len(value)-1]
				opt = M{key: M{"$regex": "^" + value}}
			} else if string(value[len(value)-1]) != "*" {
				value = value[1:]
				opt = M{key: M{"$regex": value + "$"}}
			} else {
				value = value[1 : len(value)-1]
				opt = M{key: M{"$regex": value}}
			}
		}
	} else {
		if not {
			opt = M{key: M{"$ne": value}}
		} else {
			opt = M{key: value}
		}
	}
	return opt
}

func refParseTypedValue(i *interface{}) {
	if val, err := strconv.Atoi((*i).(string)); err == nil {
		*i = val
	} else if t, err := time.Parse(longDateForm, (*i).(string)); err == nil {
		*i = t
	} else if t, err := time.Parse(shortDateForm, (*i).(string)); err == nil {
		*i = t
	}
}
