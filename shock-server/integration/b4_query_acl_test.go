package integration_test

// Characterisation tests (B4) for GET /node?query / ?querynode, pagination and
// ACL visibility. They pin the behaviour of shock-server/controller/node/multi.go
// (ReadMany, parseOption, parseTypedValue, RangeRegex) and
// shock-server/controller/node/acl/acl.go as it is today (mgo + MongoDB 5.0),
// using only the HTTP API so they can be re-run unchanged after the driver swap.
// Since ReadMany uses the query compiler (shock-server/query), the assertions
// whose expectations deliberately changed are marked "B4: behaviour changed".
//
// Notes on today's query syntax (pinned below):
//   - ranges use ';' as separator and '[' / ']' as inclusive/exclusive brackets
//     ("[a;b]", "]a;b[", "[a;b[", "]a;b]"); "(a;b)" and "[a,b]" are NOT ranges.
//   - a raw ';' in the URL makes Go's url.ParseQuery drop the whole key=value
//     pair, so the ';' must be sent percent-encoded (%3B).

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// ---------------------------------------------------------------------------
// helpers (prefix qaclB4)
// ---------------------------------------------------------------------------

// qaclB4Req is a minimal stand-in for testify/require (not vendored): each
// method asserts and stops the test on failure.
type qaclB4Req struct{}

var qaclB4R qaclB4Req

func (qaclB4Req) NoError(t *testing.T, err error, msg ...interface{}) {
	t.Helper()
	if !assert.NoError(t, err, msg...) {
		t.FailNow()
	}
}

func (qaclB4Req) Equal(t *testing.T, want, got interface{}, msg ...interface{}) {
	t.Helper()
	if !assert.Equal(t, want, got, msg...) {
		t.FailNow()
	}
}

func (qaclB4Req) NotEmpty(t *testing.T, v interface{}, msg ...interface{}) {
	t.Helper()
	if !assert.NotEmpty(t, v, msg...) {
		t.FailNow()
	}
}

func (qaclB4Req) Len(t *testing.T, v interface{}, n int, msg ...interface{}) {
	t.Helper()
	if !assert.Len(t, v, n, msg...) {
		t.FailNow()
	}
}

// qaclB4Rand returns a random lowercase hex string of 2*n characters.
func qaclB4Rand(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}

// qaclB4Tag returns a unique, non-numeric, wildcard-free tag value.
func qaclB4Tag(t *testing.T) string {
	t.Helper()
	return "qaclb4-" + qaclB4Rand(t, 6)
}

// qaclB4RandUUID returns a syntactically valid UUID that belongs to no user.
func qaclB4RandUUID(t *testing.T) string {
	t.Helper()
	h := qaclB4Rand(t, 16)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

type qaclB4Spec struct {
	attrs    map[string]interface{} // JSON attributes (nil = none)
	fileName string                 // upload file name ("" = no upload)
	content  []byte                 // upload content
	tags     string                 // comma separated tags param
	parts    string                 // parts param (creates a "parts" node)
}

// qaclB4Create creates a node with the given spec as auth and registers an
// admin cleanup (admin can delete any node, also after ownership changes).
func qaclB4Create(t *testing.T, auth string, s qaclB4Spec) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if s.attrs != nil {
		ab, err := json.Marshal(s.attrs)
		qaclB4R.NoError(t, err)
		part, err := w.CreateFormFile("attributes", "attributes.json")
		qaclB4R.NoError(t, err)
		_, err = part.Write(ab)
		qaclB4R.NoError(t, err)
	}
	if s.fileName != "" {
		part, err := w.CreateFormFile("upload", s.fileName)
		qaclB4R.NoError(t, err)
		_, err = part.Write(s.content)
		qaclB4R.NoError(t, err)
	}
	if s.tags != "" {
		qaclB4R.NoError(t, w.WriteField("tags", s.tags))
	}
	if s.parts != "" {
		qaclB4R.NoError(t, w.WriteField("parts", s.parts))
	}
	qaclB4R.NoError(t, w.Close())

	resp := doRequest(t, "POST", "/node", auth, &buf, w.FormDataContentType())
	sr := parseStandardResponse(t, resp)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, "creating node: %v", sr.Error)
	nd := parseNodeData(t, sr)
	qaclB4R.NotEmpty(t, nd.Id)
	cleanupNode(t, adminAuth, nd.Id)
	return nd.Id
}

// qaclB4Attrs creates a node with attributes {"qtag": tag} + extra.
func qaclB4Attrs(t *testing.T, auth, tag string, extra map[string]interface{}) string {
	t.Helper()
	a := map[string]interface{}{"qtag": tag}
	for k, v := range extra {
		a[k] = v
	}
	return qaclB4Create(t, auth, qaclB4Spec{attrs: a})
}

// qaclB4ListRaw performs GET /node?<rawQuery> and returns the parsed paginated
// response plus the ids of the returned nodes (nil if status != 200).
func qaclB4ListRaw(t *testing.T, auth, rawQuery string) (paginatedResponse, []string) {
	t.Helper()
	resp := doRequest(t, "GET", "/node?"+rawQuery, auth, nil, "")
	httpStatus := resp.StatusCode
	pr := parsePaginatedResponse(t, resp)
	assert.Equal(t, httpStatus, pr.Status, "HTTP status and body status differ for %s", rawQuery)
	if pr.Status != http.StatusOK {
		return pr, nil
	}
	ids := []string{}
	for _, n := range parseNodeList(t, pr.Data) {
		ids = append(ids, n.Id)
	}
	return pr, ids
}

// qaclB4List performs GET /node?<mode>&<v.Encode()>; mode may be "query",
// "querynode" or "" (no mode flag).
func qaclB4List(t *testing.T, auth, mode string, v url.Values) (paginatedResponse, []string) {
	t.Helper()
	raw := v.Encode()
	if mode != "" {
		if raw != "" {
			raw = mode + "&" + raw
		} else {
			raw = mode
		}
	}
	return qaclB4ListRaw(t, auth, raw)
}

// qaclB4Q runs a query-mode listing filtered by qtag=tag plus extra key/values
// (pairs of key, value) as user1 and returns the ids.
func qaclB4Q(t *testing.T, tag string, kv ...string) []string {
	t.Helper()
	v := url.Values{}
	v.Add("qtag", tag)
	v.Add("limit", "1000")
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	pr, ids := qaclB4List(t, user1Auth, "query", v)
	qaclB4R.Equal(t, http.StatusOK, pr.Status, "query %v: %v", kv, pr.Error)
	return ids
}

// qaclB4QN is like qaclB4Q but uses querynode mode (filter attributes.qtag).
func qaclB4QN(t *testing.T, auth, tag string, kv ...string) []string {
	t.Helper()
	v := url.Values{}
	v.Add("attributes.qtag", tag)
	v.Add("limit", "1000")
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	pr, ids := qaclB4List(t, auth, "querynode", v)
	qaclB4R.Equal(t, http.StatusOK, pr.Status, "querynode %v: %v", kv, pr.Error)
	return ids
}

