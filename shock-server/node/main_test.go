package node_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
)

// dbReady is true when SHOCK_TEST_MONGO names a MongoDB host for the
// database-backed tests; otherwise those tests are skipped.
var dbReady bool

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shock-node-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	conf.PATH_DATA = dir
	if host := os.Getenv("SHOCK_TEST_MONGO"); host != "" {
		conf.MONGODB_HOSTS = host
		conf.MONGODB_DATABASE = "shock_node_unit_test"
		if err := db.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "db.Initialize:", err)
			os.Exit(1)
		}
		if err := node.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "node.Initialize:", err)
			os.Exit(1)
		}
		dbReady = true
	}
	code := m.Run()
	if dbReady {
		db.Drop()
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

func needDB(t *testing.T) {
	t.Helper()
	if !dbReady {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
}
