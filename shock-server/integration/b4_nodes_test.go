package integration_test

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// nodesB4File is one file part of a multipart request.
type nodesB4File struct {
	Field    string
	Filename string
	Content  []byte
}

// nodesB4Reply is a decoded API reply; Data keeps numbers as json.Number.
type nodesB4Reply struct {
	HTTP   int
	Status int
	Errors []string
	Raw    json.RawMessage // the "data" member, verbatim
	Body   []byte          // the whole response body, verbatim
}

// nodesB4Decode decodes JSON keeping numbers as json.Number.
func nodesB4Decode(t *testing.T, raw []byte) interface{} {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decoding %q: %v", string(raw), err)
	}
	return v
}

func nodesB4Multipart(t *testing.T, fields [][2]string, files []nodesB4File) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			t.Fatalf("writing field %s: %v", f[0], err)
		}
	}
	for _, f := range files {
		fw, err := w.CreateFormFile(f.Field, f.Filename)
		if err != nil {
			t.Fatalf("creating file part %s: %v", f.Field, err)
		}
		if _, err = fw.Write(f.Content); err != nil {
			t.Fatalf("writing file part %s: %v", f.Field, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("closing multipart writer: %v", err)
	}
	return &buf, w.FormDataContentType()
}

func nodesB4Do(t *testing.T, method, path, auth string, fields [][2]string, files []nodesB4File) nodesB4Reply {
	t.Helper()
	var resp *http.Response
	if fields == nil && files == nil {
		resp = doRequest(t, method, path, auth, nil, "")
	} else {
		body, ct := nodesB4Multipart(t, fields, files)
		resp = doRequest(t, method, path, auth, body, ct)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("reading response: %v", err)
	}
	rep := nodesB4Reply{HTTP: resp.StatusCode, Body: buf.Bytes()}
	var env struct {
		Status int             `json:"status"`
		Data   json.RawMessage `json:"data"`
		Error  []string        `json:"error"`
	}
	if err := json.Unmarshal(rep.Body, &env); err != nil {
		t.Fatalf("unmarshalling %s %s response %q: %v", method, path, buf.String(), err)
	}
	rep.Status, rep.Errors, rep.Raw = env.Status, env.Error, env.Data
	return rep
}

// nodesB4Create POSTs /node as user1 and registers cleanup if a node was created.
func nodesB4Create(t *testing.T, fields [][2]string, files []nodesB4File) nodesB4Reply {
	t.Helper()
	rep := nodesB4Do(t, "POST", "/node", user1Auth, fields, files)
	if rep.Status == http.StatusOK {
		var n struct {
			Id string `json:"id"`
		}
		if err := json.Unmarshal(rep.Raw, &n); err == nil && n.Id != "" {
			cleanupNode(t, user1Auth, n.Id)
		}
	}
	return rep
}

// nodesB4Obj returns the node (or any data object) as a decoded JSON object.
func nodesB4Obj(t *testing.T, rep nodesB4Reply) map[string]interface{} {
	t.Helper()
	m, ok := nodesB4Decode(t, rep.Raw).(map[string]interface{})
	if !ok {
		t.Fatalf("data is not a JSON object: %s", string(rep.Raw))
	}
	return m
}

func nodesB4ID(t *testing.T, rep nodesB4Reply) string {
	t.Helper()
	id, _ := nodesB4Obj(t, rep)["id"].(string)
	if id == "" {
		t.Fatalf("no node id in reply (status %d, errors %v): %s", rep.Status, rep.Errors, string(rep.Raw))
	}
	return id
}

// nodesB4Get does GET /node/{id} as user1 and returns the decoded node.
func nodesB4Get(t *testing.T, id string) map[string]interface{} {
	t.Helper()
	rep := nodesB4Do(t, "GET", "/node/"+id, user1Auth, nil, nil)
	if rep.Status != http.StatusOK {
		t.Fatalf("GET /node/%s: status %d errors %v", id, rep.Status, rep.Errors)
	}
	return nodesB4Obj(t, rep)
}

func nodesB4Keys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nodesB4Tag(t *testing.T) string {
	return fmt.Sprintf("%s-%d", strings.ReplaceAll(t.Name(), "/", "_"), time.Now().UnixNano())
}

// ---------------------------------------------------------------------------
// more helpers
// ---------------------------------------------------------------------------

// nodesB4QueryCount returns total_count of user1's nodes whose attribute b4q equals tag.
func nodesB4QueryCount(t *testing.T, tag string) string {
	t.Helper()
	rep := nodesB4Do(t, "GET", "/node?query&b4q="+url.QueryEscape(tag), user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	var env map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(rep.Body, &env))
	return string(env["total_count"])
}

// nodesB4J decodes a JSON literal the same way API replies are decoded.
func nodesB4J(t *testing.T, lit string) interface{} {
	t.Helper()
	return nodesB4Decode(t, []byte(lit))
}

func nodesB4Num(v interface{}) json.Number {
	n, _ := v.(json.Number)
	return n
}

func nodesB4Sub(t *testing.T, m map[string]interface{}, key string) map[string]interface{} {
	t.Helper()
	s, ok := m[key].(map[string]interface{})
	if !ok {
		t.Fatalf("%q is not an object: %v", key, m[key])
	}
	return s
}

// nodesB4Poll calls GET /node/{id} until ok(node) is true or 15s elapse.
func nodesB4Poll(t *testing.T, id string, ok func(n map[string]interface{}) bool) map[string]interface{} {
	t.Helper()
	var n map[string]interface{}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		n = nodesB4Get(t, id)
		if ok(n) {
			return n
		}
	}
	t.Fatalf("timeout waiting on node %s, last state: %v", id, n)
	return nil
}

func nodesB4Settled(n map[string]interface{}) bool {
	f, _ := n["file"].(map[string]interface{})
	return f != nil && f["locked"] == nil && nodesB4Num(f["size"]) != "0"
}

func nodesB4Download(t *testing.T, id string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?download", user1Auth, nil, "")
	defer resp.Body.Close()
	b, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading download: %v", err)
	}
	return resp.StatusCode, b
}

