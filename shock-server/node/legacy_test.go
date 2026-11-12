package node

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Synthetic sidecars in the layouts written by old, mgo-based Shock servers
// (see the git history of node.go / file.go / acl.go): mgo wrote the bson tag
// names, nil slices as empty arrays and nil pointers as null.

const migB4ID = "6c0f5e8a-1b2c-4d3e-8f40-0123456789ab"

var (
	migB4Created = time.Date(2014, 11, 3, 10, 20, 30, 0, time.UTC)
	migB4DataMod = time.Date(2014, 11, 3, 10, 20, 31, 123000000, time.UTC)
	migB4IdxMod  = time.Date(2014, 11, 4, 8, 0, 0, 0, time.UTC)
	migB4Now     = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
)

// migB4StubNow pins legacyNow for the test.
func migB4StubNow(t *testing.T) {
	t.Helper()
	old := legacyNow
	legacyNow = func() time.Time { return migB4Now }
	t.Cleanup(func() { legacyNow = old })
}

func migB4Marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := bson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func migB4Decode(t *testing.T, b []byte) (*Node, SidecarInfo) {
	t.Helper()
	n, info, err := DecodeSidecar(b)
	if err != nil {
		t.Fatalf("DecodeSidecar: %v", err)
	}
	return n, info
}

// migB4LegacyFile is a node file before Node schema 4 (no created_on).
func migB4LegacyFile(md5 string) bson.D {
	cs := bson.D{}
	if md5 != "" {
		cs = bson.D{{Key: "md5", Value: md5}}
	}
	return bson.D{{Key: "name", Value: "legacy.txt"}, {Key: "size", Value: int64(5)}, {Key: "checksum", Value: cs},
		{Key: "format", Value: ""}, {Key: "path", Value: ""}, {Key: "virtual", Value: false}, {Key: "virtual_parts", Value: bson.A{}}}
}

func migB4LegacyACL(owner string, read, write, del bson.A) bson.D {
	return bson.D{{Key: "owner", Value: owner}, {Key: "read", Value: read}, {Key: "write", Value: write}, {Key: "delete", Value: del}}
}

// migB4LegacyBasic is a basic node of ACL schema 1 / Node schema 1 (2014).
func migB4LegacyBasic(md5 string, aclDoc bson.D) bson.D {
	return bson.D{
		{Key: "id", Value: migB4ID},
		{Key: "version", Value: "0123456789abcdef0123456789abcdef"},
		{Key: "file", Value: migB4LegacyFile(md5)},
		{Key: "attributes", Value: bson.D{{Key: "project", Value: "mgm4447943.3"}}},
		{Key: "public", Value: true},
		{Key: "indexes", Value: bson.D{
			{Key: "size", Value: bson.D{{Key: "index_type", Value: "size"}, {Key: "total_units", Value: int64(1)}, {Key: "average_unit_size", Value: int64(5)}}},
			{Key: "bai", Value: bson.D{{Key: "index_type", Value: "bai"}, {Key: "total_units", Value: int64(0)}, {Key: "average_unit_size", Value: int64(0)}, {Key: "format", Value: ""}}},
		}},
		{Key: "acl", Value: aclDoc},
		{Key: "version_parts", Value: bson.D{{Key: "acl_ver", Value: "aa"}}},
		{Key: "tags", Value: bson.A{}},
		{Key: "revisions", Value: bson.A{}},
		{Key: "linkage", Value: bson.A{}},
		{Key: "created_on", Value: migB4Created},
		{Key: "last_modified", Value: time.Time{}},
		{Key: "type", Value: "basic"},
	}
}

