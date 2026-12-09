package node_test

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
)

// nodeIndexes returns name -> unique of the indexes of the Nodes collection.
func nodeIndexes(t *testing.T) map[string]bool {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	specs, err := db.Collection("Nodes").Indexes().ListSpecifications(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range specs {
		got[s.Name] = s.Unique != nil && *s.Unique
	}
	return got
}

func dropNodeIndexes(t *testing.T) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	if err := db.Collection("Nodes").Indexes().DropAll(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestNodeIndexesSkipEmptyAttributeNames checks that empty attribute_indexes
// entries (a trailing comma, ", ,") do not stop the other indexes, including
// the unique id index, from being created.
func TestNodeIndexesSkipEmptyAttributeNames(t *testing.T) {
	needDB(t)
	saved := conf.MONGODB_ATTRIBUTE_INDEXES
	t.Cleanup(func() {
		conf.MONGODB_ATTRIBUTE_INDEXES = saved
		dropNodeIndexes(t)
		node.Initialize()
	})
	dropNodeIndexes(t)
	conf.MONGODB_ATTRIBUTE_INDEXES = "project, , sample,"
	if err := node.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	got := nodeIndexes(t)
	if unique, ok := got["id_1"]; !ok || !unique {
		t.Errorf("unique id_1 index missing: %v", got)
	}
	for _, want := range []string{"acl.read_1", "attributes.project_1", "attributes.sample_1"} {
		if _, ok := got[want]; !ok {
			t.Errorf("index %s missing: %v", want, got)
		}
	}
}

// TestNodeIndexesReportInvalidAttributeName checks that an attribute index
// MongoDB rejects is reported instead of silently dropping all node indexes.
func TestNodeIndexesReportInvalidAttributeName(t *testing.T) {
	needDB(t)
	saved := conf.MONGODB_ATTRIBUTE_INDEXES
	t.Cleanup(func() {
		conf.MONGODB_ATTRIBUTE_INDEXES = saved
		dropNodeIndexes(t)
		node.Initialize()
	})
	dropNodeIndexes(t)
	conf.MONGODB_ATTRIBUTE_INDEXES = "project,$bad"
	if err := node.Initialize(); err == nil {
		t.Fatalf("Initialize accepted the attribute index $bad; indexes: %v", nodeIndexes(t))
	}
}
