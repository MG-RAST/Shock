package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// TestNodeFileModes checks that node directories are created with mode 0700
// and the sidecar with mode 0600.
func TestNodeFileModes(t *testing.T) {
	saved := conf.PATH_DATA
	t.Cleanup(func() { conf.PATH_DATA = saved })
	conf.PATH_DATA = t.TempDir()

	n := &Node{Id: "0d8f7c2e-3b4a-4c5d-8e9f-0123456789ab"}
	if err := n.Mkdir(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(conf.PATH_DATA, "0d"),
		filepath.Join(conf.PATH_DATA, "0d", "8f", "7c"),
		n.Path(),
		n.IndexPath(),
	} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0700 {
			t.Errorf("%s: mode %o, want 0700", dir, got)
		}
	}

	sidecar := filepath.Join(n.Path(), n.Id+".bson")
	if err := writeSidecar(n, sidecar); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("sidecar: mode %o, want 0600", got)
	}
}