func nodesB4MD5(b []byte) string    { return fmt.Sprintf("%x", md5.Sum(b)) }
func nodesB4SHA256(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// nodesB4Upload creates a node holding content as file name.
func nodesB4Upload(t *testing.T, name string, content []byte, fields ...[2]string) string {
	t.Helper()
	rep := nodesB4Create(t, fields, []nodesB4File{{"upload", name, content}})
	if rep.Status != http.StatusOK {
		t.Fatalf("upload %s: status %d errors %v", name, rep.Status, rep.Errors)
	}
	return nodesB4ID(t, rep)
}

// nodesB4RawKeys returns the keys of the top-level JSON object raw in document order.
func nodesB4RawKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", string(raw))
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

var (
	// RFC3339 with an optional fraction and a zone suffix (Z or +hh:mm).
	nodesB4TimeRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
	// what a time read back from MongoDB looks like: millisecond precision, trailing zeros trimmed.
	nodesB4MilliRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,3})?(Z|[+-]\d{2}:\d{2})$`)
)

const nodesB4ZeroTime = "0001-01-01T00:00:00Z"

// nodesB4ParseTime asserts v is an RFC3339 string and returns the instant.
func nodesB4ParseTime(t *testing.T, v interface{}) time.Time {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("time value is not a string: %v", v)
	}
	if !nodesB4TimeRE.MatchString(s) {
		t.Fatalf("time %q does not look like RFC3339", s)
	}
	tm, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("time %q does not parse as RFC3339: %v", s, err)
	}
	return tm
}

// nodesB4Volatile removes the members of a node that differ run to run.
func nodesB4Volatile(n map[string]interface{}) map[string]interface{} {
	c := map[string]interface{}{}
	for k, v := range n {
		switch k {
		case "id", "version", "version_parts", "created_on":
		default:
			c[k] = v
		}
	}
	return c
}

var nodesB4NodeKeys = []string{"attributes", "created_on", "expiration", "file", "id", "indexes", "last_modified", "linkage", "locations", "parts", "priority", "restore", "tags", "type", "version", "version_parts"}
var nodesB4FileKeys = []string{"checksum", "created_on", "format", "locked", "name", "size", "virtual", "virtual_parts"}
var nodesB4IndexKeys = []string{"average_unit_size", "created_on", "locked", "total_units"}

// ---------------------------------------------------------------------------
// 1. attributes round-trip
// ---------------------------------------------------------------------------

type nodesB4AttrCase struct {
	name string
	in   string
	want string // expected attributes as returned; "" means identical to in
}

func nodesB4AttrCases() []nodesB4AttrCase {
	return []nodesB4AttrCase{
		{"nested_3_levels", `{"a":{"b":{"c":{"d":"deep","e":[1,2,{"f":null}]}}}}`, ""},
		{"mixed_array", `{"m":[1,"two",true,null,{"k":"v"},[1,[2,[3]]],1.5,false]}`, ""},
		{"array_of_objects", `{"rows":[{"id":1,"n":"a"},{"id":2,"n":"b","sub":{"x":[1,2]}},{}]}`, ""},
		{"small_ints", `{"zero":0,"one":1,"minus":-1,"hundred":100,"i32max":2147483647,"i32min":-2147483648}`, ""},
		{"over_int32", `{"a":2147483648,"b":-2147483649,"c":4294967296,"d":1099511627776}`, ""},
		{"around_2_53", `{"max_safe":9007199254740991,"two53":9007199254740992,"neg_safe":-9007199254740991}`, ""},
		{"over_2_53_loses_precision", `{"a":9007199254740993,"b":9223372036854775807,"c":-9223372036854775808}`, `{"a":9007199254740992,"b":9223372036854776000,"c":-9223372036854776000}`},
		{"beyond_int64", `{"a":123456789012345678901234567890}`, `{"a":1.2345678901234568e+29}`},
		{"floats", `{"half":1.5,"neg":-0.25,"pi":3.141592653589793,"tenth":0.1}`, ""},
		{"float_formats", `{"a":1.0,"b":1E3,"c":2.50,"d":1e21,"e":1e-7,"f":5e-324,"g":1.7976931348623157e308}`, `{"a":1,"b":1000,"c":2.5,"d":1e+21,"e":1e-7,"f":5e-324,"g":1.7976931348623157e+308}`},
		{"negative_zero", `{"z":-0}`, ""},
		{"booleans", `{"t":true,"f":false}`, ""},
		{"null_value", `{"n":null,"o":{"n":null},"a":[null]}`, ""},
		{"empty_containers", `{"o":{},"a":[],"nested":{"o":{},"a":[[],{}]}}`, ""},
		{"empty_object", `{}`, ""},
		{"empty_string_value", `{"e":""}`, ""},
		{"unicode", `{"jp":"日本語","accents":"héllo wörld ñ","greek":"αβγ","emoji":"😀🎉👍🏽","mixed":"a日😀b","key_日本":"v"}`, ""},
		{"escapes", `{"q":"say \"hi\"","bs":"a\\b","nl":"l1\nl2","tab":"a\tb","slash":"a/b","ctl":"\u0001\u001f","html":"<a href=\"x\">&amp;</a>"}`, `{"q":"say \"hi\"","bs":"a\\b","nl":"l1\nl2","tab":"a\tb","slash":"a/b","ctl":"\u0001\u001f","html":"<a href=\"x\">&amp;</a>"}`},
		{"nul_in_string_value", `{"s":"a\u0000b"}`, ""},
		{"dotted_keys", `{"a.b":1,"c":{"d.e":2,"f.g.h":[{"i.j":3}]}}`, ""},
		{"dollar_keys", `{"$a":1,"b":{"$c":2,"d$":3},"$set":{"x":1}}`, ""},
		{"odd_keys", `{"":"emptykey"," ":"space","a b":1,"k-1":2,"0":3,"UPPER":4,"id":"not-the-node-id","_id":"x"}`, ""},
		{"long_string_3000", `{"long":"` + strings.Repeat("abcdefghij", 300) + `"}`, ""},
		{"many_keys", func() string {
			var parts []string
			for i := 0; i < 200; i++ {
				parts = append(parts, fmt.Sprintf(`"key%03d":%d`, i, i))
			}
			return "{" + strings.Join(parts, ",") + "}"
		}(), ""},
		{"deep_nesting_20", strings.Repeat(`{"n":`, 20) + `"bottom"` + strings.Repeat(`}`, 20), ""},
		{"dup_keys_last_wins", `{"a":1,"a":2}`, `{"a":2}`},
	}
}

func TestNodesB4AttributesRoundTrip(t *testing.T) {
	for _, mode := range []string{"file_part", "attributes_str"} {
		for _, c := range nodesB4AttrCases() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				var fields [][2]string
				var files []nodesB4File
				if mode == "file_part" {
					files = []nodesB4File{{"attributes", "attr.json", []byte(c.in)}}
				} else {
					fields = [][2]string{{"attributes_str", c.in}}
				}
				if mode == "attributes_str" && len(c.in) > 3500 {
					t.Skip("attributes_str is truncated near 4KB; see TestNodesB4AttributesStrTruncation")
				}
				rep := nodesB4Create(t, fields, files)
				if rep.Status != http.StatusOK {
					t.Fatalf("create failed: %d %v", rep.Status, rep.Errors)
				}
				want := c.want
				if want == "" {
					want = c.in
				}
				expected := nodesB4J(t, want)
				created := nodesB4Obj(t, rep)
				assert.Equal(t, expected, created["attributes"], "attributes in create reply")
				id := nodesB4ID(t, rep)
				got := nodesB4Get(t, id)
				assert.Equal(t, expected, got["attributes"], "attributes from GET")
				assert.Equal(t, nodesB4AttrVer(t, expected), nodesB4Sub(t, got, "version_parts")["attributes_ver"], "attributes_ver")
				assert.Equal(t, created["version"], got["version"], "version unchanged between create reply and GET")
				if m, ok := expected.(map[string]interface{}); ok {
					assert.Equal(t, nodesB4Keys(m), nodesB4Keys(got["attributes"].(map[string]interface{})), "key set")
				}
			})
		}
	}
}

// nodesB4AttrVer mirrors node.UpdateVersion: md5 of the byte-sorted JSON of the attributes.
func nodesB4AttrVer(t *testing.T, attrs interface{}) string {
	t.Helper()
	j, err := json.Marshal(attrs)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(j, func(a, b int) bool { return j[a] < j[b] })
	return nodesB4MD5(j)
}

func nodesB4AttrFields(mode, attrs string) ([][2]string, []nodesB4File) {
	if mode == "file_part" {
		return nil, []nodesB4File{{"attributes", "attr.json", []byte(attrs)}}
	}
	return [][2]string{{"attributes_str", attrs}}, nil
}

var nodesB4Modes = []string{"file_part", "attributes_str"}

func TestNodesB4AttributesNonObject(t *testing.T) {
	// CURRENT BEHAVIOUR (possible bug): any valid JSON value is accepted as attributes, not just objects.
	cases := []struct{ name, in, ver string }{
		{"array", `[1,2]`, "a206f8f92b168331fdf7577da434838b"},
		{"string", `"str"`, "bd289521aadc978b94f4e888234fbccb"},
		{"number", `5`, "e4da3b7fbbce2345d7772b0674a318d5"},
		{"true", `true`, "b0076940b0111f6efeb8f439418d9449"},
		{"null", `null`, "2d7c3414972b950f3d6fa91b32e7920f"},
	}
	for _, mode := range nodesB4Modes {
		for _, c := range cases {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				fields, files := nodesB4AttrFields(mode, c.in)
				rep := nodesB4Create(t, fields, files)
				if rep.Status != http.StatusOK {
					t.Fatalf("create failed: %d %v", rep.Status, rep.Errors)
				}
				want := nodesB4J(t, c.in)
				assert.Equal(t, want, nodesB4Obj(t, rep)["attributes"])
				got := nodesB4Get(t, nodesB4ID(t, rep))
				assert.Equal(t, want, got["attributes"])
				assert.Equal(t, c.ver, nodesB4Sub(t, got, "version_parts")["attributes_ver"])
			})
		}
	}
}

func TestNodesB4AttributesAbsentIsNull(t *testing.T) {
	rep := nodesB4Create(t, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	n := nodesB4Obj(t, rep)
	got := nodesB4Get(t, nodesB4ID(t, rep))
	for _, m := range []map[string]interface{}{n, got} {
		v, present := m["attributes"]
		assert.True(t, present, "attributes member present")
		assert.Nil(t, v)
	}
	// same hash as an explicit JSON null
	assert.Equal(t, "2d7c3414972b950f3d6fa91b32e7920f", nodesB4Sub(t, got, "version_parts")["attributes_ver"])
}

func TestNodesB4AttributesInvalid(t *testing.T) {
	const create = "err@node_Create: (node.CreateNodeUpload) (node.Update) "
	cases := []struct {
		name   string
		fields [][2]string
		files  []nodesB4File
		err    string
	}{
		{"file_bad_json", nil, []nodesB4File{{"attributes", "a.json", []byte(`{bad`)}}, create + "(node.SetAttributes) invalid character 'b' looking for beginning of object key string"},
		{"str_bad_json", [][2]string{{"attributes_str", `{bad`}}, nil, create + "(node.SetAttributesFromString) invalid character 'b' looking for beginning of object key string"},
		{"file_empty", nil, []nodesB4File{{"attributes", "a.json", []byte(``)}}, create + "(node.SetAttributes) unexpected end of JSON input"},
		{"file_trailing_data", nil, []nodesB4File{{"attributes", "a.json", []byte(`{"a":1} trailing`)}}, create + "(node.SetAttributes) invalid character 't' after top-level value"},
		{"str_trailing_data", [][2]string{{"attributes_str", `{"a":1} trailing`}}, nil, create + "(node.SetAttributesFromString) invalid character 't' after top-level value"},
		{"file_truncated", nil, []nodesB4File{{"attributes", "a.json", []byte(`{"a":[1,2`)}}, create + "(node.SetAttributes) unexpected end of JSON input"},
		{"both_file_and_str", [][2]string{{"attributes_str", `{"s":1}`}}, []nodesB4File{{"attributes", "a.json", []byte(`{"f":1}`)}}, create + "Cannot define an attributes file and an attributes_str parameter in the same request."},
		// an empty value reaches the handler as "" and fails JSON decoding
		{"str_empty_value", [][2]string{{"attributes_str", ``}}, nil, create + "(node.SetAttributesFromString) unexpected end of JSON input"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := nodesB4Create(t, c.fields, c.files)
			assert.Equal(t, http.StatusBadRequest, rep.HTTP)
			assert.Equal(t, http.StatusBadRequest, rep.Status)
			assert.Equal(t, []string{c.err}, rep.Errors)
			assert.Equal(t, "null", string(rep.Raw))
		})
	}
}

func TestNodesB4AttributesStrTruncation(t *testing.T) {
	// non-file multipart values are read whole, however many reads that takes
	for _, n := range []int{600, 10000} {
		long := `{"long":"` + strings.Repeat("abcdefghij", n) + `"}`
		rep := nodesB4Create(t, [][2]string{{"attributes_str", long}}, nil)
		assert.Equal(t, http.StatusOK, rep.Status, "%d bytes: %v", len(long), rep.Errors)
		id := nodesB4ID(t, rep)
		assert.Equal(t, nodesB4J(t, long), nodesB4Obj(t, rep)["attributes"])
		assert.Equal(t, nodesB4J(t, long), nodesB4Get(t, id)["attributes"])

		// PUT replaces the attributes with the full value too
		repl := `{"repl":"` + strings.Repeat("0123456789", n) + `"}`
		p := nodesB4Put(t, id, [][2]string{{"attributes_str", repl}}, nil)
		assert.Equal(t, http.StatusOK, p.Status, "%d bytes: %v", len(repl), p.Errors)
		assert.Equal(t, nodesB4J(t, repl), nodesB4Get(t, id)["attributes"])
	}

	// a value above the 16 MiB cap is rejected, not truncated
	over := strings.Repeat("x", 16*1024*1024+1)
	rep := nodesB4Create(t, [][2]string{{"attributes_str", over}}, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"err@node_Create: unable to parse form: param attributes_str is larger than the limit of 16777216 bytes"}, rep.Errors)

	// the same document as a file part is not limited
	long := `{"long":"` + strings.Repeat("abcdefghij", 600) + `"}`
	rep = nodesB4Create(t, nil, []nodesB4File{{"attributes", "a.json", []byte(long)}})
	assert.Equal(t, http.StatusOK, rep.Status)
	assert.Equal(t, nodesB4J(t, long), nodesB4Get(t, nodesB4ID(t, rep))["attributes"])

	huge := `{"huge":"` + strings.Repeat("x", 300000) + `"}`
	rep = nodesB4Create(t, nil, []nodesB4File{{"attributes", "a.json", []byte(huge)}})
	assert.Equal(t, http.StatusOK, rep.Status)
	assert.Equal(t, nodesB4J(t, huge), nodesB4Get(t, nodesB4ID(t, rep))["attributes"])
}

func TestNodesB4AttributesKeyOrder(t *testing.T) {
	in := `{"zeta":1,"alpha":{"y":1,"b":2,"m":3},"Mid":[{"b":1,"a":2}],"é":0}`
	// encoding/json writes map keys sorted by byte value, wherever the map came from
	want := `{"Mid":[{"a":2,"b":1}],"alpha":{"b":2,"m":3,"y":1},"zeta":1,"é":0}`
	for _, mode := range nodesB4Modes {
		t.Run(mode, func(t *testing.T) {
			fields, files := nodesB4AttrFields(mode, in)
			rep := nodesB4Create(t, fields, files)
			var c struct {
				Attributes json.RawMessage `json:"attributes"`
			}
			assert.NoError(t, json.Unmarshal(rep.Raw, &c))
			assert.Equal(t, want, string(c.Attributes), "create reply")
			get := nodesB4Do(t, "GET", "/node/"+nodesB4ID(t, rep), user1Auth, nil, nil)
			assert.NoError(t, json.Unmarshal(get.Raw, &c))
			assert.Equal(t, want, string(c.Attributes), "GET reply")
		})
	}
}

// ---------------------------------------------------------------------------
// 2. PUT replacing attributes, copy_data / copy_attributes / copy_indexes
// ---------------------------------------------------------------------------

func nodesB4Put(t *testing.T, id string, fields [][2]string, files []nodesB4File) nodesB4Reply {
	t.Helper()
	if fields == nil && files == nil {
		fields = [][2]string{}
	}
	return nodesB4Do(t, "PUT", "/node/"+id, user1Auth, fields, files)
}

func TestNodesB4PutReplacesAttributes(t *testing.T) {
	rep := nodesB4Create(t, [][2]string{{"attributes_str", `{"first":{"deep":[1,2,3]},"keep":"no"}`}}, nil)
	id := nodesB4ID(t, rep)
	v0 := nodesB4Obj(t, rep)["version"]

	// attributes_str replaces the whole document rather than merging
	p := nodesB4Put(t, id, [][2]string{{"attributes_str", `{"second":2}`}}, nil)
	assert.Equal(t, http.StatusOK, p.Status)
	n := nodesB4Obj(t, p)
	assert.Equal(t, nodesB4J(t, `{"second":2}`), n["attributes"])
	assert.NotEqual(t, v0, n["version"])
	assert.Equal(t, nodesB4AttrVer(t, n["attributes"]), nodesB4Sub(t, n, "version_parts")["attributes_ver"])
	assert.Equal(t, nodesB4J(t, `{"second":2}`), nodesB4Get(t, id)["attributes"])

	// the attributes file part replaces it again
	p = nodesB4Put(t, id, nil, []nodesB4File{{"attributes", "a.json", []byte(`{"third":{"x":[{"y":9007199254740991}]}}`)}})
	assert.Equal(t, http.StatusOK, p.Status)
	assert.Equal(t, nodesB4J(t, `{"third":{"x":[{"y":9007199254740991}]}}`), nodesB4Get(t, id)["attributes"])

	// an invalid document is rejected and leaves the stored attributes alone
	p = nodesB4Put(t, id, [][2]string{{"attributes_str", `{bad`}}, nil)
	assert.Equal(t, http.StatusBadRequest, p.HTTP)
	assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.SetAttributesFromString) invalid character 'b' looking for beginning of object key string"}, p.Errors)
	assert.Equal(t, nodesB4J(t, `{"third":{"x":[{"y":9007199254740991}]}}`), nodesB4Get(t, id)["attributes"])

	// both at once is rejected
	p = nodesB4Put(t, id, [][2]string{{"attributes_str", `{"s":1}`}}, []nodesB4File{{"attributes", "a.json", []byte(`{"f":1}`)}})
	assert.Equal(t, http.StatusBadRequest, p.HTTP)
	assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": Cannot define an attributes file and an attributes_str parameter in the same request."}, p.Errors)

	// an empty object is a valid replacement
	p = nodesB4Put(t, id, [][2]string{{"attributes_str", `{}`}}, nil)
	assert.Equal(t, http.StatusOK, p.Status)
	assert.Equal(t, nodesB4J(t, `{}`), nodesB4Get(t, id)["attributes"])

	// and so is null
	p = nodesB4Put(t, id, [][2]string{{"attributes_str", `null`}}, nil)
	assert.Equal(t, http.StatusOK, p.Status)
	assert.Nil(t, nodesB4Get(t, id)["attributes"])
	assert.Equal(t, "2d7c3414972b950f3d6fa91b32e7920f", nodesB4Sub(t, nodesB4Get(t, id), "version_parts")["attributes_ver"])
}

func TestNodesB4PutSameAttributesKeepsAttributesVer(t *testing.T) {
	const doc = `{"a":{"b":[1,2,{"c":"d"}]},"n":2147483648}`
	rep := nodesB4Create(t, [][2]string{{"attributes_str", doc}}, nil)
	id := nodesB4ID(t, rep)
	ver := nodesB4Sub(t, nodesB4Obj(t, rep), "version_parts")["attributes_ver"]
	p := nodesB4Put(t, id, [][2]string{{"attributes_str", doc}}, nil)
	assert.Equal(t, ver, nodesB4Sub(t, nodesB4Obj(t, p), "version_parts")["attributes_ver"])
	assert.Equal(t, ver, nodesB4Sub(t, nodesB4Get(t, id), "version_parts")["attributes_ver"])
}

func TestNodesB4PutLoadSaveChangesFileAndIndexVersions(t *testing.T) {
	// CURRENT BEHAVIOUR (possible bug): the version hashes cover the node as marshalled in memory. The node returned
	// by create has nanosecond times and nil slices, the stored one has millisecond times and empty slices, so
	// the first no-op PUT changes file_ver and indexes_ver (and with them "version") although nothing changed.
	id := nodesB4Upload(t, "ver.txt", []byte("version test\n"))
	before := nodesB4Get(t, id)
	bp := nodesB4Sub(t, before, "version_parts")
	p := nodesB4Obj(t, nodesB4Put(t, id, [][2]string{{"priority", "1"}}, nil))
	pp := nodesB4Sub(t, p, "version_parts")
	assert.NotEqual(t, before["version"], p["version"])
	assert.NotEqual(t, bp["file_ver"], pp["file_ver"])
	assert.NotEqual(t, bp["indexes_ver"], pp["indexes_ver"])
	assert.Equal(t, bp["attributes_ver"], pp["attributes_ver"])
	assert.Equal(t, bp["acl_ver"], pp["acl_ver"])
	// once through a load/save cycle the hashes are stable
	p2 := nodesB4Obj(t, nodesB4Put(t, id, [][2]string{{"priority", "2"}}, nil))
	assert.Equal(t, p["version"], p2["version"])
	assert.Equal(t, pp, nodesB4Sub(t, p2, "version_parts"))
	assert.Equal(t, p["version"], nodesB4Get(t, id)["version"])
}

func TestNodesB4CopyData(t *testing.T) {
	content := []byte("copy me\nline two\n")
	srcID := nodesB4Upload(t, "source.txt", content, [2]string{"attributes_str", `{"src":1,"x":{"y":[1,2]}}`}, [2]string{"format", "text"})
	rep := nodesB4Do(t, "PUT", "/node/"+srcID+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	src := nodesB4Poll(t, srcID, func(n map[string]interface{}) bool {
		l, ok := nodesB4Sub(t, n, "indexes")["line"].(map[string]interface{})
		return ok && l["locked"] == nil && nodesB4Num(l["total_units"]) != "0"
	})
	srcFile := nodesB4Sub(t, src, "file")
	srcIdx := nodesB4Sub(t, src, "indexes")
	assert.Equal(t, []string{"line", "size"}, nodesB4Keys(srcIdx))

	sameFile := func(t *testing.T, n map[string]interface{}) {
		f := nodesB4Sub(t, n, "file")
		assert.Equal(t, "source.txt", f["name"])
		assert.Equal(t, nodesB4J(t, "17"), f["size"])
		assert.Equal(t, srcFile["checksum"], f["checksum"])
		assert.Equal(t, nodesB4MD5(content), nodesB4Sub(t, f, "checksum")["md5"])
		assert.Equal(t, nodesB4SHA256(content), nodesB4Sub(t, f, "checksum")["sha256"])
		assert.Equal(t, "text", f["format"])
		assert.Equal(t, false, f["virtual"])
		assert.Nil(t, f["locked"])
		assert.Equal(t, "copy", n["type"])
		code, body := nodesB4Download(t, n["id"].(string))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, content, body)
	}
	cases := []struct {
		name      string
		fields    [][2]string
		attrs     interface{}
		idxKeys   []string
		attrVer   string
		attrsNote string
	}{
		{"copy_data_only", [][2]string{{"copy_data", srcID}}, nil, []string{"size"}, "", ""},
		{"copy_attributes", [][2]string{{"copy_data", srcID}, {"copy_attributes", "1"}}, nodesB4J(t, `{"src":1,"x":{"y":[1,2]}}`), []string{"size"}, "", ""},
		{"copy_attributes_true", [][2]string{{"copy_data", srcID}, {"copy_attributes", "true"}}, nodesB4J(t, `{"src":1,"x":{"y":[1,2]}}`), []string{"size"}, "", ""},
		// copy_attributes is parsed as a boolean: "0" / "false" do not copy
		{"copy_attributes_zero", [][2]string{{"copy_data", srcID}, {"copy_attributes", "0"}}, nil, []string{"size"}, "", ""},
		{"copy_attributes_false", [][2]string{{"copy_data", srcID}, {"copy_attributes", "false"}}, nil, []string{"size"}, "", ""},
		{"copy_indexes", [][2]string{{"copy_data", srcID}, {"copy_indexes", "1"}}, nil, []string{"line", "size"}, "", ""},
		{"copy_indexes_true", [][2]string{{"copy_data", srcID}, {"copy_indexes", "true"}}, nil, []string{"line", "size"}, "", ""},
		// same for copy_indexes: "0" / "false" copy only the size index
		{"copy_indexes_zero", [][2]string{{"copy_data", srcID}, {"copy_indexes", "0"}}, nil, []string{"size"}, "", ""},
		{"copy_indexes_false", [][2]string{{"copy_data", srcID}, {"copy_indexes", "false"}}, nil, []string{"size"}, "", ""},
		{"copy_both", [][2]string{{"copy_data", srcID}, {"copy_attributes", "1"}, {"copy_indexes", "1"}}, nodesB4J(t, `{"src":1,"x":{"y":[1,2]}}`), []string{"line", "size"}, "", ""},
		{"attributes_str_wins_over_copy_attributes", [][2]string{{"copy_data", srcID}, {"copy_attributes", "1"}, {"attributes_str", `{"own":1}`}}, nodesB4J(t, `{"own":1}`), []string{"size"}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := nodesB4Create(t, c.fields, nil)
			if rep.Status != http.StatusOK {
				t.Fatalf("create failed: %d %v", rep.Status, rep.Errors)
			}
			created := nodesB4Obj(t, rep)
			id := nodesB4ID(t, rep)
			assert.NotEqual(t, srcID, id)
			for _, n := range []map[string]interface{}{created, nodesB4Get(t, id)} {
				sameFile(t, n)
				assert.Equal(t, c.attrs, n["attributes"])
				assert.Equal(t, c.idxKeys, nodesB4Keys(nodesB4Sub(t, n, "indexes")))
				assert.Equal(t, nodesB4AttrVer(t, c.attrs), nodesB4Sub(t, n, "version_parts")["attributes_ver"])
			}
			got := nodesB4Get(t, id)
			// the copy's file was written now, indexes keep the source's values
			assert.NotEqual(t, srcFile["created_on"], nodesB4Sub(t, got, "file")["created_on"])
			assert.Equal(t, srcIdx["size"], nodesB4Sub(t, got, "indexes")["size"])
			if l, ok := nodesB4Sub(t, got, "indexes")["line"]; ok {
				assert.Equal(t, srcIdx["line"], l)
			}
			assert.Equal(t, nodesB4Sub(t, srcIdx, "size")["total_units"], nodesB4Sub(t, nodesB4Sub(t, got, "indexes"), "size")["total_units"])
		})
	}

	t.Run("invalid_copy_flag", func(t *testing.T) {
		for _, flag := range []string{"copy_attributes", "copy_indexes"} {
			for _, bad := range []string{"yes", "2"} {
				tag := nodesB4Tag(t)
				rep := nodesB4Create(t, [][2]string{{"copy_data", srcID}, {flag, bad}, {"attributes_str", fmt.Sprintf(`{"b4q":%q}`, tag)}}, nil)
				assert.Equal(t, http.StatusBadRequest, rep.HTTP)
				assert.Equal(t, []string{fmt.Sprintf("err@node_Create: (node.CreateNodeUpload) (node.Update) invalid %s value %q: must be a boolean (1, true, 0 or false)", flag, bad)}, rep.Errors)
				// no node is left behind
				assert.Equal(t, "0", nodesB4QueryCount(t, tag))
			}
		}
	})

	t.Run("copy_attributes_without_copy_data_is_ignored", func(t *testing.T) {
		rep := nodesB4Create(t, [][2]string{{"copy_attributes", "1"}}, nil)
		assert.Equal(t, http.StatusOK, rep.Status)
		assert.Nil(t, nodesB4Obj(t, rep)["attributes"])
		assert.Equal(t, "", nodesB4Sub(t, nodesB4Obj(t, rep), "file")["name"])
	})

	t.Run("unknown_source", func(t *testing.T) {
		for _, bad := range []string{"bogus", "00000000-0000-0000-0000-000000000000"} {
			rep := nodesB4Create(t, [][2]string{{"copy_data", bad}}, nil)
			assert.Equal(t, http.StatusNotFound, rep.HTTP)
			assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) source node not found: " + bad}, rep.Errors)
		}
	})

	t.Run("copy_survives_source_delete", func(t *testing.T) {
		tmp := nodesB4Upload(t, "tmp.txt", []byte("temporary\n"))
		cp := nodesB4ID(t, nodesB4Create(t, [][2]string{{"copy_data", tmp}}, nil))
		d := nodesB4Do(t, "DELETE", "/node/"+tmp, user1Auth, nil, nil)
		assert.Equal(t, http.StatusOK, d.Status)
		code, body := nodesB4Download(t, cp)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, []byte("temporary\n"), body)
	})

	t.Run("put_copy_data_onto_existing_node", func(t *testing.T) {
		id := nodesB4ID(t, nodesB4Create(t, [][2]string{{"attributes_str", `{"old":1}`}}, nil))
		p := nodesB4Put(t, id, [][2]string{{"copy_data", srcID}, {"copy_attributes", "1"}, {"copy_indexes", "1"}}, nil)
		assert.Equal(t, http.StatusOK, p.Status)
		for _, n := range []map[string]interface{}{nodesB4Obj(t, p), nodesB4Get(t, id)} {
			sameFile(t, n)
			assert.Equal(t, nodesB4J(t, `{"src":1,"x":{"y":[1,2]}}`), n["attributes"])
			assert.Equal(t, []string{"line", "size"}, nodesB4Keys(nodesB4Sub(t, n, "indexes")))
		}
		// the node now has a file, a second copy is refused
		p = nodesB4Put(t, id, [][2]string{{"copy_data", srcID}}, nil)
		assert.Equal(t, http.StatusBadRequest, p.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": Node file immutable"}, p.Errors)
	})
}

// ---------------------------------------------------------------------------
// 3. tags, linkage, priority, expiration, type, format, file_name
// ---------------------------------------------------------------------------

func TestNodesB4Tags(t *testing.T) {
	rep := nodesB4Create(t, [][2]string{{"tags", "héllo,日本,😀,a,,b, spaced ,a"}}, nil)
	id := nodesB4ID(t, rep)
	// duplicates are dropped, the empty element and surrounding spaces are kept, order is kept
	want := nodesB4J(t, `["héllo","日本","😀","a","","b"," spaced "]`)
	assert.Equal(t, want, nodesB4Obj(t, rep)["tags"])
	assert.Equal(t, want, nodesB4Get(t, id)["tags"])

	// PUT appends to the existing tags (skipping ones already present) rather than replacing them
	p := nodesB4Obj(t, nodesB4Put(t, id, [][2]string{{"tags", "b,new1,new2,a"}}, nil))
	want = nodesB4J(t, `["héllo","日本","😀","a","","b"," spaced ","new1","new2"]`)
	assert.Equal(t, want, p["tags"])
	assert.Equal(t, want, nodesB4Get(t, id)["tags"])

	// create without tags: null in the create reply, [] when read back
	rep = nodesB4Create(t, nil, nil)
	assert.Nil(t, nodesB4Obj(t, rep)["tags"])
	assert.Equal(t, []interface{}{}, nodesB4Get(t, nodesB4ID(t, rep))["tags"])

	// an empty value is the empty tag list string: one empty tag
	rep = nodesB4Create(t, [][2]string{{"tags", ""}}, nil)
	assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
	assert.Equal(t, nodesB4J(t, `[""]`), nodesB4Get(t, nodesB4ID(t, rep))["tags"])
}

func TestNodesB4Linkage(t *testing.T) {
	rep := nodesB4Create(t, [][2]string{{"linkage", "rél"}, {"ids", "ü,ö,,x"}, {"operation", "😀"}}, nil)
	id := nodesB4ID(t, rep)
	want := nodesB4J(t, `[{"relation":"rél","ids":["ü","ö","","x"],"operation":"😀"}]`)
	assert.Equal(t, want, nodesB4Obj(t, rep)["linkage"])
	assert.Equal(t, want, nodesB4Get(t, id)["linkage"])

	// the JSON member order of a linkage entry
	var l struct {
		Linkage []json.RawMessage `json:"linkage"`
	}
	assert.NoError(t, json.Unmarshal(rep.Raw, &l))
	assert.Equal(t, []string{"relation", "ids", "operation"}, nodesB4RawKeys(t, l.Linkage[0]))

	// PUT appends another entry; operation defaults to ""
	p := nodesB4Obj(t, nodesB4Put(t, id, [][2]string{{"linkage", "child"}, {"ids", "y1"}}, nil))
	want = nodesB4J(t, `[{"relation":"rél","ids":["ü","ö","","x"],"operation":"😀"},{"relation":"child","ids":["y1"],"operation":""}]`)
	assert.Equal(t, want, p["linkage"])
	assert.Equal(t, want, nodesB4Get(t, id)["linkage"])

	// ids without linkage are ignored, linkage without ids is an error
	rep = nodesB4Create(t, [][2]string{{"ids", "x"}}, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	assert.Nil(t, nodesB4Obj(t, rep)["linkage"])
	rep = nodesB4Create(t, [][2]string{{"linkage", "x"}}, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) missing ids for updating relatives"}, rep.Errors)
}

func TestNodesB4Priority(t *testing.T) {
	ok := []struct{ in, want string }{
		{"0", "0"}, {"7", "7"}, {"-3", "-3"}, {"+5", "5"}, {"007", "7"},
		{"2147483647", "2147483647"}, {"2147483648", "2147483648"},
		{"9223372036854775807", "9223372036854775807"}, {"-9223372036854775808", "-9223372036854775808"},
	}
	for _, c := range ok {
		t.Run("ok_"+c.in, func(t *testing.T) {
			rep := nodesB4Create(t, [][2]string{{"priority", c.in}}, nil)
			assert.Equal(t, http.StatusOK, rep.Status)
			assert.Equal(t, json.Number(c.want), nodesB4Obj(t, rep)["priority"])
			assert.Equal(t, json.Number(c.want), nodesB4Get(t, nodesB4ID(t, rep))["priority"])
		})
	}
	for _, in := range []string{"9223372036854775808", "1.5", " 5", "abc", "1e3"} {
		t.Run("bad_"+in, func(t *testing.T) {
			rep := nodesB4Create(t, [][2]string{{"priority", in}}, nil)
			assert.Equal(t, http.StatusBadRequest, rep.HTTP)
			assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) priority must be an integer"}, rep.Errors)
		})
	}
	t.Run("default_and_put", func(t *testing.T) {
		rep := nodesB4Create(t, nil, nil)
		id := nodesB4ID(t, rep)
		assert.Equal(t, json.Number("0"), nodesB4Obj(t, rep)["priority"])
		p := nodesB4Put(t, id, [][2]string{{"priority", "-4"}}, nil)
		assert.Equal(t, json.Number("-4"), nodesB4Obj(t, p)["priority"])
		assert.Equal(t, json.Number("-4"), nodesB4Get(t, id)["priority"])
		p = nodesB4Put(t, id, [][2]string{{"priority", "x"}}, nil)
		assert.Equal(t, http.StatusBadRequest, p.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": priority must be an integer"}, p.Errors)
		assert.Equal(t, json.Number("-4"), nodesB4Get(t, id)["priority"])
	})
}

func TestNodesB4TypeFormatFileName(t *testing.T) {
	// CURRENT BEHAVIOUR (possible bug): an unknown or reserved type on create is silently ignored.
	for _, ty := range []string{"bogus", "basic", "parts", "copy"} {
		rep := nodesB4Create(t, [][2]string{{"type", ty}}, nil)
		assert.Equal(t, http.StatusOK, rep.Status, ty)
		assert.Equal(t, "basic", nodesB4Obj(t, rep)["type"], ty)
	}
	rep := nodesB4Create(t, [][2]string{{"format", "日本"}, {"file_name", "fïle 日本 😀.txt"}}, nil)
	id := nodesB4ID(t, rep)
	for _, n := range []map[string]interface{}{nodesB4Obj(t, rep), nodesB4Get(t, id)} {
		f := nodesB4Sub(t, n, "file")
		assert.Equal(t, "日本", f["format"])
		assert.Equal(t, "fïle 日本 😀.txt", f["name"])
		assert.Equal(t, json.Number("0"), f["size"])
	}
	// the uploaded file name is stored, utf-8 intact; file_name overrides it
	id = nodesB4Upload(t, "ü 日本 😀.txt", []byte("x"))
	assert.Equal(t, "ü 日本 😀.txt", nodesB4Sub(t, nodesB4Get(t, id), "file")["name"])
	id = nodesB4Upload(t, "orig.txt", []byte("x"), [2]string{"file_name", "override.txt"})
	assert.Equal(t, "override.txt", nodesB4Sub(t, nodesB4Get(t, id), "file")["name"])
	// file_name can be changed later even though the file is set
	p := nodesB4Put(t, id, [][2]string{{"file_name", "again.txt"}, {"format", "fasta"}}, nil)
	assert.Equal(t, http.StatusOK, p.Status)
	f := nodesB4Sub(t, nodesB4Get(t, id), "file")
	assert.Equal(t, "again.txt", f["name"])
	assert.Equal(t, "fasta", f["format"])
	// type cannot be changed on a node that has a file
	p = nodesB4Put(t, id, [][2]string{{"type", "virtual"}}, nil)
	assert.Equal(t, http.StatusBadRequest, p.HTTP)
	assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": Node file immutable"}, p.Errors)
	// an upload part without a file name is rejected by the form parser
	rep = nodesB4Do(t, "POST", "/node", user1Auth, nil, []nodesB4File{{"upload", "", []byte("abc")}})
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"err@node_Create: unable to parse form: invalid param: upload"}, rep.Errors)
}

// ---------------------------------------------------------------------------
// 4. time fields
// ---------------------------------------------------------------------------

// The server formats times in its local zone (-06:00 in the recorded run); after the
// migration they are UTC ("Z"). Only the instant is asserted, never the zone.
func TestNodesB4TimeFormats(t *testing.T) {
	before := time.Now()
	rep := nodesB4Create(t, nil, nil)
	after := time.Now()
	id := nodesB4ID(t, rep)
	created := nodesB4Obj(t, rep)
	got := nodesB4Get(t, id)

	cc := nodesB4ParseTime(t, created["created_on"])
	gc := nodesB4ParseTime(t, got["created_on"])
	assert.False(t, cc.Before(before.Add(-time.Second)) || cc.After(after.Add(time.Second)), "created_on is now: %s", cc)
	// the create reply carries the in-memory time (up to nanoseconds), GET the stored one (milliseconds)
	assert.Regexp(t, nodesB4MilliRE, got["created_on"])
	assert.True(t, gc.Equal(cc.Truncate(time.Millisecond)), "GET created_on %s is create created_on %s truncated to ms", gc, cc)

	// zero times are returned as the zero instant in UTC form, in both replies
	assert.Equal(t, nodesB4ZeroTime, created["last_modified"])
	assert.Equal(t, nodesB4ZeroTime, got["last_modified"])
	assert.Equal(t, nodesB4ZeroTime, created["expiration"])
	assert.Equal(t, nodesB4ZeroTime, got["expiration"])
	assert.Equal(t, nodesB4ZeroTime, nodesB4Sub(t, created, "file")["created_on"])
	assert.Equal(t, nodesB4ZeroTime, nodesB4Sub(t, got, "file")["created_on"])

	// a PUT sets last_modified: nanoseconds in the PUT reply, milliseconds when read back
	time.Sleep(5 * time.Millisecond)
	p := nodesB4Obj(t, nodesB4Put(t, id, [][2]string{{"priority", "3"}}, nil))
	pl := nodesB4ParseTime(t, p["last_modified"])
	assert.True(t, pl.After(cc), "last_modified %s after created_on %s", pl, cc)
	got = nodesB4Get(t, id)
	assert.Regexp(t, nodesB4MilliRE, got["last_modified"])
	assert.True(t, nodesB4ParseTime(t, got["last_modified"]).Equal(pl.Truncate(time.Millisecond)))
	// created_on is not touched by the PUT
	assert.Equal(t, got["created_on"], p["created_on"])
	assert.Equal(t, gc, nodesB4ParseTime(t, got["created_on"]))

	// the whole-node JSON uses only RFC3339 strings with an optional fraction
	assert.Regexp(t, nodesB4TimeRE, created["created_on"])
	assert.Regexp(t, nodesB4TimeRE, p["last_modified"])
}

func TestNodesB4Expiration(t *testing.T) {
	near := func(t *testing.T, v interface{}, d time.Duration, slack time.Duration) {
		t.Helper()
		tm := nodesB4ParseTime(t, v)
		diff := tm.Sub(time.Now().Add(d))
		if diff < -slack || diff > slack {
			t.Errorf("expiration %s is %s away from now+%s", v, diff, d)
		}
	}
	// units: M is minutes, H hours, D days
	cases := []struct {
		in    string
		d     time.Duration
		slack time.Duration
	}{
		{"1M", time.Minute, 30 * time.Second},
		{"90M", 90 * time.Minute, 30 * time.Second},
		{"2H", 2 * time.Hour, 30 * time.Second},
		{"2D", 48 * time.Hour, 2*time.Hour + 30*time.Second},
		{"0D", 0, 30 * time.Second},
		{"99999D", 99999 * 24 * time.Hour, 2*time.Hour + 30*time.Second},
	}
	for _, c := range cases {
		t.Run("set_"+c.in, func(t *testing.T) {
			rep := nodesB4Create(t, [][2]string{{"expiration", c.in}}, nil)
			assert.Equal(t, http.StatusOK, rep.Status)
			near(t, nodesB4Obj(t, rep)["expiration"], c.d, c.slack)
			got := nodesB4Get(t, nodesB4ID(t, rep))
			near(t, got["expiration"], c.d, c.slack)
			assert.Regexp(t, nodesB4MilliRE, got["expiration"])
			assert.True(t, nodesB4ParseTime(t, got["expiration"]).Equal(nodesB4ParseTime(t, nodesB4Obj(t, rep)["expiration"]).Truncate(time.Millisecond)))
		})
	}
	for _, in := range []string{"1h", "5X", "D", "1", "-1D", "1.5D", "1D "} {
		t.Run("bad_"+in, func(t *testing.T) {
			rep := nodesB4Create(t, [][2]string{{"expiration", in}}, nil)
			assert.Equal(t, http.StatusBadRequest, rep.HTTP)
			assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) (node.SetExpiration) expiration format is invalid"}, rep.Errors)
		})
	}
	t.Run("put_and_remove", func(t *testing.T) {
		id := nodesB4ID(t, nodesB4Create(t, nil, nil))
		p := nodesB4Put(t, id, [][2]string{{"expiration", "1H"}}, nil)
		near(t, nodesB4Obj(t, p)["expiration"], time.Hour, 30*time.Second)
		near(t, nodesB4Get(t, id)["expiration"], time.Hour, 30*time.Second)
		p = nodesB4Put(t, id, [][2]string{{"expiration", "5X"}}, nil)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.SetExpiration) expiration format is invalid"}, p.Errors)
		near(t, nodesB4Get(t, id)["expiration"], time.Hour, 30*time.Second)
		// any non-empty value removes the expiration, back to the zero time
		p = nodesB4Put(t, id, [][2]string{{"remove_expiration", "true"}}, nil)
		assert.Equal(t, nodesB4ZeroTime, nodesB4Obj(t, p)["expiration"])
		assert.Equal(t, nodesB4ZeroTime, nodesB4Get(t, id)["expiration"])
		// removing when none is set is fine
		p = nodesB4Put(t, id, [][2]string{{"remove_expiration", "x"}}, nil)
		assert.Equal(t, http.StatusOK, p.Status)
		assert.Equal(t, nodesB4ZeroTime, nodesB4Get(t, id)["expiration"])
	})
	t.Run("remove_wins_on_create", func(t *testing.T) {
		rep := nodesB4Create(t, [][2]string{{"expiration", "1D"}, {"remove_expiration", "1"}}, nil)
		assert.Equal(t, http.StatusOK, rep.Status)
		assert.Equal(t, nodesB4ZeroTime, nodesB4Obj(t, rep)["expiration"])
		assert.Equal(t, nodesB4ZeroTime, nodesB4Get(t, nodesB4ID(t, rep))["expiration"])
	})
	t.Run("remove_empty_value", func(t *testing.T) {
		// remove_expiration is tested for presence, so an empty value removes it too
		rep := nodesB4Create(t, [][2]string{{"expiration", "1D"}, {"remove_expiration", ""}}, nil)
		assert.Equal(t, http.StatusOK, rep.Status, "%v", rep.Errors)
		assert.Equal(t, nodesB4ZeroTime, nodesB4Get(t, nodesB4ID(t, rep))["expiration"])
	})
}

func TestNodesB4FileAndIndexTimes(t *testing.T) {
	rep := nodesB4Create(t, nil, []nodesB4File{{"upload", "t.txt", []byte("times\n")}})
	created := nodesB4Obj(t, rep)
	got := nodesB4Get(t, nodesB4ID(t, rep))
	for _, c := range []struct {
		name string
		n    map[string]interface{}
		re   *regexp.Regexp
	}{{"create", created, nodesB4TimeRE}, {"get", got, nodesB4MilliRE}} {
		f := nodesB4Sub(t, c.n, "file")
		fc := nodesB4ParseTime(t, f["created_on"])
		assert.NotEqual(t, nodesB4ZeroTime, f["created_on"], c.name)
		assert.Regexp(t, c.re, f["created_on"], c.name)
		sz := nodesB4Sub(t, nodesB4Sub(t, c.n, "indexes"), "size")
		ic := nodesB4ParseTime(t, sz["created_on"])
		assert.Regexp(t, c.re, sz["created_on"], c.name)
		assert.True(t, time.Since(fc) < time.Minute && time.Since(ic) < time.Minute)
		assert.Nil(t, sz["locked"])
	}
	assert.True(t, nodesB4ParseTime(t, nodesB4Sub(t, got, "file")["created_on"]).Equal(nodesB4ParseTime(t, nodesB4Sub(t, created, "file")["created_on"]).Truncate(time.Millisecond)))
}

// ---------------------------------------------------------------------------
// JSON shape of a node
// ---------------------------------------------------------------------------

func TestNodesB4NodeJSONShape(t *testing.T) {
	topOrder := []string{"id", "version", "file", "attributes", "indexes", "version_parts", "tags", "linkage", "priority", "created_on", "last_modified", "expiration", "type", "parts", "locations", "restore"}
	fileOrder := []string{"name", "size", "checksum", "format", "virtual", "virtual_parts", "created_on", "locked"}
	verOrder := []string{"acl_ver", "attributes_ver", "file_ver", "indexes_ver"}

	t.Run("empty_node", func(t *testing.T) {
		rep := nodesB4Create(t, nil, nil)
		id := nodesB4ID(t, rep)
		created, got := nodesB4Obj(t, rep), nodesB4Get(t, id)
		assert.Equal(t, nodesB4NodeKeys, nodesB4Keys(created))
		assert.Equal(t, nodesB4NodeKeys, nodesB4Keys(got))
		assert.Equal(t, topOrder, nodesB4RawKeys(t, rep.Raw))
		var f struct {
			File    json.RawMessage `json:"file"`
			Version json.RawMessage `json:"version_parts"`
		}
		assert.NoError(t, json.Unmarshal(rep.Raw, &f))
		assert.Equal(t, fileOrder, nodesB4RawKeys(t, f.File))
		assert.Equal(t, verOrder, nodesB4RawKeys(t, f.Version))
		assert.Equal(t, nodesB4FileKeys, nodesB4Keys(nodesB4Sub(t, got, "file")))

		// create reply is the in-memory node: nil slices are null
		assert.Equal(t, map[string]interface{}{
			"name": "", "size": json.Number("0"), "checksum": map[string]interface{}{}, "format": "",
			"virtual": false, "virtual_parts": nil, "created_on": nodesB4ZeroTime, "locked": nil,
		}, nodesB4Sub(t, created, "file"))
		assert.Nil(t, created["tags"])
		assert.Nil(t, created["linkage"])
		assert.Nil(t, created["locations"])
		assert.Nil(t, created["parts"])
		assert.Equal(t, map[string]interface{}{}, created["indexes"])
		assert.Equal(t, "basic", created["type"])
		assert.Equal(t, false, created["restore"])
		// the stored node reads back with empty slices
		assert.Equal(t, []interface{}{}, got["tags"])
		assert.Equal(t, []interface{}{}, got["linkage"])
		assert.Equal(t, []interface{}{}, got["locations"])
		assert.Equal(t, []interface{}{}, nodesB4Sub(t, got, "file")["virtual_parts"])
		assert.Nil(t, got["parts"])
		assert.Equal(t, map[string]interface{}{}, got["indexes"])
		assert.Equal(t, map[string]interface{}{}, nodesB4Sub(t, got, "file")["checksum"])
		// hashes are 32 hex digits, and the id is a UUID
		assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, id)
		assert.Regexp(t, `^[0-9a-f]{32}$`, created["version"])
		for _, v := range nodesB4Sub(t, got, "version_parts") {
			assert.Regexp(t, `^[0-9a-f]{32}$`, v)
		}
		// deterministic hashes of a node that has no attributes and no acl changes
		vp := nodesB4Sub(t, got, "version_parts")
		assert.Equal(t, "2d7c3414972b950f3d6fa91b32e7920f", vp["attributes_ver"])
	})

	t.Run("file_node", func(t *testing.T) {
		content := []byte("shape\n")
		rep := nodesB4Create(t, nil, []nodesB4File{{"upload", "shape.txt", content}})
		got := nodesB4Get(t, nodesB4ID(t, rep))
		f := nodesB4Sub(t, got, "file")
		assert.Equal(t, "shape.txt", f["name"])
		assert.Equal(t, json.Number("6"), f["size"])
		assert.Equal(t, []string{"md5", "sha256"}, nodesB4Keys(nodesB4Sub(t, f, "checksum")))
		assert.Equal(t, nodesB4MD5(content), nodesB4Sub(t, f, "checksum")["md5"])
		assert.Equal(t, nodesB4SHA256(content), nodesB4Sub(t, f, "checksum")["sha256"])
		var c struct {
			File struct {
				Checksum json.RawMessage `json:"checksum"`
			} `json:"file"`
			Indexes map[string]json.RawMessage `json:"indexes"`
		}
		assert.NoError(t, json.Unmarshal(rep.Raw, &c))
		assert.Equal(t, []string{"md5", "sha256"}, nodesB4RawKeys(t, c.File.Checksum))
		assert.Equal(t, []string{"total_units", "average_unit_size", "created_on", "locked"}, nodesB4RawKeys(t, c.Indexes["size"]))
		sz := nodesB4Sub(t, nodesB4Sub(t, got, "indexes"), "size")
		assert.Equal(t, nodesB4IndexKeys, nodesB4Keys(sz))
		assert.Equal(t, json.Number("1"), sz["total_units"])
		assert.Equal(t, json.Number("1048576"), sz["average_unit_size"])
	})

	t.Run("list_envelope", func(t *testing.T) {
		tag := nodesB4Tag(t)
		for i := 0; i < 3; i++ {
			nodesB4Create(t, [][2]string{{"attributes_str", fmt.Sprintf(`{"b4q":%q,"i":%d}`, tag, i)}}, nil)
			time.Sleep(5 * time.Millisecond)
		}
		rep := nodesB4Do(t, "GET", "/node?query&b4q="+url.QueryEscape(tag), user1Auth, nil, nil)
		assert.Equal(t, http.StatusOK, rep.Status)
		var env map[string]json.RawMessage
		assert.NoError(t, json.Unmarshal(rep.Body, &env))
		keys := make([]string, 0)
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		assert.Equal(t, []string{"data", "error", "limit", "offset", "status", "total_count"}, keys)
		assert.Equal(t, "3", string(env["total_count"]))
		assert.Equal(t, "0", string(env["offset"]))
		assert.Equal(t, "25", string(env["limit"]))
		assert.Equal(t, "null", string(env["error"]))
		var nodes []map[string]interface{}
		assert.NoError(t, json.Unmarshal(env["data"], &nodes))
		assert.Len(t, nodes, 3)
	})
}

// ---------------------------------------------------------------------------
// 5. node types
// ---------------------------------------------------------------------------

func TestNodesB4TypePlain(t *testing.T) {
	content := []byte("plain node content\nsecond line\n")
	rep := nodesB4Create(t, nil, []nodesB4File{{"upload", "plain.txt", content}})
	id := nodesB4ID(t, rep)
	for _, n := range []map[string]interface{}{nodesB4Obj(t, rep), nodesB4Get(t, id)} {
		assert.Equal(t, "basic", n["type"])
		assert.Nil(t, n["parts"])
		f := nodesB4Sub(t, n, "file")
		assert.Equal(t, "plain.txt", f["name"])
		assert.Equal(t, json.Number(fmt.Sprint(len(content))), f["size"])
		assert.Equal(t, map[string]interface{}{"md5": nodesB4MD5(content), "sha256": nodesB4SHA256(content)}, f["checksum"])
		assert.Equal(t, false, f["virtual"])
		assert.Nil(t, f["locked"])
	}
	code, body := nodesB4Download(t, id)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, content, body)

	// an empty upload still creates a file entry, with the checksums of the empty string
	rep = nodesB4Create(t, nil, []nodesB4File{{"upload", "e.txt", []byte{}}})
	assert.Equal(t, http.StatusOK, rep.Status)
	f := nodesB4Sub(t, nodesB4Get(t, nodesB4ID(t, rep)), "file")
	assert.Equal(t, "e.txt", f["name"])
	assert.Equal(t, json.Number("0"), f["size"])
	assert.Equal(t, map[string]interface{}{"md5": "d41d8cd98f00b204e9800998ecf8427e", "sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}, f["checksum"])
}

func TestNodesB4TypeParts(t *testing.T) {
	t.Run("fixed_count", func(t *testing.T) {
		rep := nodesB4Create(t, [][2]string{{"parts", "3"}}, nil)
		id := nodesB4ID(t, rep)
		created := nodesB4Obj(t, rep)
		assert.Equal(t, "parts", created["type"])
		assert.Equal(t, nodesB4J(t, `{"count":3,"length":0,"varlen":false,"parts":[null,null,null],"compression":""}`), created["parts"])
		assert.Equal(t, "", nodesB4Sub(t, created, "file")["name"])

		p1 := nodesB4Put(t, id, nil, []nodesB4File{{"1", "p1", []byte("aaa\n")}})
		assert.Equal(t, http.StatusOK, p1.Status)
		assert.Equal(t, nodesB4J(t, `{"count":3,"length":1,"varlen":false,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"],[],[]],"compression":""}`), nodesB4Obj(t, p1)["parts"])
		// parts can arrive out of order
		p3 := nodesB4Put(t, id, nil, []nodesB4File{{"3", "p3", []byte("ccc\n")}})
		assert.Equal(t, http.StatusOK, p3.Status)
		mid := nodesB4Get(t, id)
		assert.Equal(t, nodesB4J(t, `{"count":3,"length":2,"varlen":false,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"],[],["p3","`+nodesB4MD5([]byte("ccc\n"))+`","`+nodesB4SHA256([]byte("ccc\n"))+`"]],"compression":""}`), mid["parts"])
		assert.Equal(t, "", nodesB4Sub(t, mid, "file")["name"])

		// a part that is already there cannot be replaced
		dup := nodesB4Put(t, id, nil, []nodesB4File{{"1", "again", []byte("zzz\n")}})
		assert.Equal(t, http.StatusBadRequest, dup.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.addPart) Node file immutable"}, dup.Errors)

		last := nodesB4Put(t, id, nil, []nodesB4File{{"2", "p2", []byte("bbb\n")}})
		assert.Equal(t, http.StatusOK, last.Status)
		// the last part triggers an asynchronous merge and the node is locked meanwhile
		done := nodesB4Poll(t, id, nodesB4Settled)
		f := nodesB4Sub(t, done, "file")
		all := []byte("aaa\nbbb\nccc\n")
		assert.Equal(t, id, f["name"], "merged file is named after the node id")
		assert.Equal(t, json.Number("12"), f["size"])
		assert.Equal(t, map[string]interface{}{"md5": nodesB4MD5(all), "sha256": nodesB4SHA256(all)}, f["checksum"])
		assert.Nil(t, f["locked"])
		assert.Equal(t, "parts", done["type"])
		assert.Equal(t, nodesB4J(t, `{"count":3,"length":3,"varlen":false,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"],["p2","`+nodesB4MD5([]byte("bbb\n"))+`","`+nodesB4SHA256([]byte("bbb\n"))+`"],["p3","`+nodesB4MD5([]byte("ccc\n"))+`","`+nodesB4SHA256([]byte("ccc\n"))+`"]],"compression":""}`), done["parts"])
		assert.Equal(t, []string{"size"}, nodesB4Keys(nodesB4Sub(t, done, "indexes")))
		code, body := nodesB4Download(t, id)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, all, body)
	})

	t.Run("too_many_parts", func(t *testing.T) {
		id := nodesB4ID(t, nodesB4Create(t, [][2]string{{"parts", "2"}}, nil))
		empty := nodesB4J(t, `{"count":2,"length":0,"varlen":false,"parts":[[],[]],"compression":""}`)
		// part numbers outside 1..count are rejected
		for _, n := range []string{"3", "0", "-1"} {
			p := nodesB4Put(t, id, nil, []nodesB4File{{n, "p" + n, []byte("x")}})
			assert.Equal(t, http.StatusBadRequest, p.HTTP, n)
			assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": part number out of range: " + n}, p.Errors, n)
			assert.Equal(t, empty, nodesB4Get(t, id)["parts"], n)
		}
		// a valid part in the same request is not added either
		p := nodesB4Put(t, id, nil, []nodesB4File{{"1", "p1", []byte("aaa\n")}, {"3", "p3", []byte("x")}})
		assert.Equal(t, http.StatusBadRequest, p.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": part number out of range: 3"}, p.Errors)
		assert.Equal(t, empty, nodesB4Get(t, id)["parts"])
		// non-integer part names are not accepted as file fields
		for _, n := range []string{"1.5", "one"} {
			p := nodesB4Put(t, id, nil, []nodesB4File{{n, "px", []byte("x")}})
			assert.Equal(t, http.StatusBadRequest, p.HTTP, n)
			assert.Equal(t, []string{"err@node_Update: (ParseMultipartForm) id=" + id + ": invalid file param (part.FileName()=px): " + n + " "}, p.Errors, n)
		}
		assert.Equal(t, empty, nodesB4Get(t, id)["parts"])
		// the node still takes its parts
		p = nodesB4Put(t, id, nil, []nodesB4File{{"1", "p1", []byte("aaa\n")}})
		assert.Equal(t, http.StatusOK, p.Status)
		assert.Equal(t, nodesB4J(t, `{"count":2,"length":1,"varlen":false,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"],[]],"compression":""}`), nodesB4Obj(t, p)["parts"])
	})

	t.Run("unknown_count_part_zero", func(t *testing.T) {
		id := nodesB4ID(t, nodesB4Create(t, [][2]string{{"parts", "unknown"}}, nil))
		p := nodesB4Put(t, id, nil, []nodesB4File{{"0", "p0", []byte("x")}})
		assert.Equal(t, http.StatusBadRequest, p.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": part number out of range: 0"}, p.Errors)
		assert.Equal(t, nodesB4J(t, `{"count":0,"length":0,"varlen":true,"parts":[],"compression":""}`), nodesB4Get(t, id)["parts"])
	})

	t.Run("unknown_count", func(t *testing.T) {
		rep := nodesB4Create(t, [][2]string{{"parts", "unknown"}}, nil)
		id := nodesB4ID(t, rep)
		assert.Equal(t, nodesB4J(t, `{"count":0,"length":0,"varlen":true,"parts":[],"compression":""}`), nodesB4Obj(t, rep)["parts"])
		p := nodesB4Put(t, id, nil, []nodesB4File{{"1", "p1", []byte("aaa\n")}})
		assert.Equal(t, nodesB4J(t, `{"count":1,"length":1,"varlen":true,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"]],"compression":""}`), nodesB4Obj(t, p)["parts"])
		p = nodesB4Put(t, id, nil, []nodesB4File{{"3", "p3", []byte("ccc\n")}})
		assert.Equal(t, http.StatusOK, p.Status)
		assert.Equal(t, nodesB4J(t, `{"count":3,"length":2,"varlen":true,"parts":[["p1","`+nodesB4MD5([]byte("aaa\n"))+`","`+nodesB4SHA256([]byte("aaa\n"))+`"],[],["p3","`+nodesB4MD5([]byte("ccc\n"))+`","`+nodesB4SHA256([]byte("ccc\n"))+`"]],"compression":""}`), nodesB4Obj(t, p)["parts"])
		cl := nodesB4Put(t, id, [][2]string{{"parts", "close"}}, nil)
		assert.Equal(t, http.StatusOK, cl.Status)
		done := nodesB4Poll(t, id, nodesB4Settled)
		f := nodesB4Sub(t, done, "file")
		all := []byte("aaa\nccc\n")
		assert.Equal(t, id, f["name"])
		assert.Equal(t, json.Number("8"), f["size"])
		assert.Equal(t, nodesB4MD5(all), nodesB4Sub(t, f, "checksum")["md5"])
		assert.Equal(t, nodesB4SHA256(all), nodesB4Sub(t, f, "checksum")["sha256"])
		code, body := nodesB4Download(t, id)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, all, body)
	})
}

