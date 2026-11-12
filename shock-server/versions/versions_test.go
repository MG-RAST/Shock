package versions

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// setupV4 connects to the test database (MongoDB via SHOCK_TEST_MONGO), stores
// count nodes with an md5 checksum, and makes the next RunVersionUpdates run
// only the Node schema version 4 upgrade.
func setupV4(t *testing.T, count int) {
	t.Helper()
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	conf.MONGODB_HOSTS = host
	conf.MONGODB_DATABASE = "shock_versions_unit_test"
	if err := db.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err := db.Drop(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Drop() })
	savedYes, savedMap := conf.FORCE_YES, VersionMap
	t.Cleanup(func() { conf.FORCE_YES, VersionMap = savedYes, savedMap })
	conf.FORCE_YES = true
	VersionMap = map[string]int{"ACL": 2, "Node": 3}

	ctx, cancel := db.Ctx()
	defer cancel()
	docs := make([]any, count)
	for i := range docs {
		n := node.New("")
		n.File.Checksum["md5"] = "d41d8cd98f00b204e9800998ecf8427e"
		docs[i] = n
	}
	if _, err := db.Collection("Nodes").InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
}

// TestNodeV4UpgradeReportsSaveError checks that a node that cannot be saved
// fails the upgrade, so that the new schema version is not recorded.
func TestNodeV4UpgradeReportsSaveError(t *testing.T) {
	saved := conf.PATH_DATA
	t.Cleanup(func() { conf.PATH_DATA = saved })
	// node directories below a regular file cannot be created
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0644); err != nil {
		t.Fatal(err)
	}
	conf.PATH_DATA = filepath.Join(blocker, "data")
	setupV4(t, 1)
	if err := RunVersionUpdates(); err == nil {
		t.Fatal("RunVersionUpdates succeeded although the node could not be saved")
	}
}

// TestNodeV4UpgradeReportsCursorError checks that a cursor failing partway
// fails the upgrade. It needs a mongod started with
// --setParameter enableTestCommands=1 (for the failCommand fail point).
func TestNodeV4UpgradeReportsCursorError(t *testing.T) {
	saved := conf.PATH_DATA
	t.Cleanup(func() { conf.PATH_DATA = saved })
	conf.PATH_DATA = t.TempDir()
	// more nodes than the first batch (101 documents) holds, so that the
	// cursor has to fetch more with getMore
	setupV4(t, 150)
	admin := db.Database().Client().Database("admin")
	ctx, cancel := db.Ctx()
	defer cancel()
	err := admin.RunCommand(ctx, bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
		{Key: "data", Value: bson.D{
			{Key: "failCommands", Value: bson.A{"getMore"}},
			{Key: "errorCode", Value: 2},
		}},
	}).Err()
	if err != nil {
		t.Skipf("failCommand fail point unavailable (start mongod with --setParameter enableTestCommands=1): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		admin.RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}})
	})
	if err := RunVersionUpdates(); err == nil {
		t.Fatal("RunVersionUpdates succeeded although the cursor failed")
	}
}
