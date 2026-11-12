package integration_test

// Golden dataset for the mgo -> MongoDB Go driver migration.
//
// TestB4GoldenGenerate (env SHOCK_GOLDEN_OUT=<dir>) builds a varied dataset through the HTTP API and
// records what the API returns for it. It never deletes what it creates.
// TestB4GoldenCompare (env SHOCK_GOLDEN_IN=<dir>) re-fetches everything and compares it with the record.
// Run the generator against the old code, dump/restore the database and data directory, run the comparer
// against the new code. See test/b4/golden.sh.
//
// Only the HTTP API is used, so these tests survive the driver swap.

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	goldB4EnvOut         = "SHOCK_GOLDEN_OUT"
	goldB4EnvIn          = "SHOCK_GOLDEN_IN"
	goldB4EnvHook        = "SHOCK_GOLDEN_HOOK"
	goldB4EnvSkipPreauth = "SHOCK_GOLDEN_SKIP_PREAUTH"
)

// goldB4Ignore lists JSON paths (array indexes written as [*]) that the comparer skips, with the reason.
// Empty on purpose: add an entry only for a difference that is expected and explained.
var goldB4Ignore = map[string]string{}

// Fields holding timestamps: compared as instants, so a different time zone offset is not a difference.
// Everything below data.attributes is user data and is compared literally.
var goldB4TimeKeys = map[string]bool{
	"created_on": true, "last_modified": true, "expiration": true, "requestedDate": true, "validtill": true,
}

type goldB4User struct {
	Name string `json:"name"`
	UUID string `json:"uuid"`
}

type goldB4NodeRef struct {
	Label string `json:"label"`
	ID    string `json:"id"`
	Owner string `json:"owner"` // user1 or user2
}

type goldB4DownloadRef struct {
	Node    string `json:"node"`
	Variant string `json:"variant"` // empty for the plain download
	Query   string `json:"query"`   // appended to /node/<id>
	As      string `json:"as"`
}

type goldB4Preauth struct {
	ID   string `json:"id"`
	Node string `json:"node"`
}

type goldB4Manifest struct {
	Tag         string                `json:"tag"`
	GeneratedAt string                `json:"generated_at"`
	Users       map[string]goldB4User `json:"users"`
	Nodes       []goldB4NodeRef       `json:"nodes"`
	Downloads   []goldB4DownloadRef   `json:"downloads"`
	Preauth     goldB4Preauth         `json:"preauth"`
	Queries     []string              `json:"queries"`
}

type goldB4QueryRecord struct {
	Name     string          `json:"name"`
	As       string          `json:"as"`
	Path     string          `json:"path"`
	Ordered  bool            `json:"ordered"` // result order is part of the contract (explicit unique sort key)
	Response json.RawMessage `json:"response"`
}

type goldB4Field struct{ k, v string }

type goldB4File struct {
	field, name string
	content     []byte
}

type goldB4Query struct {
	name    string
	as      string
	path    string
	ordered bool
}

func goldB4Auth(who string) string {
	switch who {
	case "user1":
		return user1Auth
	case "user2":
		return user2Auth
	case "admin":
		return adminAuth
	}
	return ""
}

func goldB4Form(fields []goldB4Field, files []goldB4File) (*bytes.Buffer, string) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := w.WriteField(f.k, f.v); err != nil {
			panic(err)
		}
	}
	for _, f := range files {
		part, err := w.CreateFormFile(f.field, f.name)
		if err != nil {
			panic(err)
		}
		part.Write(f.content)
	}
	w.Close()
	return &buf, w.FormDataContentType()
}

func goldB4Get(t *testing.T, who, p string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", p, goldB4Auth(who), nil, "")
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("GET %s: reading body: %v", p, err)
	}
	return resp.StatusCode, b
}