func TestNodesB4TypeVirtual(t *testing.T) {
	c1, c2 := []byte("one\n"), []byte("two two\n")
	s1 := nodesB4Upload(t, "s1.txt", c1)
	time.Sleep(20 * time.Millisecond)
	s2 := nodesB4Upload(t, "s2.txt", c2)
	all := append(append([]byte{}, c1...), c2...)

	check := func(t *testing.T, n map[string]interface{}) {
		assert.Equal(t, "virtual", n["type"])
		f := nodesB4Sub(t, n, "file")
		assert.Equal(t, true, f["virtual"])
		assert.Equal(t, []interface{}{s1, s2}, f["virtual_parts"])
		assert.Equal(t, json.Number(fmt.Sprint(len(all))), f["size"])
		assert.Equal(t, map[string]interface{}{"md5": nodesB4MD5(all), "sha256": nodesB4SHA256(all)}, f["checksum"])
		assert.Equal(t, "", f["name"])
		assert.Equal(t, nodesB4ZeroTime, f["created_on"])
		assert.Nil(t, f["locked"])
		assert.Equal(t, map[string]interface{}{}, n["indexes"])
	}

	rep := nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", s1 + "," + s2}}, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	id := nodesB4ID(t, rep)
	check(t, nodesB4Obj(t, rep))
	check(t, nodesB4Get(t, id))
	code, body := nodesB4Download(t, id)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, all, body)

	// CURRENT BEHAVIOUR (possible bug): the order of source ids in the request is not kept;
	// the parts come back in the sources' creation order (dbFind sorts by created_on).
	rep = nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", s2 + "," + s1}}, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	check(t, nodesB4Get(t, nodesB4ID(t, rep)))

	t.Run("no_source", func(t *testing.T) {
		rep := nodesB4Create(t, [][2]string{{"type", "virtual"}}, nil)
		assert.Equal(t, http.StatusBadRequest, rep.HTTP)
		assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) type virtual requires source parameter"}, rep.Errors)
	})

	t.Run("unknown_source", func(t *testing.T) {
		for _, src := range []string{"nonexistent", s1 + ",nonexistent"} {
			tag := nodesB4Tag(t)
			rep := nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", src}, {"attributes_str", fmt.Sprintf(`{"b4q":%q}`, tag)}}, nil)
			assert.Equal(t, http.StatusBadRequest, rep.HTTP, src)
			assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) (node.addVirtualParts) unable to load all node ids."}, rep.Errors, src)
			// no node is left behind
			assert.Equal(t, "0", nodesB4QueryCount(t, tag), src)
		}
	})

	t.Run("source_without_file", func(t *testing.T) {
		empty := nodesB4ID(t, nodesB4Create(t, nil, nil))
		tag := nodesB4Tag(t)
		rep := nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", empty}, {"attributes_str", fmt.Sprintf(`{"b4q":%q}`, tag)}}, nil)
		assert.Equal(t, http.StatusBadRequest, rep.HTTP)
		assert.Equal(t, []string{"err@node_Create: (node.CreateNodeUpload) (node.Update) (node.addVirtualParts) node " + empty + ": has no file or file is locked. All nodes in source must have available files."}, rep.Errors)
		assert.Equal(t, "0", nodesB4QueryCount(t, tag))
	})

	t.Run("put_unknown_source_leaves_node_unchanged", func(t *testing.T) {
		id := nodesB4ID(t, nodesB4Create(t, nil, nil))
		before := nodesB4Get(t, id)
		p := nodesB4Put(t, id, [][2]string{{"type", "virtual"}, {"source", "nonexistent"}}, nil)
		assert.Equal(t, http.StatusBadRequest, p.HTTP)
		assert.Equal(t, []string{"err@node_Update: (node.Update) id=" + id + ": (node.addVirtualParts) unable to load all node ids."}, p.Errors)
		assert.Equal(t, before, nodesB4Get(t, id))
	})

	t.Run("delete_referenced_source", func(t *testing.T) {
		src := nodesB4Upload(t, "ref.txt", []byte("referenced\n"))
		vrep := nodesB4Create(t, [][2]string{{"type", "virtual"}, {"source", src}}, nil)
		assert.Equal(t, http.StatusOK, vrep.Status)
		vid := nodesB4ID(t, vrep)

		d := nodesB4Do(t, "DELETE", "/node/"+src, user1Auth, nil, nil)
		assert.Equal(t, http.StatusConflict, d.HTTP)
		assert.Equal(t, http.StatusConflict, d.Status)
		assert.Equal(t, []string{"Node referenced by virtual node"}, d.Errors)
		// both nodes are intact
		assert.Equal(t, "ref.txt", nodesB4Sub(t, nodesB4Get(t, src), "file")["name"])
		code, body := nodesB4Download(t, vid)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, []byte("referenced\n"), body)

		// once the virtual node is gone the source can be deleted
		assert.Equal(t, http.StatusOK, nodesB4Do(t, "DELETE", "/node/"+vid, user1Auth, nil, nil).Status)
		assert.Equal(t, http.StatusOK, nodesB4Do(t, "DELETE", "/node/"+src, user1Auth, nil, nil).Status)
	})
}

