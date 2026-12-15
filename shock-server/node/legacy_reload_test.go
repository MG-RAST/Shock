package node_test

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Database-backed tests of node.ReloadFromDisk / node.ReloadNode with legacy
// and current sidecars (MongoDB via SHOCK_TEST_MONGO).

func migB4NodeDir(id string) string {
	return filepath.Join(conf.PATH_DATA, id[0:2], id[2:4], id[4:6], id)
}

// migB4RawDoc returns the stored document without _id, as a map (map order
// in BSON documents written from Go maps is random).
func migB4RawDoc(t *testing.T, id string) bson.M {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	var m bson.M
	if err := db.Collection("Nodes").FindOne(ctx, db.M{"id": id}).Decode(&m); err != nil {
		t.Fatalf("find %s: %v", id, err)
	}
	delete(m, "_id")
	return m
}

func migB4DeleteDoc(t *testing.T, id string) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	if _, err := db.Collection("Nodes").DeleteMany(ctx, db.M{"id": id}); err != nil {
		t.Fatal(err)
	}
}

func migB4Cleanup(t *testing.T, id string) {
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		db.Collection("Nodes").DeleteMany(ctx, db.M{"id": id})
		os.RemoveAll(migB4NodeDir(id))
	})
}

func migB4WriteSidecar(t *testing.T, id string, doc bson.D) string {
	t.Helper()
	dir := migB4NodeDir(id)
	if err := os.MkdirAll(dir, 0777); err != nil {
		t.Fatal(err)
	}
	b, err := bson.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".bson"), b, 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func migB4Read(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A node of a 2014 installation (ACL schema 1, Node schema 1) whose sidecar
// was never rewritten, and a parts node from before Node schema 3.
func TestMigB4ReloadLegacySidecars(t *testing.T) {
	needDB(t)
	const basicID = "7d1e2f30-4a5b-4c6d-8e7f-0123456789b4"
	const partsID = "7d1e2f30-4a5b-4c6d-9e7f-0123456789b5"
	migB4Cleanup(t, basicID)
	migB4Cleanup(t, partsID)
	created := time.Date(2014, 11, 3, 10, 20, 30, 0, time.UTC)
	dataMod := time.Date(2014, 11, 3, 10, 20, 31, 0, time.UTC)

	legacyACL := bson.D{{Key: "owner", Value: ""}, {Key: "read", Value: bson.A{}}, {Key: "write", Value: bson.A{}}, {Key: "delete", Value: bson.A{}}}
	legacyFile := func(md5 string) bson.D {
		cs := bson.D{}
		if md5 != "" {
			cs = bson.D{{Key: "md5", Value: md5}}
		}
		return bson.D{{Key: "name", Value: "legacy.txt"}, {Key: "size", Value: int64(5)}, {Key: "checksum", Value: cs},
			{Key: "format", Value: ""}, {Key: "path", Value: ""}, {Key: "virtual", Value: false}, {Key: "virtual_parts", Value: bson.A{}}}
	}
	basicDir := migB4WriteSidecar(t, basicID, bson.D{
		{Key: "id", Value: basicID},
		{Key: "version", Value: "0123456789abcdef0123456789abcdef"},
		{Key: "file", Value: legacyFile("5d41402abc4b2a76b9719d911017c592")},
		{Key: "attributes", Value: bson.D{{Key: "migb4", Value: "legacy"}}},
		{Key: "public", Value: true},
		{Key: "indexes", Value: bson.D{{Key: "size", Value: bson.D{{Key: "index_type", Value: "size"}, {Key: "total_units", Value: int64(1)}, {Key: "average_unit_size", Value: int64(5)}}}}},
		{Key: "acl", Value: legacyACL},
		{Key: "version_parts", Value: bson.D{}},
		{Key: "tags", Value: bson.A{}},
		{Key: "revisions", Value: bson.A{}},
		{Key: "linkage", Value: bson.A{}},
		{Key: "created_on", Value: "Mon Nov  3 04:20:30 CST 2014"},
		{Key: "last_modified", Value: "-"},
	})
	if err := os.WriteFile(filepath.Join(basicDir, basicID+".data"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(filepath.Join(basicDir, basicID+".data"), dataMod, dataMod)

	partsDir := migB4WriteSidecar(t, partsID, bson.D{
		{Key: "id", Value: partsID},
		{Key: "version", Value: "fedcba9876543210fedcba9876543210"},
		{Key: "file", Value: legacyFile("")},
		{Key: "attributes", Value: nil},
		{Key: "indexes", Value: bson.D{}},
		{Key: "acl", Value: bson.D{{Key: "owner", Value: "u1"}, {Key: "read", Value: bson.A{"u1"}}, {Key: "write", Value: bson.A{"u1"}}, {Key: "delete", Value: bson.A{}}}},
		{Key: "created_on", Value: created},
		{Key: "last_modified", Value: created},
		{Key: "type", Value: "parts"},
		{Key: "parts", Value: nil},
	})
	os.MkdirAll(filepath.Join(partsDir, "parts"), 0777)
	partsJSON := filepath.Join(partsDir, "parts", "parts.json")
	if err := os.WriteFile(partsJSON, []byte(`{"count":2,"length":1,"varlen":false,"parts":[["1","p1","5","md5a"],[]],"compression":"gzip"}`), 0644); err != nil {
		t.Fatal(err)
	}

	// first reload: upgrade, rewrite sidecar, store
	steps, err := node.ReloadNode(basicDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{node.LegacyStringDates, node.LegacyACLv2, node.LegacyNodeV2, node.LegacyNodeV4}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("basic steps = %v, want %v", steps, want)
	}
	if err := node.ReloadFromDisk(partsDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partsJSON); !os.IsNotExist(err) {
		t.Fatalf("parts.json not removed after migration: %v", err)
	}

	n, err := node.Load(basicID)
	if err != nil {
		t.Fatal(err)
	}
	if want := (acl.Acl{Owner: "public", Read: []string{"public"}, Write: []string{"public"}, Delete: []string{"public"}}); !reflect.DeepEqual(n.Acl, want) {
		t.Errorf("acl = %#v", n.Acl)
	}
	if !n.File.CreatedOn.Equal(dataMod) || n.Indexes["size"].CreatedOn.IsZero() {
		t.Errorf("file/index times: %v %v", n.File.CreatedOn, n.Indexes["size"].CreatedOn)
	}
	if want := time.Date(2014, 11, 3, 10, 20, 30, 0, time.UTC); !n.CreatedOn.Equal(want) || !n.LastModified.IsZero() {
		t.Errorf("node dates: %v %v", n.CreatedOn, n.LastModified)
	}
	if n.Version != "0123456789abcdef0123456789abcdef" {
		t.Errorf("version changed: %s", n.Version)
	}
	doc := migB4RawDoc(t, basicID)
	if _, has := doc["public"]; has {
		t.Error("stored document has the old public field")
	}
	if _, ok := doc["created_on"].(bson.DateTime); !ok {
		t.Errorf("created_on stored as %T", doc["created_on"])
	}

	p, err := node.Load(partsID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Parts == nil || p.Parts.Count != 2 || p.Parts.Length != 1 || p.Parts.Compression != "gzip" || len(p.Parts.Parts) != 2 {
		t.Fatalf("parts = %#v", p.Parts)
	}
	// owner set, delete list empty: no ACL v2 change for "u1", but the empty
	// delete list of a pre-v4 sidecar becomes public, as in versions.go
	if want := (acl.Acl{Owner: "u1", Read: []string{"u1"}, Write: []string{"u1"}, Delete: []string{"public"}}); !reflect.DeepEqual(p.Acl, want) {
		t.Errorf("parts acl = %#v", p.Acl)
	}
	if !p.File.CreatedOn.IsZero() {
		t.Errorf("node without md5 got a file time: %v", p.File.CreatedOn)
	}

	// sidecars are current-format now; a second reload changes nothing
	for _, c := range []struct{ id, dir string }{{basicID, basicDir}, {partsID, partsDir}} {
		sidecar := filepath.Join(c.dir, c.id+".bson")
		b1 := migB4Read(t, sidecar)
		_, info, err := node.DecodeSidecar(b1)
		if err != nil || info != (node.SidecarInfo{}) {
			t.Fatalf("%s: rewritten sidecar info %+v, err %v", c.id, info, err)
		}
		if _, err := bson.Raw(b1).LookupErr("public"); err == nil {
			t.Errorf("%s: rewritten sidecar has the public field", c.id)
		}
		fi1, _ := os.Stat(sidecar)
		d1 := migB4RawDoc(t, c.id)
		migB4DeleteDoc(t, c.id)
		steps, err := node.ReloadNode(c.dir)
		if err != nil || len(steps) != 0 {
			t.Fatalf("%s: second reload steps %v, err %v", c.id, steps, err)
		}
		if !bytes.Equal(migB4Read(t, sidecar), b1) {
			t.Errorf("%s: second reload rewrote the sidecar", c.id)
		}
		if fi2, _ := os.Stat(sidecar); !fi2.ModTime().Equal(fi1.ModTime()) {
			t.Errorf("%s: sidecar mtime changed", c.id)
		}
		if d2 := migB4RawDoc(t, c.id); !reflect.DeepEqual(d1, d2) {
			t.Errorf("%s: document changed by the second reload:\n%v\n%v", c.id, d1, d2)
		}
	}
}

// Reloading a current installation must not change any node: neither the
// sidecar on disk nor the stored document.
func TestMigB4ReloadCurrentNodeUnchanged(t *testing.T) {
	needDB(t)
	n := node.New("")
	migB4Cleanup(t, n.Id)
	n.Type = "basic"
	n.Attributes = map[string]any{"migb4": "current", "nested": map[string]any{"a": int32(1), "b": []any{"x", 2.5}}}
	n.File.Name = "f.txt"
	n.File.Size = 5
	n.File.Checksum["md5"] = "5d41402abc4b2a76b9719d911017c592" // md5 but zero file time
	n.Indexes["bai"] = &node.IdxInfo{Type: "bai"}               // index being built
	n.Acl = acl.Acl{Owner: "u1", Read: []string{"u1"}, Write: []string{}, Delete: []string{}}
	if err := n.Mkdir(); err != nil {
		t.Fatal(err)
	}
	if err := n.Save(); err != nil {
		t.Fatal(err)
	}
	dir := migB4NodeDir(n.Id)
	sidecar := filepath.Join(dir, n.Id+".bson")
	b0 := migB4Read(t, sidecar)
	fi0, _ := os.Stat(sidecar)
	d0 := migB4RawDoc(t, n.Id)

	for i := 0; i < 2; i++ {
		migB4DeleteDoc(t, n.Id)
		steps, err := node.ReloadNode(dir)
		if err != nil || len(steps) != 0 {
			t.Fatalf("reload %d: steps %v, err %v", i, steps, err)
		}
		if !bytes.Equal(migB4Read(t, sidecar), b0) {
			t.Fatalf("reload %d rewrote the sidecar of a current node", i)
		}
		if fi, _ := os.Stat(sidecar); !fi.ModTime().Equal(fi0.ModTime()) {
			t.Fatalf("reload %d touched the sidecar", i)
		}
		if d := migB4RawDoc(t, n.Id); !reflect.DeepEqual(d, d0) {
			t.Fatalf("reload %d changed the document:\n%v\n%v", i, d0, d)
		}
	}
	// upsert over an existing document, too
	if steps, err := node.ReloadNode(dir); err != nil || len(steps) != 0 {
		t.Fatalf("upsert reload: steps %v, err %v", steps, err)
	}
	if d := migB4RawDoc(t, n.Id); !reflect.DeepEqual(d, d0) {
		t.Fatal("upsert reload changed the document")
	}
	l, err := node.Load(n.Id)
	if err != nil {
		t.Fatal(err)
	}
	if l.Acl.Owner != "u1" || len(l.Acl.Write) != 0 || len(l.Acl.Delete) != 0 || !l.File.CreatedOn.IsZero() || !l.Indexes["bai"].CreatedOn.IsZero() {
		t.Fatalf("current node changed: acl %#v file time %v", l.Acl, l.File.CreatedOn)
	}
}

func TestMigB4ReloadErrors(t *testing.T) {
	needDB(t)
	const id = "7d1e2f30-4a5b-4c6d-ae7f-0123456789b6"
	migB4Cleanup(t, id)
	dir := migB4NodeDir(id)
	if _, err := node.ReloadNode(dir); !os.IsNotExist(err) {
		t.Fatalf("missing sidecar: %v", err)
	}
	os.MkdirAll(dir, 0777)
	os.WriteFile(filepath.Join(dir, id+".bson"), []byte("garbage!"), 0644)
	if _, err := node.ReloadNode(dir); err == nil {
		t.Fatal("expected an error for a corrupt sidecar")
	}
	if _, err := node.Load(id); err == nil {
		t.Fatal("corrupt sidecar stored")
	}

	// the sidecar of another node in this directory is refused
	other := node.New("")
	migB4Cleanup(t, other.Id)
	if err := other.Mkdir(); err != nil {
		t.Fatal(err)
	}
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	foreign := migB4Read(t, filepath.Join(migB4NodeDir(other.Id), other.Id+".bson"))
	os.WriteFile(filepath.Join(dir, id+".bson"), foreign, 0644)
	if _, err := node.ReloadNode(dir); err == nil || !strings.Contains(err.Error(), "is the document of node") {
		t.Fatalf("sidecar of another node: %v", err)
	}
	if _, err := node.Load(id); err == nil {
		t.Fatal("sidecar of another node stored under this id")
	}
}