// qaclB4Status performs a request and returns the HTTP status code.
func qaclB4Status(t *testing.T, method, path, auth string) int {
	t.Helper()
	resp := doRequest(t, method, path, auth, nil, "")
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

type qaclB4DisplayAcl struct {
	Owner  string   `json:"owner"`
	Read   []string `json:"read"`
	Write  []string `json:"write"`
	Delete []string `json:"delete"`
	Public struct {
		Read   bool `json:"read"`
		Write  bool `json:"write"`
		Delete bool `json:"delete"`
	} `json:"public"`
}

// qaclB4Acl calls /node/{nid}/acl/{typ}?{query} and returns status + parsed ACL.
func qaclB4Acl(t *testing.T, method, nid, typ, query, auth string) (int, qaclB4DisplayAcl) {
	t.Helper()
	path := "/node/" + nid + "/acl/" + typ
	if query != "" {
		path += "?" + query
	}
	resp := doRequest(t, method, path, auth, nil, "")
	httpStatus := resp.StatusCode
	sr := parseStandardResponse(t, resp)
	assert.Equal(t, httpStatus, sr.Status)
	var a qaclB4DisplayAcl
	if sr.Status == http.StatusOK {
		qaclB4R.NoError(t, json.Unmarshal(sr.Data, &a), string(sr.Data))
	}
	return sr.Status, a
}

// ---------------------------------------------------------------------------
// 1. query mode (keys are attribute names)
// ---------------------------------------------------------------------------

func TestB4QueryExactString(t *testing.T) {
	tag := qaclB4Tag(t)
	red := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "red"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "blue"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "Red"})
	qaclB4Attrs(t, user1Auth, tag, nil)

	// exact and case sensitive
	assert.ElementsMatch(t, []string{red}, qaclB4Q(t, tag, "color", "red"))

	// no match: 200, empty JSON array, total_count 0
	v := url.Values{"qtag": {tag}, "color": {"green"}}
	pr, ids := qaclB4List(t, user1Auth, "query", v)
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Empty(t, ids)
	assert.Equal(t, 0, pr.TotalCount)
	assert.JSONEq(t, `[]`, string(pr.Data))
}

func TestB4QueryNumeric(t *testing.T) {
	tag := qaclB4Tag(t)
	num5 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": 5})
	str5 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": "5"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": 6})
	str05 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": "05"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": 5.5})
	plus5 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": "+5"})

	// integer value matches the number and the identical string
	assert.ElementsMatch(t, []string{num5, str5}, qaclB4Q(t, tag, "n", "5"))
	// "05" is Atoi-able: matches the string "05" or the number 5 (not "5")
	assert.ElementsMatch(t, []string{num5, str05}, qaclB4Q(t, tag, "n", "05"))
	// "+5" is Atoi-able: matches string "+5" or number 5
	assert.ElementsMatch(t, []string{num5, plus5}, qaclB4Q(t, tag, "n", "+5"))
	// CURRENT BEHAVIOUR (possible bug): non-integer numbers are compared as
	// strings only, so n=5.5 does not match the numeric attribute 5.5.
	assert.Empty(t, qaclB4Q(t, tag, "n", "5.5"))
}

func TestB4QueryNull(t *testing.T) {
	tag := qaclB4Tag(t)
	isNull := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"x": nil})
	strNull := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"x": "null"})
	val := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"x": "v"})
	missing := qaclB4Attrs(t, user1Auth, tag, nil)

	// "null" matches explicit null, the string "null" and a missing field
	assert.ElementsMatch(t, []string{isNull, strNull, missing}, qaclB4Q(t, tag, "x", "null"))
	// "!null" matches only existing, non-null, non-"null" values
	assert.ElementsMatch(t, []string{val}, qaclB4Q(t, tag, "x", "!null"))
}

func TestB4QueryNegation(t *testing.T) {
	tag := qaclB4Tag(t)
	red := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "red", "n": 5, "name": "abcdef"})
	blue := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "blue", "n": "5", "name": "xyz"})
	green := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "green", "n": 7, "name": "midabcmid"})
	numColor := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": 1, "n": 3, "name": 42})
	missing := qaclB4Attrs(t, user1Auth, tag, nil)

	// string: $ne also matches missing fields and other types
	assert.ElementsMatch(t, []string{blue, green, numColor, missing}, qaclB4Q(t, tag, "color", "!red"))
	// numeric: excludes both 5 and "5", includes missing
	assert.ElementsMatch(t, []string{green, numColor, missing}, qaclB4Q(t, tag, "n", "!5"))
	// range: n < 4 or n > 6 -- numbers only, missing and strings excluded
	assert.ElementsMatch(t, []string{green, numColor}, qaclB4Q(t, tag, "n", "![4;6]"))
	// exclusive negated range: n <= 5 or n >= 7
	assert.ElementsMatch(t, []string{red, green, numColor}, qaclB4Q(t, tag, "n", "!]5;7["))
	// wildcards: regexes only match strings, so missing and numeric are excluded
	assert.ElementsMatch(t, []string{blue, green}, qaclB4Q(t, tag, "name", "!abc*"))
	assert.ElementsMatch(t, []string{red, green}, qaclB4Q(t, tag, "name", "!*xyz"))
	assert.ElementsMatch(t, []string{blue}, qaclB4Q(t, tag, "name", "!*abc*"))
	// null negation, for completeness of "each value kind"
	assert.ElementsMatch(t, []string{red, blue, green, numColor}, qaclB4Q(t, tag, "name", "!null"))
	// a double "!" only strips one: compared as the literal string "!red"
	assert.ElementsMatch(t, []string{red, blue, green, numColor, missing}, qaclB4Q(t, tag, "color", "!!red"))
}

func TestB4QueryRanges(t *testing.T) {
	tag := qaclB4Tag(t)
	n := map[int]string{}
	for i := 1; i <= 5; i++ {
		n[i] = qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": i})
	}
	str3 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"n": "3"})
	all := []string{n[1], n[2], n[3], n[4], n[5], str3}

	// numeric ranges (numbers only; the numeric string "3" is never matched)
	assert.ElementsMatch(t, []string{n[2], n[3], n[4]}, qaclB4Q(t, tag, "n", "[2;4]"))
	assert.ElementsMatch(t, []string{n[3]}, qaclB4Q(t, tag, "n", "]2;4["))
	assert.ElementsMatch(t, []string{n[2], n[3]}, qaclB4Q(t, tag, "n", "[2;4["))
	assert.ElementsMatch(t, []string{n[3], n[4]}, qaclB4Q(t, tag, "n", "]2;4]"))
	assert.ElementsMatch(t, []string{n[1], n[2]}, qaclB4Q(t, tag, "n", "[-1;2]"))

	// parentheses and commas are not range syntax: literal string comparison
	assert.Empty(t, qaclB4Q(t, tag, "n", "(2;4)"))
	assert.Empty(t, qaclB4Q(t, tag, "n", "[2,4]"))

	// a raw (unencoded) ';' drops the whole pair in url.ParseQuery, so the
	// range filter silently disappears and all tagged nodes are returned.
	pr, ids := qaclB4ListRaw(t, user1Auth, "query&limit=1000&qtag="+tag+"&n=[2;4]")
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.ElementsMatch(t, all, ids)
	// percent-encoded ';' works
	pr, ids = qaclB4ListRaw(t, user1Auth, "query&limit=1000&qtag="+tag+"&n=%5B2%3B4%5D")
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.ElementsMatch(t, []string{n[2], n[3], n[4]}, ids)
}