// ---------------------------------------------------------------------------
// 6. distinct on non-indexed fields
// ---------------------------------------------------------------------------

func TestNodesB4DistinctNonIndexed(t *testing.T) {
	nodesB4Upload(t, "d.txt", []byte("distinct\n"), [2]string{"attributes_str", `{"x":1}`})
	for _, field := range []string{"file.name", "attributes.x", "id", "nosuch", "type", "tags"} {
		t.Run(field, func(t *testing.T) {
			rep := nodesB4Do(t, "GET", "/node?query&distinct="+url.QueryEscape(field), user1Auth, nil, nil)
			assert.Equal(t, http.StatusBadRequest, rep.HTTP)
			assert.Equal(t, http.StatusBadRequest, rep.Status)
			assert.Equal(t, []string{"unable to run distinct query on non-indexed attributes field: " + field}, rep.Errors)
			assert.Equal(t, "null", string(rep.Raw))
		})
	}
	// B4: behaviour changed: an empty field name passed the indexed-field check and reached the
	// database (server-specific error) -> rejected like any non-indexed field
	rep := nodesB4Do(t, "GET", "/node?query&distinct=", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"unable to run distinct query on non-indexed attributes field: "}, rep.Errors)
	// distinct combined with other query terms is still checked first
	rep = nodesB4Do(t, "GET", "/node?query&distinct=file.name&type=basic", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"unable to run distinct query on non-indexed attributes field: file.name"}, rep.Errors)
}

