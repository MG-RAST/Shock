package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestMigB4ReloadRecordsVersions runs the --reload code path on a data
// directory with a legacy sidecar, a current one and a corrupt one, against
// an empty database (MongoDB via SHOCK_TEST_MONGO).
func TestMigB4ReloadRecordsVersions(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	dataDir := t.TempDir()
	conf.PATH_DATA = dataDir
	conf.RELOAD = dataDir
	conf.MONGODB_HOSTS = host
	conf.MONGODB_DATABASE = "shock_reload_unit_test"
	if err := db.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Drop() })
	ctx, cancel := db.Ctx()
	defer cancel()
	// leftovers from an earlier run, and a stale Versions entry that the
	// reload must replace
	db.Drop()
	db.Collection("Versions").InsertOne(ctx, db.M{"name": "ACL", "version": 1})

	write := func(id string, doc any) {
		dir := filepath.Join(dataDir, id[0:2], id[2:4], id[4:6], id)
		if err := os.MkdirAll(dir, 0777); err != nil {
			t.Fatal(err)
		}
		var b []byte
		switch d := doc.(type) {
		case []byte:
			b = d
		default:
			var err error
			if b, err = bson.Marshal(d); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, id+".bson"), b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	const legacyID = "8e2f3a41-5b6c-4d7e-8f90-0123456789c1"
	const currentID = "8e2f3a41-5b6c-4d7e-8f90-0123456789c2"
	const brokenID = "8e2f3a41-5b6c-4d7e-8f90-0123456789c3"
	write(legacyID, bson.D{{Key: "id", Value: legacyID}, {Key: "file", Value: bson.D{{Key: "name", Value: "x"}}},
		{Key: "acl", Value: bson.D{{Key: "owner", Value: ""}, {Key: "read", Value: bson.A{}}, {Key: "write", Value: bson.A{}}, {Key: "delete", Value: bson.A{}}}},
		{Key: "public", Value: true}})
	cur := node.New("")
	cur.Id = currentID
	cur.Acl.Owner = "u1"
	cur.Acl.Delete = []string{}
	write(currentID, cur)
	write(brokenID, []byte("garbage!"))

	err := reload(dataDir)
	if err == nil || !strings.Contains(err.Error(), "1 node directories could not be reloaded") || !strings.Contains(err.Error(), brokenID) {
		t.Fatalf("reload error = %v", err)
	}

	// the good nodes are stored, the legacy one upgraded
	l, lerr := node.Load(legacyID)
	if lerr != nil || l.Acl.Owner != "public" || len(l.Acl.Delete) != 1 {
		t.Fatalf("legacy node: %+v, %v", l, lerr)
	}
	c, cerr := node.Load(currentID)
	if cerr != nil || c.Acl.Owner != "u1" || len(c.Acl.Delete) != 0 {
		t.Fatalf("current node: %+v, %v", c, cerr)
	}

	// schema versions are recorded, so the next start skips the in-database upgrades
	cursor, err := db.Collection("Versions").Find(ctx, db.M{})
	if err != nil {
		t.Fatal(err)
	}
	var vs []struct {
		Name    string `bson:"name"`
		Version int    `bson:"version"`
	}
	if err := cursor.All(ctx, &vs); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, v := range vs {
		got[v.Name] = v.Version
	}
	if len(vs) != len(conf.VERSIONS) {
		t.Errorf("Versions has %d entries: %v", len(vs), vs)
	}
	for k, v := range conf.VERSIONS {
		if got[k] != v {
			t.Errorf("Versions[%s] = %d, want %d", k, got[k], v)
		}
	}

	// the dropped indexes are recreated
	for coll, want := range map[string]string{"Nodes": "id_1", "Users": "uuid_1", "Versions": "name_1"} {
		specs, err := db.Collection(coll).Indexes().ListSpecifications(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range specs {
			if s.Name == want && s.Unique != nil && *s.Unique {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: unique index %s missing after reload", coll, want)
		}
	}
}

// TestMigB4ReloadDBRecordsVersionsFirst checks that the schema versions are
// recorded when the database is re-initialized, before any node is reloaded,
// so that a reload that stops partway does not leave nodes without versions.
func TestMigB4ReloadDBRecordsVersionsFirst(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	conf.MONGODB_HOSTS = host
	conf.MONGODB_DATABASE = "shock_reload_unit_test"
	if err := db.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Drop() })
	if err := reloadDB(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	for k, v := range conf.VERSIONS {
		var got struct {
			Version int `bson:"version"`
		}
		if err := db.Collection("Versions").FindOne(ctx, db.M{"name": k}).Decode(&got); err != nil || got.Version != v {
			t.Errorf("Versions[%s] = %d (%v), want %d", k, got.Version, err, v)
		}
	}
}

// TestReloadDBRecreatesWorkerIndexes checks that re-initializing the database
// creates the indexes that the remote delete worker and the node archive
// worker read their collections through: both were started before the drop,
// and their hinted queries fail without the index.
func TestReloadDBRecreatesWorkerIndexes(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	conf.MONGODB_HOSTS = host
	conf.MONGODB_DATABASE = "shock_reload_unit_test"
	if err := db.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Drop() })
	if err := reloadDB(); err != nil {
		t.Fatal(err)
	}
	for coll, want := range map[string]string{"RemoteDeletes": "next_try_1", "NodeArchives": "dirty_since_1"} {
		ctx, cancel := db.Ctx()
		cur, err := db.Collection(coll).Indexes().List(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var specs []struct {
			Name string `bson:"name"`
		}
		err = cur.All(ctx, &specs)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range specs {
			found = found || s.Name == want
		}
		if !found {
			t.Errorf("%s: index %s missing after reloadDB, have %v", coll, want, specs)
		}
	}
}

// TestReloadWalkReportsUnreadablePaths checks that a path the walk cannot
// read is reported as failed instead of being skipped silently.
func TestReloadWalkReportsUnreadablePaths(t *testing.T) {
	r := &dirReloader{}
	if err := r.walk("/data/ab", nil, errors.New("permission denied")); err != nil {
		t.Fatalf("walk = %v, want nil (continue with the other directories)", err)
	}
	if len(r.failed) != 1 || !strings.Contains(r.failed[0], "/data/ab: permission denied") {
		t.Errorf("failed = %v", r.failed)
	}
}