func TestB4QueryRangesStringsAndDates(t *testing.T) {
	tag := qaclB4Tag(t)
	apple := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"s": "apple", "d": "2020-03-01"})
	banana := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"s": "banana", "d": "2020-06-01"})
	cherry := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"s": "cherry", "d": "2021-01-01"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"s": "date", "d": "2022-01-01"})

	// lexical string ranges
	assert.ElementsMatch(t, []string{banana}, qaclB4Q(t, tag, "s", "[b;c]"))
	assert.ElementsMatch(t, []string{banana, cherry}, qaclB4Q(t, tag, "s", "[banana;cherry]"))
	assert.ElementsMatch(t, []string{apple, banana}, qaclB4Q(t, tag, "s", "[a;banana]"))
	assert.ElementsMatch(t, []string{apple}, qaclB4Q(t, tag, "s", "[a;banana["))

	// CURRENT BEHAVIOUR (possible bug): date-looking bounds are parsed to
	// time.Time and compared as BSON dates, so string attributes holding
	// dates (the only kind JSON attributes can hold) never match.
	assert.Empty(t, qaclB4Q(t, tag, "d", "[2020-01-01;2020-12-31]"))
	assert.Empty(t, qaclB4Q(t, tag, "d", "[2020-01-01T00:00:00+00:00;2020-12-31T00:00:00+00:00]"))
	// mixed bounds (date + number: "2099" is Atoi-able) match nothing either
	assert.Empty(t, qaclB4Q(t, tag, "d", "[2020-01-01;2099]"))
	// non-date strings with dashes stay strings and compare lexically
	assert.ElementsMatch(t, []string{apple, banana}, qaclB4Q(t, tag, "d", "[2020-01;2020-12]"))
}

func TestB4QueryWildcards(t *testing.T) {
	tag := qaclB4Tag(t)
	abcdef := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "abcdef", "num": 12})
	xxabc := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "xxabc", "num": "12"})
	xabcx := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "xabcx"})
	upper := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "ABCabc"})
	zzz := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "zzz"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": 7})

	assert.ElementsMatch(t, []string{abcdef}, qaclB4Q(t, tag, "name", "abc*"))
	assert.ElementsMatch(t, []string{xxabc, upper}, qaclB4Q(t, tag, "name", "*abc"))
	assert.ElementsMatch(t, []string{abcdef, xxabc, xabcx, upper}, qaclB4Q(t, tag, "name", "*abc*"))
	// "**" becomes the empty regex: every string value matches (not numbers)
	assert.ElementsMatch(t, []string{abcdef, xxabc, xabcx, upper, zzz}, qaclB4Q(t, tag, "name", "**"))
	// wildcards only ever match strings: "1*" matches "12" but not 12
	assert.ElementsMatch(t, []string{xxabc}, qaclB4Q(t, tag, "num", "1*"))
}

// Inputs that made the old parseOption panic (net/http recovered the handler
// panic and closed the connection, so the client got no HTTP response at all).
func TestB4QueryPanickingValues(t *testing.T) {
	tag := qaclB4Tag(t)
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "x"})
	for _, mode := range []string{"query", "querynode"} {
		key := "name"
		if mode == "querynode" {
			key = "attributes.name"
		}
		for _, val := range []string{"*", "!", "!*"} {
			v := url.Values{"qtag": {tag}, key: {val}}
			pr, _ := qaclB4List(t, user1Auth, mode, v)
			// B4: behaviour changed: panic, connection dropped without a response -> 400 with a message
			assert.Equal(t, http.StatusBadRequest, pr.Status, "%s value %q", mode, val)
			assert.NotEmpty(t, pr.Error, "%s value %q", mode, val)
		}
	}
	// server keeps serving
	assert.Equal(t, http.StatusOK, qaclB4Status(t, "GET", "/", ""))
}

func TestB4QueryMultipleValuesSameKeyAreANDed(t *testing.T) {
	tag := qaclB4Tag(t)
	both := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"k": []string{"a", "b"}})
	onlyA := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"k": "a"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"k": "b"})

	assert.ElementsMatch(t, []string{both, onlyA}, qaclB4Q(t, tag, "k", "a"))
	assert.ElementsMatch(t, []string{both}, qaclB4Q(t, tag, "k", "a", "k", "b"))
	assert.Empty(t, qaclB4Q(t, tag, "k", "a", "k", "c"))
}

func TestB4QueryEmptyValueMeansExists(t *testing.T) {
	tag := qaclB4Tag(t)
	empty := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"e": ""})
	null := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"e": nil})
	zero := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"e": 0})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"other": 1})

	assert.ElementsMatch(t, []string{empty, null, zero}, qaclB4Q(t, tag, "e", ""))
}

func TestB4QueryTwoKeysNestedAndArrays(t *testing.T) {
	tag := qaclB4Tag(t)
	redBig := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"c": "red", "s": "big",
		"meta": map[string]interface{}{"kind": "x"}, "list": []interface{}{"p", 9}})
	redSmall := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"c": "red", "s": "small",
		"meta": map[string]interface{}{"kind": "y"}})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"c": "blue", "s": "big"})

	assert.ElementsMatch(t, []string{redBig}, qaclB4Q(t, tag, "c", "red", "s", "big"))
	assert.ElementsMatch(t, []string{redBig, redSmall}, qaclB4Q(t, tag, "c", "red"))
	// dotted keys address nested attributes
	assert.ElementsMatch(t, []string{redBig}, qaclB4Q(t, tag, "meta.kind", "x"))
	// array attributes match on any element (string and numeric)
	assert.ElementsMatch(t, []string{redBig}, qaclB4Q(t, tag, "list", "p"))
	assert.ElementsMatch(t, []string{redBig}, qaclB4Q(t, tag, "list", "9"))
}

// In query mode the ACL parameters of querynode are plain attribute names.
func TestB4QueryModeTreatsAclParamsAsAttributes(t *testing.T) {
	tag := qaclB4Tag(t)
	withAttr := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"owner": "test_user1", "read": "x", "public_read": true})
	qaclB4Attrs(t, user1Auth, tag, nil)

	assert.ElementsMatch(t, []string{withAttr}, qaclB4Q(t, tag, "owner", "test_user1"))
	assert.Empty(t, qaclB4Q(t, tag, "read", "test_user1"))
	assert.ElementsMatch(t, []string{withAttr}, qaclB4Q(t, tag, "public_read", ""))
}