// ---------------------------------------------------------------------------
// 7. indexes
// ---------------------------------------------------------------------------

func nodesB4HasIndex(name string) func(n map[string]interface{}) bool {
	return func(n map[string]interface{}) bool {
		i, ok := nodesB4Sub2(n, "indexes")[name].(map[string]interface{})
		return ok && i["locked"] == nil && i["total_units"] != json.Number("0")
	}
}

func nodesB4Sub2(m map[string]interface{}, key string) map[string]interface{} {
	s, _ := m[key].(map[string]interface{})
	return s
}

func TestNodesB4LineIndex(t *testing.T) {
	content := []byte("l1\nl2\nline three\nl4\n")
	id := nodesB4Upload(t, "lines.txt", content)
	before := nodesB4Get(t, id)
	assert.Equal(t, []string{"size"}, nodesB4Keys(nodesB4Sub(t, before, "indexes")))

	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	assert.Equal(t, "null", string(rep.Raw))
	n := nodesB4Poll(t, id, nodesB4HasIndex("line"))

	idx := nodesB4Sub(t, n, "indexes")
	assert.Equal(t, []string{"line", "size"}, nodesB4Keys(idx))
	line := nodesB4Sub(t, idx, "line")
	assert.Equal(t, nodesB4IndexKeys, nodesB4Keys(line))
	// CURRENT BEHAVIOUR (possible bug): total_units is the number of lines plus one for a file that ends in a newline
	assert.Equal(t, json.Number("5"), line["total_units"])
	assert.Equal(t, json.Number(fmt.Sprint(len(content)/5)), line["average_unit_size"], "average_unit_size = size / total_units")
	assert.Nil(t, line["locked"])
	assert.Regexp(t, nodesB4MilliRE, line["created_on"])
	assert.NotEqual(t, nodesB4ZeroTime, line["created_on"])
	assert.Equal(t, before["indexes"].(map[string]interface{})["size"], idx["size"], "size index untouched")
	assert.Equal(t, before["file"], n["file"])

	// the index metadata can be read on its own
	g := nodesB4Do(t, "GET", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, g.Status)
	assert.Equal(t, map[string]interface{}{"line": line}, nodesB4Obj(t, g))

	// the index changes the node's indexes_ver and so its version
	assert.NotEqual(t, nodesB4Sub(t, before, "version_parts")["indexes_ver"], nodesB4Sub(t, n, "version_parts")["indexes_ver"])
	assert.NotEqual(t, before["version"], n["version"])

	// the whole index listing is not an API
	g = nodesB4Do(t, "GET", "/node/"+id+"/index", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, g.HTTP)
	assert.Equal(t, []string{"Parameters do not match a valid Shock request type."}, g.Errors)

	// an unknown index type
	// CURRENT BEHAVIOUR (possible bug): the message prints an empty index type
	b := nodesB4Do(t, "PUT", "/node/"+id+"/index/bogus", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, b.HTTP)
	assert.Equal(t, []string{"Invalid index type , invalid combination"}, b.Errors)

	// an index can be deleted again
	d := nodesB4Do(t, "DELETE", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusOK, d.Status)
	assert.Equal(t, []string{"size"}, nodesB4Keys(nodesB4Sub(t, nodesB4Get(t, id), "indexes")))
	g = nodesB4Do(t, "GET", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, g.HTTP)
	assert.Equal(t, []string{"Node " + id + " does not have index of type line."}, g.Errors)
}