// migB4WriteNodeFiles creates <dir>/<id>.data and <dir>/idx/bai.idx with known mtimes.
func migB4WriteNodeFiles(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "idx"), 0777); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, migB4ID+".data")
	idx := filepath.Join(dir, "idx", "bai.idx")
	for p, mt := range map[string]time.Time{data: migB4DataMod, idx: migB4IdxMod} {
		if err := os.WriteFile(p, []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
}

func migB4HasStep(steps []string, s string) bool {
	for _, x := range steps {
		if x == s {
			return true
		}
	}
	return false
}

func TestMigB4DecodeSidecarMarkers(t *testing.T) {
	legacy := migB4Marshal(t, migB4LegacyBasic("", migB4LegacyACL("", bson.A{}, bson.A{}, bson.A{})))
	_, info := migB4Decode(t, legacy)
	if !info.PreV4 || !info.HasPublic || info.StringDates {
		t.Fatalf("legacy markers: %+v", info)
	}
	cur := migB4Marshal(t, migB4CurrentNode())
	_, info = migB4Decode(t, cur)
	if info != (SidecarInfo{}) {
		t.Fatalf("current sidecar reported as legacy: %+v", info)
	}
	if _, _, err := DecodeSidecar([]byte("not bson")); err == nil {
		t.Fatal("expected an error for a corrupt sidecar")
	}
}

func TestMigB4ACLv2(t *testing.T) {
	cases := []struct {
		name             string
		acl              bson.D
		owner            string
		read, write, del []string
		wantStep         bool
	}{
		{"public v1 node", migB4LegacyACL("", bson.A{}, bson.A{}, bson.A{}), "public", []string{"public"}, []string{"public"}, []string{"public"}, true},
		{"private v1 node", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}), "u1", []string{"u1"}, []string{"u1"}, []string{"u1"}, false},
		{"only empty lists change", migB4LegacyACL("u1", bson.A{}, bson.A{"u1"}, bson.A{}), "u1", []string{"public"}, []string{"u1"}, []string{"public"}, true},
		// {"$size": 0} does not match null, so nil lists stay nil
		{"null lists", migB4LegacyACL("u1", nil, nil, nil), "u1", nil, nil, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc := migB4LegacyBasic("", c.acl)
			n, info := migB4Decode(t, migB4Marshal(t, doc))
			steps, err := UpgradeLegacy(n, info, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := migB4HasStep(steps, LegacyACLv2); got != c.wantStep {
				t.Fatalf("acl-v2 step = %v, want %v (steps %v)", got, c.wantStep, steps)
			}
			want := acl.Acl{Owner: c.owner, Read: c.read, Write: c.write, Delete: c.del}
			if !reflect.DeepEqual(n.Acl, want) {
				t.Fatalf("acl = %#v, want %#v", n.Acl, want)
			}
		})
	}
}

// A current node may have empty ACL lists (users removed themselves); the
// ACL v2 step must not turn them into "public".
func TestMigB4ACLv2SkipsCurrentNodes(t *testing.T) {
	cur := migB4CurrentNode()
	cur.Acl = acl.Acl{Owner: "", Read: []string{}, Write: []string{}, Delete: []string{}}
	n, info := migB4Decode(t, migB4Marshal(t, cur))
	steps, err := UpgradeLegacy(n, info, t.TempDir())
	if err != nil || len(steps) != 0 {
		t.Fatalf("steps %v, err %v", steps, err)
	}
	if n.Acl.Owner != "" || len(n.Acl.Read) != 0 || len(n.Acl.Write) != 0 || len(n.Acl.Delete) != 0 {
		t.Fatalf("current ACL changed: %#v", n.Acl)
	}
}

func TestMigB4NodeV2PublicFieldDropped(t *testing.T) {
	n, info := migB4Decode(t, migB4Marshal(t, migB4LegacyBasic("", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}))))
	steps, err := UpgradeLegacy(n, info, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(steps, []string{LegacyNodeV2}) {
		t.Fatalf("steps = %v, want only %s", steps, LegacyNodeV2)
	}
	out := bson.Raw(migB4Marshal(t, n))
	if _, err := out.LookupErr("public"); err == nil {
		t.Fatal("re-marshalled node still has a top-level public field")
	}
	if v, err := out.LookupErr("attributes", "project"); err != nil || v.StringValue() != "mgm4447943.3" {
		t.Fatalf("attributes lost: %v %v", v, err)
	}
}