func TestB4QueryModeWinsOverQuerynodeAndNoModeIgnoresFilters(t *testing.T) {
	tag := qaclB4Tag(t)
	plain := qaclB4Attrs(t, user1Auth, tag, nil)
	withQN := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"querynode": "yes"})
	other := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)

	// both flags: query mode wins, "querynode" becomes attributes.querynode $exists
	pr, ids := qaclB4ListRaw(t, user1Auth, "query&querynode&limit=1000&qtag="+tag)
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.ElementsMatch(t, []string{withQN}, ids)

	// neither flag: all non-reserved params are ignored
	pr, ids = qaclB4ListRaw(t, user1Auth, "limit=1000&qtag="+tag)
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Subset(t, ids, []string{plain, withQN, other})
}

func TestB4QueryDistinctRequiresIndexedAttribute(t *testing.T) {
	tag := qaclB4Tag(t)
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"color": "red"})
	// test config has no [Mongodb] attribute_indexes, so distinct is always rejected
	pr, _ := qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "distinct": {"color"}})
	assert.Equal(t, http.StatusBadRequest, pr.Status)
	pr, _ = qaclB4List(t, user1Auth, "querynode", url.Values{"distinct": {"color"}})
	assert.Equal(t, http.StatusBadRequest, pr.Status)
}

// ---------------------------------------------------------------------------
// 2. querynode mode (keys are node fields)
// ---------------------------------------------------------------------------

func TestB4QuerynodeNodeFields(t *testing.T) {
	tag := qaclB4Tag(t)
	tagA := tag + "-ta"
	tagB := tag + "-tb"
	nameA := "qa_" + tag + ".txt"
	nameB := "qb_" + tag + ".fasta"
	contentA := []byte("hello")
	fileA := qaclB4Create(t, user1Auth, qaclB4Spec{attrs: map[string]interface{}{"qtag": tag, "color": "red"},
		fileName: nameA, content: contentA, tags: tagA + "," + tagB})
	fileB := qaclB4Create(t, user1Auth, qaclB4Spec{attrs: map[string]interface{}{"qtag": tag, "color": "blue"},
		fileName: nameB, content: []byte("0123456789"), tags: tagB})
	empty := qaclB4Create(t, user1Auth, qaclB4Spec{attrs: map[string]interface{}{"qtag": tag}})
	parts := qaclB4Create(t, user1Auth, qaclB4Spec{attrs: map[string]interface{}{"qtag": tag}, parts: "unknown"})

	sum := md5.Sum(contentA)
	md5A := hex.EncodeToString(sum[:])

	q := func(kv ...string) []string { t.Helper(); return qaclB4QN(t, user1Auth, tag, kv...) }

	assert.ElementsMatch(t, []string{fileA, fileB, empty, parts}, q())
	assert.ElementsMatch(t, []string{fileA}, q("file.name", nameA))
	assert.ElementsMatch(t, []string{fileB}, q("file.name", "*.fasta"))
	assert.ElementsMatch(t, []string{fileA, fileB}, q("file.name", "q*"))
	assert.ElementsMatch(t, []string{fileB, empty, parts}, q("file.name", "!*.txt"))
	assert.ElementsMatch(t, []string{fileA}, q("file.size", "5"))
	assert.ElementsMatch(t, []string{empty, parts}, q("file.size", "0"))
	assert.ElementsMatch(t, []string{fileA}, q("file.size", "[1;7]"))
	assert.ElementsMatch(t, []string{fileA, fileB}, q("file.size", "[5;10]"))
	assert.ElementsMatch(t, []string{fileB}, q("file.size", "]5;10]"))
	assert.ElementsMatch(t, []string{fileB, empty, parts}, q("file.size", "!5"))
	assert.ElementsMatch(t, []string{fileA}, q("file.checksum.md5", md5A))
	assert.ElementsMatch(t, []string{fileA, fileB}, q("file.checksum.md5", ""))
	assert.ElementsMatch(t, []string{fileA, fileB, empty}, q("type", "basic"))
	assert.ElementsMatch(t, []string{parts}, q("type", "parts"))
	assert.ElementsMatch(t, []string{fileA}, q("tags", tagA))
	assert.ElementsMatch(t, []string{fileA, fileB}, q("tags", tagB))
	assert.ElementsMatch(t, []string{fileA}, q("tags", tagA, "tags", tagB))
	assert.ElementsMatch(t, []string{fileA}, q("attributes.color", "red"))
	assert.ElementsMatch(t, []string{fileA, fileB}, q("attributes.color", ""))
	assert.ElementsMatch(t, []string{fileB}, q("id", fileB))
	// a key without "attributes." prefix addresses the node document, not attributes
	// B4: behaviour changed: unknown node field -> 200 with no matches -> 400 (field allowlist)
	pr, _ := qaclB4List(t, user1Auth, "querynode", url.Values{"attributes.qtag": {tag}, "color": {"red"}})
	assert.Equal(t, http.StatusBadRequest, pr.Status)
}

func TestB4QuerynodeCreatedOnRanges(t *testing.T) {
	tag := qaclB4Tag(t)
	a := qaclB4Attrs(t, user1Auth, tag, nil)
	b := qaclB4Attrs(t, user1Auth, tag, nil)
	q := func(kv ...string) []string { t.Helper(); return qaclB4QN(t, user1Auth, tag, kv...) }

	assert.ElementsMatch(t, []string{a, b}, q("created_on", "[2000-01-01;2100-01-01]"))
	assert.Empty(t, q("created_on", "[2100-01-01;2200-01-01]"))
	assert.Empty(t, q("created_on", "![2000-01-01;2100-01-01]"))
	assert.ElementsMatch(t, []string{a, b}, q("created_on", "]2000-01-01T00:00:00+00:00;2100-01-01T00:00:00+00:00["))
	// a freshly created node has a zero last_modified (only set on later saves)
	assert.Empty(t, q("last_modified", "[2000-01-01;2100-01-01]"))
	assert.ElementsMatch(t, []string{a, b}, q("last_modified", "[0001-01-01;0001-01-02]"))
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	qaclB4R.NoError(t, mw.WriteField("tags", tag+"-upd"))
	qaclB4R.NoError(t, mw.Close())
	resp := doRequest(t, "PUT", "/node/"+b, user1Auth, &buf, mw.FormDataContentType())
	sr := parseStandardResponse(t, resp)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	assert.ElementsMatch(t, []string{b}, q("last_modified", "[2000-01-01;2100-01-01]"))
	// a date only on one side: the other bound stays a string -> no match
	assert.Empty(t, q("created_on", "[2000-01-01;zzzz]"))
}