func TestNodesB4IndexOnNodeWithoutFile(t *testing.T) {
	id := nodesB4ID(t, nodesB4Create(t, nil, nil))
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/line", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, []string{"Node has no file"}, rep.Errors)
}

func TestNodesB4SizeIndexUnits(t *testing.T) {
	// the size index splits the file in 1MiB units
	big := make([]byte, 2*1048576+10)
	for i := range big {
		big[i] = byte('a' + i%26)
	}
	n := nodesB4Get(t, nodesB4Upload(t, "big.bin", big))
	sz := nodesB4Sub(t, nodesB4Sub(t, n, "indexes"), "size")
	assert.Equal(t, json.Number("3"), sz["total_units"])
	assert.Equal(t, json.Number("1048576"), sz["average_unit_size"])
	assert.Equal(t, json.Number("2097162"), nodesB4Sub(t, n, "file")["size"])
}

func TestNodesB4CustomIndexUploadLargeNumbers(t *testing.T) {
	id := nodesB4Upload(t, "u.txt", []byte("abc\n"))
	// one entry: offset 1, length 3
	entry := []byte{1, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0}
	// changed: total_units is the number of 16-byte entries in the file; a client value that disagrees is rejected
	rep := nodesB4Do(t, "PUT", "/node/"+id+"/index/custom?upload&indexFormat=array&avgUnitSize=5000000000&totalUnits=7000000000", user1Auth, nil, []nodesB4File{{"upload", "custom.idx", entry}})
	assert.Equal(t, http.StatusBadRequest, rep.Status)
	assert.Equal(t, []string{"totalUnits 7000000000 does not match the 1 entries in the index file"}, rep.Errors)
	// changed: entries must lie within the data file
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/index/custom?upload&indexFormat=array", user1Auth, nil, []nodesB4File{{"upload", "custom.idx", []byte("0123456789abcdef")}})
	assert.Equal(t, http.StatusBadRequest, rep.Status)
	rep = nodesB4Do(t, "PUT", "/node/"+id+"/index/custom?upload&indexFormat=array&avgUnitSize=5000000000", user1Auth, nil, []nodesB4File{{"upload", "custom.idx", entry}})
	assert.Equal(t, http.StatusOK, rep.Status)
	idx := nodesB4Sub(t, nodesB4Get(t, id), "indexes")
	assert.Equal(t, []string{"custom", "size"}, nodesB4Keys(idx))
	custom := nodesB4Sub(t, idx, "custom")
	assert.Equal(t, json.Number("1"), custom["total_units"])
	assert.Equal(t, json.Number("5000000000"), custom["average_unit_size"])
	assert.Equal(t, nodesB4SHA256(entry), custom["sha256"])
	assert.Equal(t, true, custom["uploaded"])
	g := nodesB4Do(t, "GET", "/node/"+id+"/index/custom", user1Auth, nil, nil)
	assert.Equal(t, map[string]interface{}{"custom": custom}, nodesB4Obj(t, g))
}