func migB4PartsDoc(withMD5 bool, parts any) bson.D {
	md5 := ""
	if withMD5 {
		md5 = "5d41402abc4b2a76b9719d911017c592"
	}
	doc := migB4LegacyBasic(md5, migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}))
	doc = doc[:len(doc)-1] // type
	doc = append(doc,
		bson.E{Key: "type", Value: "parts"},
		bson.E{Key: "subset", Value: bson.D{{Key: "parent", Value: bson.D{{Key: "id", Value: ""}, {Key: "index_name", Value: ""}}}}},
		bson.E{Key: "parts", Value: parts})
	// no "public" field: Node schema 3 came after Node schema 2
	for i, e := range doc {
		if e.Key == "public" {
			doc = append(doc[:i], doc[i+1:]...)
			break
		}
	}
	return doc
}

const migB4PartsJSON = `{"count":2,"length":2,"varlen":false,"parts":[["1","` + migB4ID + `/parts/1","2","aaa"],["2","p2","3","bbb"]],"compression":""}`

func migB4WritePartsJSON(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "parts"), 0777); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "parts", "parts.json")
	if err := os.WriteFile(p, []byte(migB4PartsJSON), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMigB4NodeV3PartsJSON(t *testing.T) {
	dir := t.TempDir()
	pj := migB4WritePartsJSON(t, dir)
	n, info := migB4Decode(t, migB4Marshal(t, migB4PartsDoc(false, nil)))
	if n.Parts != nil {
		t.Fatal("null parts decoded as non-nil")
	}
	steps, err := UpgradeLegacy(n, info, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !migB4HasStep(steps, LegacyNodeV3) {
		t.Fatalf("steps = %v, want %s", steps, LegacyNodeV3)
	}
	want := &PartsList{Count: 2, Length: 2, Parts: []partsFile{{"1", migB4ID + "/parts/1", "2", "aaa"}, {"2", "p2", "3", "bbb"}}}
	if !reflect.DeepEqual(n.Parts, want) {
		t.Fatalf("parts = %#v", n.Parts)
	}
	if _, err := os.Stat(pj); err != nil {
		t.Fatal("UpgradeLegacy must not remove parts.json (ReloadNode does, after storing the node)")
	}
	// second call: parts already in the document
	if steps, err := UpgradeLegacy(n, SidecarInfo{}, dir); err != nil || len(steps) != 0 {
		t.Fatalf("second call: steps %v, err %v", steps, err)
	}

	// not applicable: md5 present, parts already present, no parts.json, other type
	for name, doc := range map[string]bson.D{
		"md5":           migB4PartsDoc(true, nil),
		"parts present": migB4PartsDoc(false, bson.D{{Key: "count", Value: 1}, {Key: "length", Value: 0}, {Key: "varlen", Value: false}, {Key: "parts", Value: bson.A{bson.A{}}}, {Key: "compression", Value: ""}}),
		"basic node":    migB4LegacyBasic("", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"})),
	} {
		n, _ := migB4Decode(t, migB4Marshal(t, doc))
		before := n.Parts
		if steps, err := UpgradeLegacy(n, SidecarInfo{}, dir); err != nil || len(steps) != 0 || n.Parts != before {
			t.Fatalf("%s: steps %v, err %v, parts %#v", name, steps, err, n.Parts)
		}
	}
	n, _ = migB4Decode(t, migB4Marshal(t, migB4PartsDoc(false, nil)))
	if steps, err := UpgradeLegacy(n, SidecarInfo{}, t.TempDir()); err != nil || len(steps) != 0 || n.Parts != nil {
		t.Fatalf("no parts.json: steps %v, err %v", steps, err)
	}

	// a corrupt parts.json is an error, not a silent skip (versions.go aborted too)
	bad := t.TempDir()
	os.MkdirAll(filepath.Join(bad, "parts"), 0777)
	os.WriteFile(filepath.Join(bad, "parts", "parts.json"), []byte("{"), 0644)
	n, _ = migB4Decode(t, migB4Marshal(t, migB4PartsDoc(false, nil)))
	if _, err := UpgradeLegacy(n, SidecarInfo{}, bad); err == nil {
		t.Fatal("expected an error for a corrupt parts.json")
	}
}

func TestMigB4NodeV4Timestamps(t *testing.T) {
	migB4StubNow(t)
	dir := t.TempDir()
	migB4WriteNodeFiles(t, dir)
	n, info := migB4Decode(t, migB4Marshal(t, migB4LegacyBasic("5d41402abc4b2a76b9719d911017c592", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}))))
	if !n.File.CreatedOn.IsZero() {
		t.Fatal("legacy file.created_on not zero")
	}
	steps, err := UpgradeLegacy(n, info, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !migB4HasStep(steps, LegacyNodeV4) {
		t.Fatalf("steps = %v, want %s", steps, LegacyNodeV4)
	}
	if !n.File.CreatedOn.Equal(migB4DataMod) {
		t.Errorf("file created_on = %v, want data file mtime %v", n.File.CreatedOn, migB4DataMod)
	}
	if !n.Indexes["bai"].CreatedOn.Equal(migB4IdxMod) {
		t.Errorf("bai created_on = %v, want idx mtime %v", n.Indexes["bai"].CreatedOn, migB4IdxMod)
	}
	// the size index has no file: current time, as versions.go
	if !n.Indexes["size"].CreatedOn.Equal(migB4Now) {
		t.Errorf("size created_on = %v, want now %v", n.Indexes["size"].CreatedOn, migB4Now)
	}
	if !n.CreatedOn.Equal(migB4Created) {
		t.Errorf("node created_on changed: %v", n.CreatedOn)
	}

	// external file path (File.Path) is used for the file time
	ext := filepath.Join(t.TempDir(), "external.data")
	os.WriteFile(ext, []byte("x"), 0644)
	extMod := time.Date(2013, 5, 6, 7, 8, 9, 0, time.UTC)
	os.Chtimes(ext, extMod, extMod)
	doc := migB4LegacyBasic("5d41402abc4b2a76b9719d911017c592", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}))
	doc[2].Value.(bson.D)[4].Value = ext
	n, info = migB4Decode(t, migB4Marshal(t, doc))
	if _, err := UpgradeLegacy(n, info, dir); err != nil {
		t.Fatal(err)
	}
	if !n.File.CreatedOn.Equal(extMod) {
		t.Errorf("file created_on = %v, want external file mtime %v", n.File.CreatedOn, extMod)
	}

	// no md5 (versions.go queried md5 $exists and != ""): untouched
	for _, md5 := range []string{"", "-"} {
		d := migB4LegacyBasic("", migB4LegacyACL("u1", bson.A{"u1"}, bson.A{"u1"}, bson.A{"u1"}))
		if md5 == "-" {
			d[2].Value.(bson.D)[2].Value = bson.D{{Key: "md5", Value: ""}}
		}
		n, info = migB4Decode(t, migB4Marshal(t, d))
		steps, _ := UpgradeLegacy(n, info, dir)
		if migB4HasStep(steps, LegacyNodeV4) || !n.File.CreatedOn.IsZero() || !n.Indexes["bai"].CreatedOn.IsZero() {
			t.Errorf("md5 %q: node without md5 was given timestamps (steps %v)", md5, steps)
		}
	}
}