func TestB4QuerynodeRegexMetacharacters(t *testing.T) {
	// B4: behaviour changed: wildcard values were inserted into a $regex
	// unescaped, so regex metacharacters were interpreted -> the text around
	// the leading/trailing '*' is now matched literally.
	tag := qaclB4Tag(t)
	mk := func(name string) string {
		t.Helper()
		return qaclB4Create(t, user1Auth, qaclB4Spec{attrs: map[string]interface{}{"qtag": tag, "name": name},
			fileName: name, content: []byte("x")})
	}
	// names deliberately do not contain the random tag (qtag isolates them)
	aDotC := mk("a.c")
	abc := mk("abc")
	aPlusB := mk("a+b")
	aab := mk("aab")
	paren := mk("(x")
	q := func(kv ...string) []string { t.Helper(); return qaclB4QN(t, user1Auth, tag, kv...) }

	// B4: behaviour changed: "." matched any char (a.c* also matched abc) -> literal "."
	assert.ElementsMatch(t, []string{aDotC}, q("file.name", "a.c*"))
	assert.ElementsMatch(t, []string{aDotC}, q("file.name", "*a.c*"))
	// B4: behaviour changed: "+" was a quantifier (a+b* = ^a+b matched abc and
	// aab but NOT "a+b") -> literal "+", matches only "a+b"
	assert.ElementsMatch(t, []string{aPlusB}, q("file.name", "a+b*"))
	// B4: behaviour changed: same on attributes in query mode ({a.c, abc} / {abc, aab} -> literal)
	assert.ElementsMatch(t, []string{aDotC}, qaclB4Q(t, tag, "name", "a.c*"))
	assert.ElementsMatch(t, []string{aPlusB}, qaclB4Q(t, tag, "name", "a+b*"))
	// B4: behaviour changed: negated wildcard was a regex as well (excluded abc) -> literal
	assert.ElementsMatch(t, []string{abc, aPlusB, aab, paren}, q("file.name", "!a.c*"))

	// B4: behaviour changed: invalid regexes made MongoDB fail -> 400; now
	// literal text, 200
	assert.ElementsMatch(t, []string{paren}, q("file.name", "(x*"))
	assert.ElementsMatch(t, []string{paren}, q("file.name", "*(x"))
	assert.Empty(t, q("file.name", "[x*"))
	assert.ElementsMatch(t, []string{aDotC, abc, aPlusB, aab}, q("file.name", "!(x*"))
}

// ---------------------------------------------------------------------------
// 3. pagination and ordering
// ---------------------------------------------------------------------------

// qaclB4MakeRanked creates n nodes with attribute rank = 1..n in creation
// order, sleeping between creations so created_on values differ.
func qaclB4MakeRanked(t *testing.T, tag string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"rank": i + 1})
		time.Sleep(5 * time.Millisecond)
	}
	return ids
}

func qaclB4Reverse(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[len(in)-1-i] = s
	}
	return out
}

func TestB4PaginationLimitOffsetTotal(t *testing.T) {
	tag := qaclB4Tag(t)
	ids := qaclB4MakeRanked(t, tag, 5)
	newestFirst := qaclB4Reverse(ids)

	pr, got := qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"2"}})
	assert.Equal(t, 2, pr.Limit)
	assert.Equal(t, 0, pr.Offset)
	assert.Equal(t, 5, pr.TotalCount)
	assert.Equal(t, newestFirst[0:2], got)

	pr, got = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"2"}, "offset": {"2"}})
	assert.Equal(t, 2, pr.Offset)
	assert.Equal(t, 5, pr.TotalCount)
	assert.Equal(t, newestFirst[2:4], got)

	pr, got = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"2"}, "offset": {"4"}})
	assert.Equal(t, 5, pr.TotalCount)
	assert.Equal(t, newestFirst[4:5], got)

	pr, got = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "offset": {"10"}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Equal(t, 10, pr.Offset)
	assert.Equal(t, 5, pr.TotalCount)
	assert.Empty(t, got)
	assert.JSONEq(t, `[]`, string(pr.Data))

	// querynode mode paginates the same way
	pr, got = qaclB4List(t, user1Auth, "querynode", url.Values{"attributes.qtag": {tag}, "limit": {"3"}, "offset": {"1"}})
	assert.Equal(t, 5, pr.TotalCount)
	assert.Equal(t, newestFirst[1:4], got)
}

func TestB4PaginationDefaultLimitAndOrder(t *testing.T) {
	tag := qaclB4Tag(t)
	ids := qaclB4MakeRanked(t, tag, 27)

	pr, got := qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Equal(t, 25, pr.Limit)
	assert.Equal(t, 0, pr.Offset)
	assert.Equal(t, 27, pr.TotalCount)
	// default order: created_on descending (newest first)
	assert.Equal(t, qaclB4Reverse(ids)[0:25], got)
}

func TestB4PaginationOrderAndDirection(t *testing.T) {
	tag := qaclB4Tag(t)
	// create in an order unrelated to rank so created_on and rank differ
	ranks := []int{3, 1, 5, 2, 4}
	byRank := make([]string, 6)
	for _, r := range ranks {
		byRank[r] = qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"rank": r})
		time.Sleep(5 * time.Millisecond)
	}
	asc := byRank[1:6]
	desc := qaclB4Reverse(asc)

	q := func(mode string, v url.Values) []string {
		t.Helper()
		pr, ids := qaclB4List(t, user1Auth, mode, v)
		qaclB4R.Equal(t, http.StatusOK, pr.Status, pr.Error)
		return ids
	}
	// query mode: order is an attribute name
	assert.Equal(t, asc, q("query", url.Values{"qtag": {tag}, "order": {"rank"}, "direction": {"asc"}}))
	assert.Equal(t, desc, q("query", url.Values{"qtag": {tag}, "order": {"rank"}, "direction": {"desc"}}))
	assert.Equal(t, desc, q("query", url.Values{"qtag": {tag}, "order": {"rank"}}))
	// B4: behaviour changed: anything but exactly "asc" meant descending -> only "asc"/"desc" are accepted, else 400
	for _, d := range []string{"ASC", "descending", ""} {
		pr, _ := qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "order": {"rank"}, "direction": {d}})
		assert.Equal(t, http.StatusBadRequest, pr.Status, "direction %q", d)
	}
	// querynode mode: order is a node field path
	assert.Equal(t, asc, q("querynode", url.Values{"attributes.qtag": {tag}, "order": {"attributes.rank"}, "direction": {"asc"}}))
	assert.Equal(t, desc, q("querynode", url.Values{"attributes.qtag": {tag}, "order": {"attributes.rank"}}))
	// creation order ascending
	created := []string{byRank[3], byRank[1], byRank[5], byRank[2], byRank[4]}
	assert.Equal(t, created, q("querynode", url.Values{"attributes.qtag": {tag}, "order": {"created_on"}, "direction": {"asc"}}))
	// direction alone applies to the default created_on order
	assert.Equal(t, created, q("query", url.Values{"qtag": {tag}, "direction": {"asc"}}))
	// in query mode order=rank means attributes.rank; order=attributes.rank
	// would address attributes.attributes.rank (missing) -> creation order is lost,
	// so only membership is pinned here
	assert.ElementsMatch(t, asc, q("query", url.Values{"qtag": {tag}, "order": {"attributes.rank"}, "direction": {"asc"}}))
}