// ---------------------------------------------------------------------------
// numeric attribute queries and pagination (exercise stored number types)
// ---------------------------------------------------------------------------

func nodesB4QueryIDs(t *testing.T, q string) (ids []string, total string) {
	t.Helper()
	rep := nodesB4Do(t, "GET", "/node?query&"+q, user1Auth, nil, nil)
	if rep.Status != http.StatusOK {
		t.Fatalf("query %q: %d %v", q, rep.HTTP, rep.Errors)
	}
	var env struct {
		Data       []struct{ Id string } `json:"data"`
		TotalCount json.Number           `json:"total_count"`
	}
	if err := json.Unmarshal(rep.Body, &env); err != nil {
		t.Fatal(err)
	}
	for _, d := range env.Data {
		ids = append(ids, d.Id)
	}
	return ids, env.TotalCount.String()
}

func TestNodesB4NumericAttributeQueries(t *testing.T) {
	tag := nodesB4Tag(t)
	id := nodesB4ID(t, nodesB4Create(t, [][2]string{{"attributes_str", fmt.Sprintf(`{"b4q":%q,"n":5,"big":3000000000,"f":1.5,"neg":-7,"s":"5","t":true}`, tag)}}, nil))
	base := "b4q=" + url.QueryEscape(tag) + "&"
	cases := []struct {
		q     string
		found bool
	}{
		{"n=5", true}, {"big=3000000000", true}, {"neg=-7", true}, {"s=5", true},
		{"n=6", false}, {"neg=7", false}, {"big=3000000001", false}, {"s=6", false},
		// CURRENT BEHAVIOUR (possible bug): query values are compared as strings, so a float or
		// "5.0" never matches the stored number
		{"n=5.0", false}, {"f=1.5", false}, {"t=true", false},
		{"n=" + url.QueryEscape("[1;10]"), true}, {"n=" + url.QueryEscape("[6;10]"), false},
		{"big=" + url.QueryEscape("[2999999999;3000000001]"), true},
		{"neg=" + url.QueryEscape("[-10;-5]"), true},
		{"f=" + url.QueryEscape("[1;2]"), true},
		// CURRENT BEHAVIOUR (possible bug): range bounds must be integers, so a fractional bound matches nothing
		{"f=" + url.QueryEscape("[1.2;2]"), false},
	}
	for _, c := range cases {
		t.Run(c.q, func(t *testing.T) {
			ids, total := nodesB4QueryIDs(t, base+c.q)
			if c.found {
				assert.Equal(t, []string{id}, ids)
				assert.Equal(t, "1", total)
			} else {
				assert.Empty(t, ids)
				assert.Equal(t, "0", total)
			}
		})
	}
}