// Old servers (before April 2014) stored node dates as strings; mgo silently
// left such fields zero, the driver refuses them. They must decode.
func TestMigB4StringDates(t *testing.T) {
	rev := bson.D{{Key: "id", Value: migB4ID}, {Key: "version", Value: "r1"}, {Key: "created_on", Value: "Tue Oct  1 09:00:00 CDT 2013"}, {Key: "last_modified", Value: "-"}}
	doc := migB4LegacyBasic("", migB4LegacyACL("", bson.A{}, bson.A{}, bson.A{}))
	for i := range doc {
		switch doc[i].Key {
		case "created_on":
			doc[i].Value = "Wed Oct  2 21:14:21 CDT 2013"
		case "last_modified":
			doc[i].Value = "-"
		case "revisions":
			doc[i].Value = bson.A{rev}
		}
	}
	b := migB4Marshal(t, doc)
	var strict Node
	if err := bson.Unmarshal(b, &strict); err == nil {
		t.Fatal("expected the default decoder to reject string dates (test premise)")
	}
	n, info := migB4Decode(t, b)
	if !info.StringDates {
		t.Fatal("string dates not reported")
	}
	if want := time.Date(2013, 10, 3, 2, 14, 21, 0, time.UTC); !n.CreatedOn.Equal(want) {
		t.Errorf("created_on = %v, want %v", n.CreatedOn, want)
	}
	if !n.LastModified.IsZero() {
		t.Errorf("last_modified %q should decode as zero, got %v", "-", n.LastModified)
	}
	if len(n.Revisions) != 1 || !n.Revisions[0].CreatedOn.Equal(time.Date(2013, 10, 1, 14, 0, 0, 0, time.UTC)) {
		t.Errorf("revision dates: %+v", n.Revisions)
	}
	steps, err := UpgradeLegacy(n, info, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{LegacyStringDates, LegacyACLv2, LegacyNodeV2} {
		if !migB4HasStep(steps, s) {
			t.Errorf("missing step %s in %v", s, steps)
		}
	}
	// re-marshalled: real dates
	if v, err := bson.Raw(migB4Marshal(t, n)).LookupErr("created_on"); err != nil || v.Type != bson.TypeDateTime {
		t.Errorf("created_on not stored as datetime: %v %v", v.Type, err)
	}

	for s, want := range map[string]time.Time{
		"Mon Jan  2 15:04:05 UTC 2006": time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC),
		"Mon Jan  2 15:04:05 EST 2006": time.Date(2006, 1, 2, 20, 4, 5, 0, time.UTC),
		"2006-01-02T15:04:05.5Z":       time.Date(2006, 1, 2, 15, 4, 5, 500000000, time.UTC),
		"2006-01-02T15:04:05-06:00":    time.Date(2006, 1, 2, 21, 4, 5, 0, time.UTC),
		"":                             {},
		"garbage":                      {},
	} {
		if got, _ := parseLegacyDate(s); !got.Equal(want) {
			t.Errorf("parseLegacyDate(%q) = %v, want %v", s, got, want)
		}
	}
}