func TestB4PaginationLimitEdgeCases(t *testing.T) {
	tag := qaclB4Tag(t)
	ids := qaclB4MakeRanked(t, tag, 5)
	newestFirst := qaclB4Reverse(ids)

	// B4: behaviour changed: limit=0 meant "no limit" (reported limit 0) -> clamped to the maximum page size 1000
	pr, got := qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"0"}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Equal(t, 1000, pr.Limit)
	assert.Equal(t, 5, pr.TotalCount)
	assert.Equal(t, newestFirst, got)

	// B4: behaviour changed: limits above the maximum were passed through -> clamped to 1000
	pr, got = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"5000"}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Equal(t, 1000, pr.Limit)
	assert.Equal(t, newestFirst, got)

	// B4: behaviour changed: non-numeric limit/offset parsed to 0 (no limit) -> 400
	for _, v := range []url.Values{
		{"qtag": {tag}, "limit": {"abc"}, "offset": {"xyz"}},
		{"qtag": {tag}, "limit": {"abc"}},
		{"qtag": {tag}, "offset": {"xyz"}},
		{"qtag": {tag}, "limit": {"2.5"}},
	} {
		pr, _ = qaclB4List(t, user1Auth, "query", v)
		assert.Equal(t, http.StatusBadRequest, pr.Status, "%v", v)
	}

	// B4: behaviour changed: negative limit returned a single batch of |limit| documents (reported limit -2) -> 400
	pr, _ = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "limit": {"-2"}})
	assert.Equal(t, http.StatusBadRequest, pr.Status)

	// negative offset is rejected -> 400 (by MongoDB before, by the query compiler now)
	pr, _ = qaclB4List(t, user1Auth, "query", url.Values{"qtag": {tag}, "offset": {"-1"}})
	assert.Equal(t, http.StatusBadRequest, pr.Status)
}

// ---------------------------------------------------------------------------
// 4. ACL visibility matrix
// ---------------------------------------------------------------------------

func TestB4AclVisibilityMatrix(t *testing.T) {
	tag := qaclB4Tag(t)
	priv := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"kind": "priv"})
	shared := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"kind": "shared"})
	pub := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"kind": "pub"})
	writeOnly := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"kind": "writeonly"})
	u2priv := qaclB4Attrs(t, user2Auth, tag, map[string]interface{}{"kind": "u2priv"})

	st, _ := qaclB4Acl(t, "PUT", shared, "read", "users="+user2UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	st, _ = qaclB4Acl(t, "PUT", pub, "public_read", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	st, _ = qaclB4Acl(t, "PUT", writeOnly, "write", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)

	type who struct {
		name string
		auth string
	}
	owner := who{"user1", user1Auth}
	other := who{"user2", user2Auth}
	anon := who{"anonymous", ""}
	admin := who{"admin", adminAuth}

	// GET /node/{id}
	single := []struct {
		id   string
		who  who
		want int
	}{
		{priv, owner, 200}, {priv, other, 401}, {priv, anon, 401}, {priv, admin, 200},
		{shared, owner, 200}, {shared, other, 200}, {shared, anon, 401}, {shared, admin, 200},
		{pub, owner, 200}, {pub, other, 200}, {pub, anon, 200}, {pub, admin, 200},
		{writeOnly, owner, 200}, {writeOnly, other, 401}, {writeOnly, anon, 401}, {writeOnly, admin, 200},
		{u2priv, owner, 401}, {u2priv, other, 200}, {u2priv, anon, 401}, {u2priv, admin, 200},
	}
	for _, c := range single {
		assert.Equal(t, c.want, qaclB4Status(t, "GET", "/node/"+c.id, c.who.auth), "GET node %s as %s", c.id, c.who.name)
	}
	// non-existent node: 404 for everybody (load happens before the ACL check)
	for _, w := range []who{owner, anon, admin} {
		assert.Equal(t, http.StatusNotFound, qaclB4Status(t, "GET", "/node/"+qaclB4RandUUID(t), w.auth), w.name)
	}

	// listings (query and querynode); write access alone does not make a node visible
	listing := map[string][]string{
		"user1":     {priv, shared, pub, writeOnly},
		"user2":     {shared, pub, u2priv},
		"anonymous": {pub},
		"admin":     {priv, shared, pub, writeOnly, u2priv},
	}
	for _, w := range []who{owner, other, anon, admin} {
		pr, ids := qaclB4List(t, w.auth, "query", url.Values{"qtag": {tag}})
		assert.Equal(t, http.StatusOK, pr.Status, w.name)
		assert.ElementsMatch(t, listing[w.name], ids, "query listing as %s", w.name)
		assert.Equal(t, len(listing[w.name]), pr.TotalCount, w.name)

		pr, ids = qaclB4List(t, w.auth, "querynode", url.Values{"attributes.qtag": {tag}})
		assert.Equal(t, http.StatusOK, pr.Status, w.name)
		assert.ElementsMatch(t, listing[w.name], ids, "querynode listing as %s", w.name)
	}

	// bad credentials are rejected (401 "Invalid authorization header or
	// content"), not treated as anonymous -- even for a public node
	bad := basicAuth("test_user1", "wrong-password")
	pr, _ := qaclB4List(t, bad, "query", url.Values{"qtag": {tag}})
	assert.Equal(t, http.StatusUnauthorized, pr.Status)
	assert.Equal(t, http.StatusUnauthorized, qaclB4Status(t, "GET", "/node/"+pub, bad))
}

func TestB4AclOwnerVisibilityWithoutReadRight(t *testing.T) {
	tag := qaclB4Tag(t)
	id := qaclB4Attrs(t, user1Auth, tag, nil)

	// owner removes itself from the read list: still visible via acl.owner
	st, a := qaclB4Acl(t, "DELETE", id, "read", "users="+user1UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Empty(t, a.Read)
	assert.Equal(t, http.StatusOK, qaclB4Status(t, "GET", "/node/"+id, user1Auth))
	assert.ElementsMatch(t, []string{id}, qaclB4Q(t, tag))

	// ownership transfer does not touch the read/write/delete lists
	id2 := qaclB4Attrs(t, user1Auth, tag, nil)
	st, a = qaclB4Acl(t, "PUT", id2, "owner", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, user2UUID, a.Owner)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID}, a.Delete)
	// previous owner keeps read access via the read list, new owner via acl.owner
	assert.Equal(t, http.StatusOK, qaclB4Status(t, "GET", "/node/"+id2, user1Auth))
	assert.Equal(t, http.StatusOK, qaclB4Status(t, "GET", "/node/"+id2, user2Auth))
	pr, ids := qaclB4List(t, user2Auth, "query", url.Values{"qtag": {tag}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.ElementsMatch(t, []string{id2}, ids)
	// the previous owner is no longer the owner: cannot change ACLs any more
	st, _ = qaclB4Acl(t, "PUT", id2, "read", "users=test_user1", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st)
}

// ---------------------------------------------------------------------------
// 5. ACL changes via the acl endpoints, and querynode ACL filters
// ---------------------------------------------------------------------------

func TestB4AclEndpointsUsersByNameAndUuid(t *testing.T) {
	id := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)

	st, a := qaclB4Acl(t, "GET", id, "", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, user1UUID, a.Owner)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID}, a.Delete)
	assert.False(t, a.Public.Read || a.Public.Write || a.Public.Delete)

	// by username
	st, a = qaclB4Acl(t, "PUT", id, "read", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	// adding again does not duplicate
	st, a = qaclB4Acl(t, "PUT", id, "read", "users="+user2UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	st, a = qaclB4Acl(t, "DELETE", id, "read", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Read)

	// by uuid, write and delete; POST behaves like PUT
	st, a = qaclB4Acl(t, "POST", id, "write", "users="+user2UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Write)
	st, a = qaclB4Acl(t, "PUT", id, "delete", "users="+user2UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Delete)
	assert.Equal(t, []string{user1UUID}, a.Read)
	st, a = qaclB4Acl(t, "DELETE", id, "all", "users="+user2UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID}, a.Delete)

	// "all" with a comma separated list mixing username and uuid
	st, a = qaclB4Acl(t, "PUT", id, "all", "users=test_user2,"+user1UUID, user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Write)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Delete)

	// typed GET returns the whole ACL, not just the typed list
	st, a = qaclB4Acl(t, "GET", id, "write", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.Equal(t, user1UUID, a.Owner)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)

	// users can be passed as a multipart form field too
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	qaclB4R.NoError(t, mw.WriteField("users", "test_user2"))
	qaclB4R.NoError(t, mw.Close())
	resp := doRequest(t, "DELETE", "/node/"+id+"/acl/delete", user1Auth, &buf, mw.FormDataContentType())
	sr := parseStandardResponse(t, resp)
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	qaclB4R.NoError(t, json.Unmarshal(sr.Data, &a))
	assert.Equal(t, []string{user1UUID}, a.Delete)

	// verbosity=full resolves users to objects
	resp = doRequest(t, "GET", "/node/"+id+"/acl/?verbosity=full", user1Auth, nil, "")
	sr = parseStandardResponse(t, resp)
	qaclB4R.Equal(t, http.StatusOK, sr.Status)
	var full struct {
		Owner struct {
			Uuid     string `json:"uuid"`
			Username string `json:"username"`
		} `json:"owner"`
		Read []struct {
			Username string `json:"username"`
		} `json:"read"`
		Public map[string]bool `json:"public"`
	}
	qaclB4R.NoError(t, json.Unmarshal(sr.Data, &full), string(sr.Data))
	assert.Equal(t, user1UUID, full.Owner.Uuid)
	assert.Equal(t, "test_user1", full.Owner.Username)
	qaclB4R.Len(t, full.Read, 2)
	assert.Equal(t, "test_user1", full.Read[0].Username)
	assert.Equal(t, "test_user2", full.Read[1].Username)
	assert.Equal(t, map[string]bool{"read": false, "write": false, "delete": false}, full.Public)
	assert.NotContains(t, string(sr.Data), "password")
}