func TestNodesB4PaginationOrder(t *testing.T) {
	tag := nodesB4Tag(t)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, nodesB4ID(t, nodesB4Create(t, [][2]string{{"attributes_str", fmt.Sprintf(`{"b4q":%q,"i":%d}`, tag, i)}}, nil)))
		time.Sleep(5 * time.Millisecond)
	}
	base := "b4q=" + url.QueryEscape(tag)
	newest := []string{ids[4], ids[3], ids[2], ids[1], ids[0]}
	got, total := nodesB4QueryIDs(t, base)
	assert.Equal(t, newest, got, "default order is newest first")
	assert.Equal(t, "5", total)
	got, total = nodesB4QueryIDs(t, base+"&limit=2&offset=1")
	assert.Equal(t, newest[1:3], got)
	assert.Equal(t, "5", total)
	got, _ = nodesB4QueryIDs(t, base+"&limit=2&offset=4")
	assert.Equal(t, newest[4:], got)
	got, _ = nodesB4QueryIDs(t, base+"&limit=2&offset=9")
	assert.Empty(t, got)
	// in a query, order= names an attribute (attributes.<order>), not a node field
	got, _ = nodesB4QueryIDs(t, base+"&order=i&direction=asc")
	assert.Equal(t, ids, got)
	got, _ = nodesB4QueryIDs(t, base+"&order=i&direction=desc")
	assert.Equal(t, newest, got)
	got, _ = nodesB4QueryIDs(t, base+"&order=i")
	assert.Equal(t, newest, got)
	// B4: behaviour changed: any direction other than "asc" sorted descending -> 400
	rep := nodesB4Do(t, "GET", "/node?query&"+base+"&order=i&direction=bogus", user1Auth, nil, nil)
	assert.Equal(t, http.StatusBadRequest, rep.Status)
	got, _ = nodesB4QueryIDs(t, base+"&order=i&direction=asc&limit=2&offset=3")
	assert.Equal(t, ids[3:], got)
}