// migB4CurrentNode is a node as the current server writes it, including the
// edge cases the legacy steps look at: empty ACL lists, an md5 with a zero
// file time, an index still being built (zero created_on), a parts node.
func migB4CurrentNode() *Node {
	return &Node{
		Id:           migB4ID,
		Version:      "v",
		File:         file.File{Name: "f.txt", Size: 5, Checksum: map[string]string{"md5": "5d41402abc4b2a76b9719d911017c592"}, VirtualParts: []string{}},
		Attributes:   map[string]any{"k": "v"},
		Indexes:      Indexes{"bai": &IdxInfo{Type: "bai"}},
		Acl:          acl.Acl{Owner: "u1", Read: []string{"u1"}, Write: []string{}, Delete: []string{}},
		VersionParts: map[string]string{"acl_ver": "x"},
		Tags:         []string{"t"},
		Priority:     2,
		CreatedOn:    migB4Created,
		LastModified: migB4Created.Add(time.Hour),
		Type:         "parts",
		Parts:        &PartsList{Count: 1, Length: 0, Parts: []partsFile{nil}},
		Locations:    []Location{{ID: "S3", Stored: true}},
	}
}

// Most important property: a current-schema node is not changed at all.
func TestMigB4CurrentNodeUnchanged(t *testing.T) {
	migB4StubNow(t)
	dir := t.TempDir()
	migB4WriteNodeFiles(t, dir)
	pj := migB4WritePartsJSON(t, dir) // a stray parts.json must be ignored

	// all maps have a single key, so marshalling is deterministic
	orig := migB4Marshal(t, migB4CurrentNode())
	n, info := migB4Decode(t, orig)
	before := migB4Marshal(t, n)
	if !bytes.Equal(before, orig) {
		t.Fatal("decode/marshal round trip of a current sidecar is not byte-identical (test premise)")
	}
	steps, err := UpgradeLegacy(n, info, dir)
	if err != nil || len(steps) != 0 {
		t.Fatalf("steps %v, err %v", steps, err)
	}
	if after := migB4Marshal(t, n); !bytes.Equal(after, orig) {
		t.Fatal("UpgradeLegacy changed a current-schema node")
	}
	if _, err := os.Stat(pj); err != nil {
		t.Fatal("parts.json touched")
	}

	// also with multi-key maps (compared as values, map order is random)
	cur := migB4CurrentNode()
	cur.Type = "basic"
	cur.Parts = nil
	cur.Attributes = map[string]any{"a": "1", "b": map[string]any{"c": int32(2), "d": bson.A{"x", 1.5}}, "e": nil}
	cur.Indexes["size"] = &IdxInfo{Type: "size", TotalUnits: 1, AvgUnitSize: 5, CreatedOn: migB4Created}
	cur.File.Checksum["sha256"] = "abc"
	b := migB4Marshal(t, cur)
	n1, info := migB4Decode(t, b)
	n2, _ := migB4Decode(t, b)
	if steps, err := UpgradeLegacy(n1, info, dir); err != nil || len(steps) != 0 {
		t.Fatalf("steps %v, err %v", steps, err)
	}
	if !reflect.DeepEqual(n1, n2) {
		t.Fatalf("UpgradeLegacy changed a current-schema node:\n%#v\n%#v", n1, n2)
	}
}