func TestB4AclPublicFlags(t *testing.T) {
	tag := qaclB4Tag(t)
	id := qaclB4Attrs(t, user1Auth, tag, nil)
	anonList := func() []string {
		t.Helper()
		pr, ids := qaclB4List(t, "", "query", url.Values{"qtag": {tag}})
		qaclB4R.Equal(t, http.StatusOK, pr.Status)
		return ids
	}

	assert.Empty(t, anonList())
	st, a := qaclB4Acl(t, "PUT", id, "public_read", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.True(t, a.Public.Read)
	assert.False(t, a.Public.Write)
	assert.Equal(t, []string{user1UUID}, a.Read, "public is not listed in read")
	assert.Equal(t, []string{id}, anonList())

	st, a = qaclB4Acl(t, "PUT", id, "public_write", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.True(t, a.Public.Read && a.Public.Write)
	assert.False(t, a.Public.Delete)
	st, a = qaclB4Acl(t, "POST", id, "public_delete", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.True(t, a.Public.Read && a.Public.Write && a.Public.Delete)

	st, a = qaclB4Acl(t, "DELETE", id, "public_read", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.False(t, a.Public.Read)
	assert.True(t, a.Public.Write && a.Public.Delete)
	assert.Empty(t, anonList())

	st, a = qaclB4Acl(t, "DELETE", id, "public_all", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.False(t, a.Public.Read || a.Public.Write || a.Public.Delete)
	st, a = qaclB4Acl(t, "PUT", id, "public_all", "", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)
	assert.True(t, a.Public.Read && a.Public.Write && a.Public.Delete)
	assert.Equal(t, []string{id}, anonList())

	// anonymous users can GET the ACL of a publicly readable node, never change it
	st, a = qaclB4Acl(t, "GET", id, "", "", "")
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, user1UUID, a.Owner)
	st, _ = qaclB4Acl(t, "GET", id, "read", "", "")
	assert.Equal(t, http.StatusOK, st)
	st, _ = qaclB4Acl(t, "PUT", id, "read", "users=test_user2", "")
	assert.Equal(t, http.StatusUnauthorized, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "public_read", "", "")
	assert.Equal(t, http.StatusUnauthorized, st)
}

func TestB4AclOwnerAndErrorCases(t *testing.T) {
	id := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)

	st, _ := qaclB4Acl(t, "PUT", id, "owner", "users=test_user1,test_user2", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st, "only one owner")
	st, _ = qaclB4Acl(t, "DELETE", id, "owner", "users=test_user1", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st, "owner cannot be deleted")
	st, _ = qaclB4Acl(t, "PUT", id, "read", "", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st, "users param required")
	st, _ = qaclB4Acl(t, "PUT", id, "bogus", "users=test_user2", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st, "invalid acl type")
	// invalid type is checked before the node is loaded
	st, _ = qaclB4Acl(t, "GET", qaclB4RandUUID(t), "bogus", "", user1Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "GET", qaclB4RandUUID(t), "read", "", user1Auth)
	assert.Equal(t, http.StatusNotFound, st)
	st, _ = qaclB4Acl(t, "GET", qaclB4RandUUID(t), "", "", user1Auth)
	assert.Equal(t, http.StatusNotFound, st)

	// CURRENT BEHAVIOUR (possible bug): an unknown username is silently created
	// as a new user (user.SetMongoInfo) and its fresh uuid added to the ACL.
	ghost := "qaclb4ghost" + qaclB4Rand(t, 4)
	st, a := qaclB4Acl(t, "PUT", id, "read", "users="+ghost, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	qaclB4R.Len(t, a.Read, 2)
	assert.Equal(t, user1UUID, a.Read[0])
	assert.NotEqual(t, user2UUID, a.Read[1])
	// an unknown but well-formed uuid is accepted verbatim
	u := qaclB4RandUUID(t)
	st, a = qaclB4Acl(t, "PUT", id, "write", "users="+u, user1Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, u}, a.Write)

	// admin may change ACLs of nodes it does not own
	st, a = qaclB4Acl(t, "PUT", id, "delete", "users=test_user2", adminAuth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Delete)
	st, a = qaclB4Acl(t, "GET", id, "", "", adminAuth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, user1UUID, a.Owner)
}

func TestB4AclNonOwnerRules(t *testing.T) {
	id := qaclB4Attrs(t, user1Auth, qaclB4Tag(t), nil)

	// user2 without any right
	st, _ := qaclB4Acl(t, "GET", id, "", "", user2Auth)
	assert.Equal(t, http.StatusUnauthorized, st)
	st, _ = qaclB4Acl(t, "GET", id, "", "", "")
	assert.Equal(t, http.StatusUnauthorized, st)
	st, _ = qaclB4Acl(t, "GET", id, "read", "", "")
	assert.Equal(t, http.StatusUnauthorized, st)

	st, _ = qaclB4Acl(t, "PUT", id, "all", "users=test_user2", user1Auth)
	qaclB4R.Equal(t, http.StatusOK, st)

	// user2 with read/write/delete but not owner
	st, a := qaclB4Acl(t, "GET", id, "", "", user2Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, user1UUID, a.Owner)
	// CURRENT BEHAVIOUR (possible bug): a non-owner cannot even GET a typed
	// ACL; without users= it is 400 "requires list of ... users", with users=
	// it is 400 "can only delete themselves".
	st, _ = qaclB4Acl(t, "GET", id, "read", "", user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "GET", id, "read", "users="+user2UUID, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "PUT", id, "read", "users="+user2UUID, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "PUT", id, "public_read", "", user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "public_read", "", user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "owner", "users="+user2UUID, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "read", "users=test_user1", user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = qaclB4Acl(t, "DELETE", id, "read", "users=test_user2,"+user1UUID, user2Auth)
	assert.Equal(t, http.StatusBadRequest, st)

	// removing oneself works, by username and by uuid, also for "all"
	st, a = qaclB4Acl(t, "DELETE", id, "write", "users=test_user2", user2Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Write)
	assert.Equal(t, []string{user1UUID, user2UUID}, a.Read)
	st, a = qaclB4Acl(t, "DELETE", id, "all", "users="+user2UUID, user2Auth)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, []string{user1UUID}, a.Read)
	assert.Equal(t, []string{user1UUID}, a.Delete)
	assert.Equal(t, http.StatusUnauthorized, qaclB4Status(t, "GET", "/node/"+id, user2Auth))
}

func TestB4QuerynodeAclFilters(t *testing.T) {
	tag := qaclB4Tag(t)
	n1 := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"read": "test_user2"}) // private
	n2 := qaclB4Attrs(t, user1Auth, tag, nil)                                          // read user2
	n3 := qaclB4Attrs(t, user1Auth, tag, nil)                                          // write+delete user2
	n4 := qaclB4Attrs(t, user1Auth, tag, nil)                                          // public read
	n5 := qaclB4Attrs(t, user2Auth, tag, nil)                                          // user2's, read user1

	for _, c := range []struct{ id, typ, users, auth string }{
		{n2, "read", "test_user2", user1Auth},
		{n3, "write", user2UUID, user1Auth},
		{n3, "delete", "test_user2", user1Auth},
		{n4, "public_read", "", user1Auth},
		{n5, "read", "test_user1", user2Auth},
	} {
		q := ""
		if c.users != "" {
			q = "users=" + c.users
		}
		st, _ := qaclB4Acl(t, "PUT", c.id, c.typ, q, c.auth)
		qaclB4R.Equal(t, http.StatusOK, st)
	}

	adm := func(kv ...string) []string { t.Helper(); return qaclB4QN(t, adminAuth, tag, kv...) }

	assert.ElementsMatch(t, []string{n1, n2, n3, n4, n5}, adm())
	assert.ElementsMatch(t, []string{n1, n2, n3, n4}, adm("owner", "test_user1"))
	assert.ElementsMatch(t, []string{n5}, adm("owner", user2UUID))
	assert.ElementsMatch(t, []string{n2, n5}, adm("read", "test_user2"))
	assert.ElementsMatch(t, []string{n2, n5}, adm("read", user2UUID))
	// comma separated users are ANDed
	assert.ElementsMatch(t, []string{n2, n5}, adm("read", "test_user1,test_user2"))
	assert.ElementsMatch(t, []string{n5}, adm("read", "test_user1,test_user2", "owner", "test_user2"))
	assert.ElementsMatch(t, []string{n3, n5}, adm("write", user2UUID))
	assert.ElementsMatch(t, []string{n3, n5}, adm("delete", "test_user2"))
	assert.ElementsMatch(t, []string{n4}, adm("public_read", ""))
	assert.ElementsMatch(t, []string{n4}, adm("public_read", "anything"))
	assert.Empty(t, adm("public_write", ""))
	assert.Empty(t, adm("public_delete", ""))
	assert.Empty(t, adm("public_owner", ""))
	// only the first value of a repeated ACL param is used
	assert.ElementsMatch(t, []string{n2, n5}, adm("read", "test_user2", "read", qaclB4RandUUID(t)))
	// unknown uuid: nothing
	assert.Empty(t, adm("owner", qaclB4RandUUID(t)))

	// ACL filters are ANDed with the caller's visibility
	assert.ElementsMatch(t, []string{n2, n4}, qaclB4QN(t, user2Auth, tag, "owner", "test_user1"))
	assert.ElementsMatch(t, []string{n4}, qaclB4QN(t, "", tag, "owner", "test_user1"))
	assert.ElementsMatch(t, []string{n4}, qaclB4QN(t, user2Auth, tag, "public_read", ""))

	// CURRENT BEHAVIOUR (possible bug): an unknown username in an ACL filter
	// is created as a new user by user.SetMongoInfo during a GET; result is
	// 200 with no matches instead of a 400.
	ghost := "qaclb4ghost" + qaclB4Rand(t, 4)
	pr, ids := qaclB4List(t, adminAuth, "querynode", url.Values{"attributes.qtag": {tag}, "read": {ghost}})
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.Empty(t, ids)

	// in query mode the same params are attribute filters
	assert.ElementsMatch(t, []string{n1}, qaclB4Q(t, tag, "read", "test_user2"))
}