// goldB4Digest returns "<sha256> <size>" for a 200 response and "HTTP <code>" otherwise.
func goldB4Digest(t *testing.T, who, p string) string {
	t.Helper()
	resp := doRequest(t, "GET", p, goldB4Auth(who), nil, "")
	defer resp.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	if err != nil {
		t.Fatalf("GET %s: reading body: %v", p, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Sprintf("%s %d", hex.EncodeToString(h.Sum(nil)), n)
}

func goldB4Access(t *testing.T, id string) map[string]int {
	t.Helper()
	m := map[string]int{}
	for _, who := range []string{"user1", "user2", "anon"} {
		code, _ := goldB4Get(t, who, "/node/"+id)
		m[who] = code
	}
	return m
}

func goldB4DownloadFile(ref goldB4DownloadRef) string {
	name := ref.Node
	if ref.Variant != "" {
		name += "." + ref.Variant
	}
	return filepath.Join("downloads", name+".sha256")
}

// ---------------------------------------------------------------------------------------------
// generator
// ---------------------------------------------------------------------------------------------

type goldB4Gen struct {
	t         *testing.T
	out       string
	tag       string
	seq       int
	nodes     []goldB4NodeRef
	downloads []goldB4DownloadRef
	ids       map[string]string
}

func goldB4Write(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func (g *goldB4Gen) send(method, p, who string, fields []goldB4Field, files []goldB4File) json.RawMessage {
	g.t.Helper()
	var body io.Reader
	ct := ""
	if len(fields)+len(files) > 0 {
		body, ct = goldB4Form(fields, files)
	}
	resp := doRequest(g.t, method, p, goldB4Auth(who), body, ct)
	sr := parseStandardResponse(g.t, resp)
	if sr.Status != http.StatusOK {
		g.t.Fatalf("%s %s as %s: status %d: %v", method, p, who, sr.Status, sr.Error)
	}
	return sr.Data
}

// attrs returns an attributes_str field: the given JSON object plus the golden tag, a sequence number and the label.
func (g *goldB4Gen) attrs(label, extra string) goldB4Field {
	g.t.Helper()
	m := map[string]interface{}{}
	if extra != "" {
		dec := json.NewDecoder(strings.NewReader(extra))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil {
			g.t.Fatalf("bad attribute JSON for %s: %v", label, err)
		}
	}
	g.seq++
	m["b4tag"] = g.tag
	m["b4seq"] = g.seq
	m["label"] = label
	b, err := json.Marshal(m)
	if err != nil {
		g.t.Fatal(err)
	}
	return goldB4Field{"attributes_str", string(b)}
}

func (g *goldB4Gen) create(label, who string, fields []goldB4Field, files []goldB4File) string {
	g.t.Helper()
	data := g.send("POST", "/node", who, fields, files)
	var nd nodeData
	if err := json.Unmarshal(data, &nd); err != nil || nd.Id == "" {
		g.t.Fatalf("create %s: bad response %s: %v", label, data, err)
	}
	g.nodes = append(g.nodes, goldB4NodeRef{Label: label, ID: nd.Id, Owner: who})
	g.ids[label] = nd.Id
	return nd.Id
}

func (g *goldB4Gen) upload(label, who, filename string, content []byte, extra string, more ...goldB4Field) string {
	g.t.Helper()
	fields := append([]goldB4Field{g.attrs(label, extra)}, more...)
	return g.create(label, who, fields, []goldB4File{{"upload", filename, content}})
}

func (g *goldB4Gen) addDownload(label, variant, query string) {
	for _, n := range g.nodes {
		if n.Label == label {
			g.downloads = append(g.downloads, goldB4DownloadRef{Node: n.ID, Variant: variant, Query: query, As: n.Owner})
			return
		}
	}
	g.t.Fatalf("addDownload: unknown label %s", label)
}

func (g *goldB4Gen) acl(id, who, rtype string, uuids ...string) {
	g.t.Helper()
	p := "/node/" + id + "/acl/" + rtype
	if len(uuids) > 0 {
		p += "?users=" + strings.Join(uuids, ",")
	}
	g.send("PUT", p, who, nil, nil)
}

func (g *goldB4Gen) waitIndex(id, who, name string) {
	g.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		code, body := goldB4Get(g.t, who, "/node/"+id)
		if code == http.StatusOK {
			var r struct {
				Data struct {
					Indexes map[string]struct {
						Locked     interface{} `json:"locked"`
						TotalUnits int64       `json:"total_units"`
					} `json:"indexes"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &r); err == nil {
				if ix, ok := r.Data.Indexes[name]; ok && ix.Locked == nil && ix.TotalUnits > 0 {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	g.t.Fatalf("index %s on node %s did not finish", name, id)
}

func goldB4Bytes256() []byte {
	b := make([]byte, 0, 1024)
	for r := 0; r < 4; r++ {
		for i := 0; i < 256; i++ {
			b = append(b, byte(i))
		}
	}
	return b
}

func goldB4Pseudo(n int) []byte {
	r := mrand.New(mrand.NewPCG(42, 4242))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.IntN(256))
	}
	return b
}

func goldB4Gzip(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func goldB4Fasta() []byte {
	var sb strings.Builder
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&sb, ">seq%d description %d\n%s\n%s\n", i, i, strings.Repeat("ACGT", 5+i), strings.Repeat("TTGCA", 3))
	}
	return []byte(sb.String())
}

func goldB4Jsonl() []byte {
	var sb strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d,\"name\":\"seq_%03d\",\"v\":[1,2,3]}\n", i, i)
	}
	return []byte(sb.String())
}

const goldB4NestedAttrs = `{
  "nested_marker": true,
  "nested": {"level1": {"level2": {"k": "v", "n": 3}}, "list_of_objects": [{"a": 1}, {"a": 2, "b": [true, false, null]}]},
  "list": [1, 2, 3, "x"],
  "empty_list": [],
  "empty_obj": {},
  "int": 42, "neg": -7, "zero": 0, "float": 3.14159, "big": 1e15, "bigint": 9007199254740993,
  "exp": 1.5e300, "tiny": 1e-9,
  "t": true, "f": false, "nullable": null,
  "zip": "007", "num_string": "12345", "bool_string": "true", "null_string": "null",
  "date_string": "2020-01-02T03:04:05+02:00",
  "quote": "she said \"hi\" \\ back\\slash",
  "multiline": "line1\nline2\ttabbed",
  "emoji": "😀", "accent": "é", "名前": "値", "mixed": ["ü", 1, {"ключ": "значение"}]
}`

func TestB4GoldenGenerate(t *testing.T) {
	out := os.Getenv(goldB4EnvOut)
	if out == "" {
		t.Skip(goldB4EnvOut + " not set")
	}
	if _, err := os.Stat(filepath.Join(out, "manifest.json")); err == nil {
		t.Fatalf("%s/manifest.json exists already, refusing to overwrite", out)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	tagBytes := make([]byte, 4)
	if _, err := crand.Read(tagBytes); err != nil {
		t.Fatal(err)
	}
	g := &goldB4Gen{t: t, out: out, tag: "g" + hex.EncodeToString(tagBytes), ids: map[string]string{}}

	textPlain := []byte("Hello Golden\nline two\n")
	binAll := goldB4Bytes256()

	// ---- plain uploads ----
	g.upload("text_plain", "user1", "plain.txt", textPlain, `{"kind":"text"}`)
	g.upload("text_unicode", "user1", "ünï-日本語.txt", []byte("Grüße, 世界 😀\r\nsecond line\r\n\ttabbed, no final newline"), `{"kind":"unicode"}`)
	g.upload("binary_all_bytes", "user1", "all_bytes.bin", binAll, `{"kind":"binary"}`)
	g.addDownload("binary_all_bytes", "seek_length", "?download&seek=100&length=300")
	g.upload("binary_pseudo_random", "user1", "random.bin", goldB4Pseudo(200000), `{"kind":"binary"}`)
	g.upload("empty_file", "user1", "empty.txt", nil, `{"kind":"empty"}`)
	g.create("attrs_only", "user1", []goldB4Field{g.attrs("attrs_only", `{"kind":"attrs"}`)}, nil)
	g.create("bare_node", "user1", nil, nil)

	// ---- attributes ----
	g.create("attrs_nested", "user1", []goldB4Field{g.attrs("attrs_nested", goldB4NestedAttrs)},
		[]goldB4File{{"upload", "nested.txt", []byte("nested attributes node\n")}})
	{
		wide := map[string]interface{}{}
		for i := 0; i < 300; i++ {
			wide[fmt.Sprintf("key_%03d", i)] = strings.Repeat("v", i%17+1) + fmt.Sprint(i)
		}
		wide["long_text"] = strings.Repeat("0123456789abcdef", 1024)
		wide["b4tag"], wide["b4seq"], wide["label"] = g.tag, 8999, "attrs_wide"
		b, _ := json.Marshal(wide)
		// CURRENT BEHAVIOUR (possible bug): request/request.go:154 reads a text form parameter with a single
		// part.Read, so a large attributes_str is cut off (SetAttributesFromString: unexpected end of JSON input).
		// Sent as a file here.
		g.create("attrs_wide", "user1", nil, []goldB4File{{"attributes", "attributes.json", b}})
	}
	{
		attrFile, _ := json.Marshal(map[string]interface{}{"b4tag": g.tag, "b4seq": 9000, "label": "attrs_from_file", "via": "file"})
		g.create("attrs_from_file", "user1", nil, []goldB4File{{"attributes", "attributes.json", attrFile}})
	}
	revID := g.create("revisions", "user1", []goldB4Field{g.attrs("revisions", `{"round":0}`)}, nil)
	for i := 1; i <= 5; i++ {
		g.send("PUT", "/node/"+revID, "user1", []goldB4Field{g.attrs("revisions", fmt.Sprintf(`{"round":%d}`, i))}, nil)
	}

	// ---- tags, format, priority, expiration, linkage ----
	taggedID := g.upload("tagged_fasta", "user1", "tagged.fa", goldB4Fasta(), `{"kind":"fasta"}`,
		goldB4Field{"tags", "alpha,beta"}, goldB4Field{"format", "fasta"},
		goldB4Field{"priority", "7"}, goldB4Field{"expiration", "3650D"})
	g.send("PUT", "/node/"+taggedID, "user1", []goldB4Field{{"tags", "beta,gamma"}}, nil)
	parentID := g.ids["text_plain"]
	childID := g.create("linkage_child", "user1", []goldB4Field{
		g.attrs("linkage_child", `{"kind":"linked"}`), {"linkage", "parent"}, {"ids", parentID},
	}, nil)
	g.send("PUT", "/node/"+childID, "user1", []goldB4Field{
		{"linkage", "input"}, {"ids", g.ids["binary_all_bytes"] + "," + g.ids["text_unicode"]}, {"operation", "concat"},
	}, nil)

	// ---- compressed upload ----
	g.create("gzip_upload", "user1", []goldB4Field{g.attrs("gzip_upload", `{"kind":"gzip"}`)},
		[]goldB4File{{"gzip", "zipped.txt.gz", goldB4Gzip([]byte("this was gzipped on the way in\n"))}})

	// ---- parts uploads ----
	{
		id := g.create("parts_fixed", "user1", []goldB4Field{g.attrs("parts_fixed", `{"kind":"parts"}`), {"parts", "3"}}, nil)
		for i, c := range []string{"first part\n", "second part\n", "third part\n"} {
			g.send("PUT", "/node/"+id, "user1", nil, []goldB4File{{fmt.Sprint(i + 1), fmt.Sprintf("part%d", i+1), []byte(c)}})
		}
		id = g.create("parts_unknown", "user1", []goldB4Field{g.attrs("parts_unknown", `{"kind":"parts"}`), {"parts", "unknown"}}, nil)
		for i, c := range []string{"var part one\n", "var part two\n"} {
			g.send("PUT", "/node/"+id, "user1", nil, []goldB4File{{fmt.Sprint(i + 1), fmt.Sprintf("vpart%d", i+1), []byte(c)}})
		}
		g.send("PUT", "/node/"+id, "user1", []goldB4Field{{"parts", "close"}}, nil)
	}

	// ---- virtual node and copies ----
	g.create("virtual", "user1", []goldB4Field{
		g.attrs("virtual", `{"kind":"virtual"}`), {"type", "virtual"}, {"source", g.ids["text_plain"] + "," + g.ids["binary_all_bytes"]},
	}, nil)
	g.create("copy_plain", "user1", []goldB4Field{g.attrs("copy_plain", `{"kind":"copy"}`), {"copy_data", g.ids["text_plain"]}}, nil)
	g.create("copy_with_attrs", "user1", []goldB4Field{{"copy_data", g.ids["attrs_nested"]}, {"copy_attributes", "1"}}, nil)

	// ---- indexes ----
	jsonlID := g.upload("jsonl_indexed", "user1", "data.jsonl", goldB4Jsonl(), `{"kind":"jsonl"}`)
	g.send("PUT", "/node/"+jsonlID+"/index/line", "user1", nil, nil)
	g.waitIndex(jsonlID, "user1", "line")
	g.addDownload("jsonl_indexed", "line_1_10", "?download&index=line&part=1-10")
	g.addDownload("jsonl_indexed", "line_3", "?download&index=line&part=3")
	g.addDownload("jsonl_indexed", "size_part2", "?download&index=size&chunk_size=64&part=2")
	g.create("copy_indexed", "user1", []goldB4Field{
		g.attrs("copy_indexed", `{"kind":"copy"}`), {"copy_data", jsonlID}, {"copy_indexes", "1"},
	}, nil)
	g.addDownload("copy_indexed", "line_1_10", "?download&index=line&part=1-10")

	fastaID := g.upload("fasta_record_indexed", "user1", "records.fa", goldB4Fasta(), `{"kind":"fasta"}`)
	g.send("PUT", "/node/"+fastaID+"/index/record", "user1", nil, nil)
	g.waitIndex(fastaID, "user1", "record")
	g.addDownload("fasta_record_indexed", "record_1_2", "?download&index=record&part=1-2")
	g.create("subset", "user1", []goldB4Field{
		g.attrs("subset", `{"kind":"subset"}`), {"parent_node", fastaID}, {"parent_index", "record"},
	}, []goldB4File{{"subset_indices", "subset.txt", []byte("1\n3\n5\n")}})

	// ---- ownership and ACL shapes ----
	u1, u2 := user1UUID, user2UUID
	small := func(label string) []byte { return []byte("acl test node " + label + "\n") }
	g.upload("acl_private_u1", "user1", "acl.txt", small("acl_private_u1"), `{"kind":"acl"}`)
	id := g.upload("acl_shared_read_u2", "user1", "acl.txt", small("acl_shared_read_u2"), `{"kind":"acl"}`)
	g.acl(id, "user1", "read", u2)
	id = g.upload("acl_shared_all_u2", "user1", "acl.txt", small("acl_shared_all_u2"), `{"kind":"acl"}`)
	g.acl(id, "user1", "all", u2)
	id = g.upload("acl_write_only_u2", "user1", "acl.txt", small("acl_write_only_u2"), `{"kind":"acl"}`)
	g.acl(id, "user1", "write", u2)
	id = g.upload("acl_public_read", "user1", "acl.txt", small("acl_public_read"), `{"kind":"acl"}`)
	g.acl(id, "user1", "public_read")
	id = g.upload("acl_public_all", "user1", "acl.txt", small("acl_public_all"), `{"kind":"acl"}`)
	g.acl(id, "user1", "public_all")
	id = g.upload("acl_revoked", "user1", "acl.txt", small("acl_revoked"), `{"kind":"acl"}`)
	g.acl(id, "user1", "all", u2)
	g.send("DELETE", "/node/"+id+"/acl/all?users="+u2, "user1", nil, nil)
	id = g.upload("acl_transferred_to_u2", "user1", "acl.txt", small("acl_transferred_to_u2"), `{"kind":"acl"}`)
	g.acl(id, "user1", "owner", u2)
	g.nodes[len(g.nodes)-1].Owner = "user2"

	g.upload("acl_owner_u2_private", "user2", "acl.txt", small("acl_owner_u2_private"), `{"kind":"acl"}`)
	id = g.upload("acl_owner_u2_shared_read_u1", "user2", "acl.txt", small("acl_owner_u2_shared_read_u1"), `{"kind":"acl"}`)
	g.acl(id, "user2", "read", u1)
	id = g.upload("acl_owner_u2_public_read", "user2", "acl.txt", small("acl_owner_u2_public_read"), `{"kind":"acl"}`)
	g.acl(id, "user2", "public_read")

	// ---- bulk nodes for pagination, ordering and range queries ----
	for i := 0; i < 30; i++ {
		label := fmt.Sprintf("bulk_%02d", i)
		parity := "even"
		if i%2 == 1 {
			parity = "odd"
		}
		id := g.create(label, "user1", []goldB4Field{g.attrs(label, fmt.Sprintf(`{"group":"bulk","n":%d,"parity":%q}`, i, parity))}, nil)
		if i%3 == 0 {
			g.acl(id, "user1", "public_read")
		}
		if i%5 == 0 {
			g.acl(id, "user1", "read", u2)
		}
	}

	// ---- preauth ----
	var pre goldB4Preauth
	{
		data := g.send("GET", "/node/"+g.ids["text_plain"]+"?download_url", "user1", nil, nil)
		var pr preAuthResponseData
		if err := json.Unmarshal(data, &pr); err != nil || pr.Url == "" {
			t.Fatalf("download_url: bad response %s: %v", data, err)
		}
		pre = goldB4Preauth{ID: path.Base(pr.Url), Node: g.ids["text_plain"]}
	}

	// ---- record what the API says about every node ----
	for _, n := range g.nodes {
		code, body := goldB4Get(t, n.Owner, "/node/"+n.ID)
		if code != http.StatusOK {
			t.Fatalf("GET node %s (%s) as %s: HTTP %d: %s", n.Label, n.ID, n.Owner, code, body)
		}
		goldB4Write(t, out, filepath.Join("nodes", n.ID+".json"), body)
		code, body = goldB4Get(t, n.Owner, "/node/"+n.ID+"/acl/")
		if code != http.StatusOK {
			t.Fatalf("GET acl %s (%s) as %s: HTTP %d: %s", n.Label, n.ID, n.Owner, code, body)
		}
		goldB4Write(t, out, filepath.Join("acl", n.ID+".json"), body)
		am, _ := json.Marshal(goldB4Access(t, n.ID))
		goldB4Write(t, out, filepath.Join("access", n.ID+".json"), am)
		g.downloads = append(g.downloads, goldB4DownloadRef{Node: n.ID, Query: "?download", As: n.Owner})
	}
	for _, d := range g.downloads {
		dg := goldB4Digest(t, d.As, "/node/"+d.Node+d.Query)
		goldB4Write(t, out, goldB4DownloadFile(d), []byte(dg+"\n"))
	}

	// ---- queries ----
	queries := goldB4Queries(g.tag, u1, u2, textPlain)
	var names []string
	for _, q := range queries {
		code, body := goldB4Get(t, q.as, q.path)
		if code != http.StatusOK && code != http.StatusBadRequest {
			t.Fatalf("query %s: unexpected HTTP %d: %s", q.name, code, body)
		}
		rec, _ := json.MarshalIndent(goldB4QueryRecord{Name: q.name, As: q.as, Path: q.path, Ordered: q.ordered, Response: body}, "", "  ")
		goldB4Write(t, out, filepath.Join("queries", q.name+".json"), rec)
		names = append(names, q.name)
	}

	m := goldB4Manifest{
		Tag:         g.tag,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Users:       map[string]goldB4User{"user1": {"test_user1", u1}, "user2": {"test_user2", u2}},
		Nodes:       g.nodes,
		Downloads:   g.downloads,
		Preauth:     pre,
		Queries:     names,
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	goldB4Write(t, out, "manifest.json", mb)
	t.Logf("golden dataset: %d nodes, %d downloads, %d queries, tag %s, written to %s", len(g.nodes), len(g.downloads), len(names), g.tag, out)

	if hook := os.Getenv(goldB4EnvHook); hook != "" {
		// TestMain drops the database when the test binary exits, so a dump has to happen from in here.
		t.Logf("running %s: %s", goldB4EnvHook, hook)
		cmd := exec.Command("sh", "-c", hook)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s failed: %v", goldB4EnvHook, err)
		}
	}
}

func goldB4Queries(tag, u1, u2 string, plain []byte) []goldB4Query {
	esc := url.QueryEscape
	T := "b4tag=" + tag
	var qs []goldB4Query
	add := func(name, who, p string, ordered bool) {
		qs = append(qs, goldB4Query{name, who, p, ordered})
	}
	for _, who := range []string{"user1", "user2", "anon", "admin"} {
		add("all_"+who, who, "/node?query&"+T+"&limit=500", false)
	}
	for _, who := range []string{"user1", "user2", "anon"} {
		add("all_querynode_"+who, who, "/node?querynode&attributes."+T+"&limit=500", false)
	}
	bulk := "/node?query&" + T + "&group=bulk"
	add("bulk_default_limit", "user1", bulk+"&order=n", true)
	add("bulk_page3", "user1", bulk+"&order=n&direction=asc&limit=10&offset=20", true)
	add("bulk_offset_beyond_end", "user1", bulk+"&order=n&limit=10&offset=1000", true)
	add("bulk_closed_range", "user1", bulk+"&order=n&direction=asc&n="+esc("[5;15]"), true)
	add("bulk_open_range", "user1", bulk+"&order=n&direction=asc&n="+esc("]5;15["), true)
	add("bulk_not_in_range", "user1", bulk+"&order=n&direction=asc&limit=100&n="+esc("![5;15]"), true)
	add("bulk_numeric_eq", "user1", bulk+"&n=7", false)
	add("bulk_numeric_not", "user1", bulk+"&limit=100&order=n&direction=asc&n=!7", true)
	add("bulk_parity_even_u2", "user2", bulk+"&parity=even&limit=100&order=n&direction=asc", true)
	add("bulk_parity_even_anon", "anon", bulk+"&parity=even&limit=100&order=n&direction=asc", true)
	add("bulk_order_by_label", "user1", bulk+"&order=label&direction=asc&limit=5", true)
	add("bulk_two_values_same_key", "user1", bulk+"&n=1&n=2&limit=100", false)
	add("label_prefix", "user1", "/node?query&"+T+"&label="+esc("bulk_1*")+"&order=n&direction=asc", true)
	add("label_suffix", "user1", "/node?query&"+T+"&label="+esc("*_read")+"&limit=100", false)
	add("label_contains", "user1", "/node?query&"+T+"&label="+esc("*binary*")+"&limit=100", false)
	add("label_not_prefix", "user1", "/node?query&"+T+"&label="+esc("!bulk_*")+"&limit=500", false)
	add("label_not_suffix", "user1", "/node?query&"+T+"&label="+esc("!*_read")+"&limit=500", false)
	add("label_not_contains", "user1", "/node?query&"+T+"&label="+esc("!*bulk*")+"&limit=500", false)
	add("label_unicode_none", "user1", "/node?query&"+T+"&label="+esc("zzz_nonexistent"), false)
	add("attr_exists", "user1", "/node?query&"+T+"&nested_marker=", false)
	add("attr_deep_path", "user1", "/node?query&"+T+"&"+esc("nested.level1.level2.k")+"=v", false)
	add("attr_array_member_number", "user1", "/node?query&"+T+"&list=2", false)
	add("attr_array_member_string", "user1", "/node?query&"+T+"&list=x", false)
	add("attr_emoji", "user1", "/node?query&"+T+"&emoji="+esc("😀"), false)
	add("attr_unicode_key", "user1", "/node?query&"+T+"&"+esc("名前")+"="+esc("値"), false)
	add("attr_null", "user1", "/node?query&"+T+"&nullable=null&limit=500", false)
	add("attr_not_null", "user1", "/node?query&"+T+"&nullable=!null&limit=500", false)
	add("attr_string_number", "user1", "/node?query&"+T+"&zip=007", false)
	add("attr_float_range", "user1", "/node?query&"+T+"&float="+esc("[3;4]"), false)
	add("attr_revisions_round", "user1", "/node?query&"+T+"&round=5", false)
	add("attr_distinct_unindexed", "user1", "/node?query&"+T+"&distinct=label", false)
	add("qn_type_virtual", "user1", "/node?querynode&type=virtual&attributes."+T, false)
	add("qn_type_parts", "user1", "/node?querynode&type=parts&attributes."+T, false)
	add("qn_type_copy", "user1", "/node?querynode&type=copy&attributes."+T, false)
	add("qn_type_subset", "user1", "/node?querynode&type=subset&attributes."+T, false)
	add("qn_type_basic_count", "user1", "/node?querynode&type=basic&attributes."+T+"&limit=1", false)
	add("qn_tags_alpha", "user1", "/node?querynode&tags=alpha&attributes."+T, false)
	add("qn_tags_gamma", "user1", "/node?querynode&tags=gamma&attributes."+T, false)
	add("qn_priority", "user1", "/node?querynode&priority=7&attributes."+T, false)
	add("qn_expiration_range", "user1", "/node?querynode&expiration="+esc("[2027-01-01;2100-01-01]")+"&attributes."+T, false)
	add("qn_file_size_range", "user1", "/node?querynode&file.size="+esc("[1;30]")+"&attributes."+T+"&limit=500", false)
	add("qn_file_name_prefix", "user1", "/node?querynode&file.name="+esc("acl*")+"&attributes."+T+"&limit=500", false)
	add("qn_file_format", "user1", "/node?querynode&file.format=fasta&attributes."+T, false)
	add("qn_checksum_md5", "user1", fmt.Sprintf("/node?querynode&file.checksum.md5=%x&attributes.%s", md5.Sum(plain), T), false)
	add("qn_public_read_u2", "user2", "/node?querynode&public_read&attributes."+T+"&limit=500", false)
	add("qn_public_read_anon", "anon", "/node?querynode&public_read&attributes."+T+"&limit=500", false)
	add("qn_public_write", "user1", "/node?querynode&public_write&attributes."+T+"&limit=500", false)
	add("qn_owner_by_name", "user1", "/node?querynode&owner=test_user2&attributes."+T+"&limit=500", false)
	add("qn_owner_by_uuid", "user1", "/node?querynode&owner="+u2+"&attributes."+T+"&limit=500", false)
	add("qn_owner_u1_as_u2", "user2", "/node?querynode&owner="+u1+"&attributes."+T+"&limit=500", false)
	add("qn_read_u2", "user1", "/node?querynode&read="+u2+"&attributes."+T+"&limit=500", false)
	add("qn_write_u2", "user1", "/node?querynode&write="+u2+"&attributes."+T+"&limit=500", false)
	add("qn_delete_u2", "user1", "/node?querynode&delete="+u2+"&attributes."+T+"&limit=500", false)
	add("qn_read_u1_and_u2", "admin", "/node?querynode&read="+u1+","+u2+"&attributes."+T+"&limit=500", false)
	add("qn_order_by_file_size", "user1", "/node?querynode&attributes."+T+"&attributes.group=bulk&order=attributes.n&direction=asc&limit=3", true)
	add("qn_distinct_unindexed", "user1", "/node?querynode&distinct=type&attributes."+T, false)
	return qs
}

// ---------------------------------------------------------------------------------------------
// comparer
// ---------------------------------------------------------------------------------------------

var goldB4IndexRe = regexp.MustCompile(`\[\d+\]`)

type goldB4Diffs struct{ list []string }

func (d *goldB4Diffs) addf(format string, a ...interface{}) {
	d.list = append(d.list, fmt.Sprintf(format, a...))
}

func goldB4Short(v interface{}) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

func goldB4Decode(b []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// goldB4Walk compares two decoded JSON values structurally and records every difference.
func goldB4Walk(d *goldB4Diffs, ctx, p, key string, exp, act interface{}) {
	if _, ignored := goldB4Ignore[goldB4IndexRe.ReplaceAllString(p, "[*]")]; ignored {
		return
	}
	switch e := exp.(type) {
	case map[string]interface{}:
		a, ok := act.(map[string]interface{})
		if !ok {
			d.addf("%s: %s: expected object, got %s", ctx, p, goldB4Short(act))
			return
		}
		keys := map[string]bool{}
		for k := range e {
			keys[k] = true
		}
		for k := range a {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			ev, eok := e[k]
			av, aok := a[k]
			switch {
			case !aok:
				d.addf("%s: %s.%s: missing, expected %s", ctx, p, k, goldB4Short(ev))
			case !eok:
				d.addf("%s: %s.%s: unexpected, got %s", ctx, p, k, goldB4Short(av))
			default:
				goldB4Walk(d, ctx, p+"."+k, k, ev, av)
			}
		}
	case []interface{}:
		a, ok := act.([]interface{})
		if !ok {
			d.addf("%s: %s: expected array, got %s", ctx, p, goldB4Short(act))
			return
		}
		if len(e) != len(a) {
			d.addf("%s: %s: array length expected %d, got %d (expected %s, got %s)", ctx, p, len(e), len(a), goldB4Short(e), goldB4Short(a))
			return
		}
		for i := range e {
			goldB4Walk(d, ctx, fmt.Sprintf("%s[%d]", p, i), key, e[i], a[i])
		}
	case json.Number:
		a, ok := act.(json.Number)
		if !ok || a.String() != e.String() {
			d.addf("%s: %s: expected %s, got %s", ctx, p, e, goldB4Short(act))
		}
	case string:
		a, ok := act.(string)
		if !ok {
			d.addf("%s: %s: expected string %q, got %s", ctx, p, e, goldB4Short(act))
			return
		}
		if goldB4TimeKeys[key] && !strings.HasPrefix(p, "data.attributes") {
			te, err1 := time.Parse(time.RFC3339Nano, e)
			ta, err2 := time.Parse(time.RFC3339Nano, a)
			if err1 == nil && err2 == nil {
				if !te.Equal(ta) {
					d.addf("%s: %s: instant expected %s, got %s", ctx, p, e, a)
				}
				return
			}
		}
		if a != e {
			d.addf("%s: %s: expected %q, got %q", ctx, p, e, a)
		}
	default:
		if goldB4Short(exp) != goldB4Short(act) {
			d.addf("%s: %s: expected %s, got %s", ctx, p, goldB4Short(exp), goldB4Short(act))
		}
	}
}

func goldB4CompareJSON(d *goldB4Diffs, ctx string, expRaw, actRaw []byte) {
	exp, err := goldB4Decode(expRaw)
	if err != nil {
		d.addf("%s: stored file is not JSON: %v", ctx, err)
		return
	}
	act, err := goldB4Decode(actRaw)
	if err != nil {
		d.addf("%s: response is not JSON: %v: %.200s", ctx, err, actRaw)
		return
	}
	goldB4Walk(d, ctx, "", "", exp, act)
}

type goldB4QuerySummary struct {
	Status, Total, Limit, Offset int
	IDs                          []string
	Other                        []string // non-node data items (distinct results)
	Errors                       []string
}

func goldB4Summarize(raw []byte) (s goldB4QuerySummary, err error) {
	var r struct {
		Status     int             `json:"status"`
		Data       json.RawMessage `json:"data"`
		Error      []string        `json:"error"`
		Limit      int             `json:"limit"`
		Offset     int             `json:"offset"`
		TotalCount int             `json:"total_count"`
	}
	if err = json.Unmarshal(raw, &r); err != nil {
		return
	}
	s = goldB4QuerySummary{Status: r.Status, Total: r.TotalCount, Limit: r.Limit, Offset: r.Offset, Errors: r.Error}
	var items []json.RawMessage
	if len(r.Data) > 0 && string(r.Data) != "null" {
		if json.Unmarshal(r.Data, &items) != nil {
			s.Other = []string{string(r.Data)}
			return
		}
	}
	for _, it := range items {
		var n struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(it, &n) == nil && n.ID != "" {
			s.IDs = append(s.IDs, n.ID)
		} else {
			s.Other = append(s.Other, string(it))
		}
	}
	return
}

func goldB4Diff(name string, exp, act []string, ordered bool, d *goldB4Diffs, what string) {
	e := append([]string(nil), exp...)
	a := append([]string(nil), act...)
	if !ordered {
		sort.Strings(e)
		sort.Strings(a)
	}
	if strings.Join(e, "\x00") == strings.Join(a, "\x00") {
		return
	}
	in := func(list []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range list {
			m[x] = true
		}
		return m
	}
	ei, ai := in(e), in(a)
	var missing, extra []string
	for _, x := range e {
		if !ai[x] {
			missing = append(missing, x)
		}
	}
	for _, x := range a {
		if !ei[x] {
			extra = append(extra, x)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		d.addf("%s: %s: same members, different order: expected %v, got %v", name, what, e, a)
		return
	}
	d.addf("%s: %s: missing %v, unexpected %v", name, what, missing, extra)
}

func TestB4GoldenCompare(t *testing.T) {
	in := os.Getenv(goldB4EnvIn)
	if in == "" {
		t.Skip(goldB4EnvIn + " not set")
	}
	read := func(rel string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(in, rel))
		if err != nil {
			t.Fatalf("cannot read golden file: %v", err)
		}
		return b
	}
	var m goldB4Manifest
	if err := json.Unmarshal(read("manifest.json"), &m); err != nil {
		t.Fatalf("manifest.json: %v", err)
	}
	if len(m.Nodes) == 0 {
		t.Fatal("manifest lists no nodes")
	}
	d := &goldB4Diffs{}
	label := map[string]string{}
	for _, n := range m.Nodes {
		label[n.ID] = n.Label
	}

	for _, n := range m.Nodes {
		ctx := fmt.Sprintf("node %s (%s)", n.Label, n.ID)
		code, body := goldB4Get(t, n.Owner, "/node/"+n.ID)
		if code != http.StatusOK {
			d.addf("%s: GET as %s: HTTP %d: %.200s", ctx, n.Owner, code, body)
		} else {
			goldB4CompareJSON(d, ctx, read(filepath.Join("nodes", n.ID+".json")), body)
		}
		ctx = fmt.Sprintf("acl %s (%s)", n.Label, n.ID)
		code, body = goldB4Get(t, n.Owner, "/node/"+n.ID+"/acl/")
		if code != http.StatusOK {
			d.addf("%s: GET as %s: HTTP %d: %.200s", ctx, n.Owner, code, body)
		} else {
			goldB4CompareJSON(d, ctx, read(filepath.Join("acl", n.ID+".json")), body)
		}
		var expAccess map[string]int
		if err := json.Unmarshal(read(filepath.Join("access", n.ID+".json")), &expAccess); err != nil {
			t.Fatalf("access/%s.json: %v", n.ID, err)
		}
		actAccess := goldB4Access(t, n.ID)
		for who, c := range expAccess {
			if actAccess[who] != c {
				d.addf("access %s (%s): GET as %s: expected HTTP %d, got %d", n.Label, n.ID, who, c, actAccess[who])
			}
		}
	}

	expDownload := map[string]string{}
	for _, dl := range m.Downloads {
		exp := strings.TrimSpace(string(read(goldB4DownloadFile(dl))))
		if dl.Variant == "" && dl.Query == "?download" {
			expDownload[dl.Node] = exp
		}
		act := goldB4Digest(t, dl.As, "/node/"+dl.Node+dl.Query)
		if act != exp {
			d.addf("download %s (%s) %s%s: expected %q, got %q", label[dl.Node], dl.Node, dl.Variant, dl.Query, exp, act)
		}
	}

	if os.Getenv(goldB4EnvSkipPreauth) != "" {
		t.Logf("preauth check skipped (%s set)", goldB4EnvSkipPreauth)
	} else if m.Preauth.ID != "" {
		// a preauth is single use: the first run consumes it, a second run needs a fresh restore
		exp := expDownload[m.Preauth.Node]
		act := goldB4Digest(t, "anon", "/preauth/"+m.Preauth.ID)
		if act != exp {
			d.addf("preauth %s (node %s): expected %q, got %q (single use: set %s=1 when re-running on the same data)", m.Preauth.ID, label[m.Preauth.Node], exp, act, goldB4EnvSkipPreauth)
		}
	}

	for _, name := range m.Queries {
		var rec goldB4QueryRecord
		if err := json.Unmarshal(read(filepath.Join("queries", name+".json")), &rec); err != nil {
			t.Fatalf("queries/%s.json: %v", name, err)
		}
		ctx := fmt.Sprintf("query %s (as %s)", name, rec.As)
		_, body := goldB4Get(t, rec.As, rec.Path)
		exp, err := goldB4Summarize(rec.Response)
		if err != nil {
			t.Fatalf("%s: stored response: %v", ctx, err)
		}
		act, err := goldB4Summarize(body)
		if err != nil {
			d.addf("%s: response is not a Shock response: %v: %.200s", ctx, err, body)
			continue
		}
		if exp.Status != act.Status {
			d.addf("%s: status expected %d, got %d (%v)", ctx, exp.Status, act.Status, act.Errors)
		}
		if exp.Total != act.Total {
			d.addf("%s: total_count expected %d, got %d", ctx, exp.Total, act.Total)
		}
		if exp.Limit != act.Limit || exp.Offset != act.Offset {
			d.addf("%s: limit/offset expected %d/%d, got %d/%d", ctx, exp.Limit, exp.Offset, act.Limit, act.Offset)
		}
		if strings.Join(exp.Errors, "|") != strings.Join(act.Errors, "|") {
			d.addf("%s: error expected %v, got %v", ctx, exp.Errors, act.Errors)
		}
		goldB4Diff(ctx, exp.IDs, act.IDs, rec.Ordered, d, "node ids")
		goldB4Diff(ctx, exp.Other, act.Other, false, d, "non-node results")
	}

	t.Logf("compared %d nodes (node, acl, access), %d downloads, %d queries, preauth %q", len(m.Nodes), len(m.Downloads), len(m.Queries), m.Preauth.ID)
	if len(d.list) > 0 {
		t.Errorf("%d differences from the golden dataset in %s:\n  %s", len(d.list), in, strings.Join(d.list, "\n  "))
	}
}