// Upgraded nodes are written back in the current format: decoding the result
// reports no legacy markers and upgrading it again is a byte-identical no-op.
func TestMigB4UpgradeIdempotentAndCurrentFormat(t *testing.T) {
	migB4StubNow(t)
	dir := t.TempDir()
	migB4WriteNodeFiles(t, dir)
	doc := migB4LegacyBasic("5d41402abc4b2a76b9719d911017c592", migB4LegacyACL("", bson.A{}, bson.A{"u1"}, bson.A{}))
	for i := range doc {
		switch doc[i].Key {
		case "indexes": // single-key maps only, for deterministic bytes
			doc[i].Value = bson.D{doc[i].Value.(bson.D)[1]}
		case "created_on":
			doc[i].Value = "Wed Oct  2 21:14:21 CDT 2013"
		}
	}
	n, info := migB4Decode(t, migB4Marshal(t, doc))
	steps, err := UpgradeLegacy(n, info, dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{LegacyStringDates, LegacyACLv2, LegacyNodeV2, LegacyNodeV4}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("steps = %v, want %v", steps, want)
	}
	// same object again
	if again, err := UpgradeLegacy(n, SidecarInfo{}, dir); err != nil || len(again) != 0 {
		t.Fatalf("second call on the result: steps %v, err %v", again, err)
	}

	sidecar := filepath.Join(dir, migB4ID+".bson")
	if err := writeSidecar(n, sidecar); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(sidecar); fi.Mode().Perm() != 0644 {
		t.Errorf("sidecar mode %v", fi.Mode().Perm())
	}
	if entries, _ := filepath.Glob(sidecar + ".tmp*"); len(entries) != 0 {
		t.Errorf("temporary files left: %v", entries)
	}
	n2, info2 := migB4Decode(t, written)
	if info2 != (SidecarInfo{}) {
		t.Fatalf("rewritten sidecar still has legacy markers: %+v", info2)
	}
	if steps, err := UpgradeLegacy(n2, info2, dir); err != nil || len(steps) != 0 {
		t.Fatalf("upgrade of the rewritten sidecar: steps %v, err %v", steps, err)
	}
	if !bytes.Equal(migB4Marshal(t, n2), written) {
		t.Fatal("rewritten sidecar does not round-trip byte-identically")
	}
	if n2.Acl.Owner != "public" || !reflect.DeepEqual(n2.Acl.Read, []string{"public"}) || !reflect.DeepEqual(n2.Acl.Write, []string{"u1"}) {
		t.Errorf("acl after round trip: %#v", n2.Acl)
	}
	if !n2.File.CreatedOn.Equal(migB4DataMod) || !n2.Indexes["bai"].CreatedOn.Equal(migB4IdxMod) {
		t.Errorf("timestamps after round trip: %v %v", n2.File.CreatedOn, n2.Indexes["bai"].CreatedOn)
	}
}
