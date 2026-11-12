package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckLocalPath(t *testing.T) {
	// Layout below a temp dir:
	//   import/a.txt
	//   import/sub/b.txt
	//   import/inlink     -> import/a.txt   (symlink staying inside)
	//   import/outlink    -> secret.txt     (symlink leaving the root)
	//   import/outdir     -> /              (directory symlink leaving the root)
	//   import/dangling   -> import/missing
	//   import2/c.txt
	//   secret.txt
	//   rootlink          -> import         (allowed root given as a symlink)
	base := t.TempDir()
	mk := func(rel string) {
		p := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ln := func(target, rel string) {
		if err := os.Symlink(target, filepath.Join(base, rel)); err != nil {
			t.Fatal(err)
		}
	}
	mk("import/a.txt")
	mk("import/sub/b.txt")
	mk("import2/c.txt")
	mk("secret.txt")
	ln(filepath.Join(base, "import/a.txt"), "import/inlink")
	ln(filepath.Join(base, "secret.txt"), "import/outlink")
	ln("/", "import/outdir")
	ln(filepath.Join(base, "import/missing"), "import/dangling")
	ln(filepath.Join(base, "import"), "rootlink")

	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}

	// B expands to the temp dir in path, allowed and want.
	B := func(s string) string { return strings.ReplaceAll(s, "B", base) }

	tests := []struct {
		name     string
		path     string
		allowed  string
		want     string // resolved path relative to the resolved base; "" means error
		notExist bool
	}{
		{"empty config refuses", "B/import/a.txt", "", "", false},
		{"only separators refuses", "B/import/a.txt", ", ,", "", false},
		{"only relative entries refuses", "B/import/a.txt", "import, data", "", false},
		{"inside allowed", "B/import/a.txt", "B/import", "import/a.txt", false},
		{"nested inside allowed", "B/import/sub/b.txt", "B/import", "import/sub/b.txt", false},
		{"trailing slash in config", "B/import/a.txt", "B/import/", "import/a.txt", false},
		{"sibling prefix refused", "B/import2/c.txt", "B/import", "", false},
		{"dotdot escape refused", "B/import/../secret.txt", "B/import", "", false},
		{"second entry matches", "B/import2/c.txt", "/nonexistent,,B/import2", "import2/c.txt", false},
		{"relative entry ignored", "B/import/a.txt", "import,B/import", "import/a.txt", false},
		{"relative path refused", "import/a.txt", "B/import", "", false},
		{"empty path refused", "", "B/import", "", false},
		{"the directory itself refused", "B/import", "B/import", "", false},
		{"symlink inside root resolved", "B/import/inlink", "B/import", "import/a.txt", false},
		{"symlink to file outside root refused", "B/import/outlink", "B/import", "", false},
		{"symlinked dir outside root refused", "B/import/outdir/B/secret.txt", "B/import", "", false},
		{"symlinked allowed root", "B/rootlink/a.txt", "B/rootlink", "import/a.txt", false},
		{"missing file is not found", "B/import/missing", "B/import", "", true},
		{"dangling symlink is not found", "B/import/dangling", "B/import", "", true},
		{"missing file outside root not probed", "B/elsewhere/missing", "B/import", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := checkLocalPath(B(tt.path), B(tt.allowed))
			if tt.want == "" {
				assert.Error(t, err)
				assert.Equal(t, "", got)
				assert.Equal(t, tt.notExist, os.IsNotExist(err), "IsNotExist(%v)", err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, filepath.Join(resolvedBase, tt.want), got)
			}
		})
	}
}

func TestCheckLocalPathNotConfigured(t *testing.T) {
	for _, allowed := range []string{"", " , ", "import", "data, import/"} {
		_, err := checkLocalPath("/var/tmp/x", allowed)
		if assert.Error(t, err, "allowed=%q", allowed) {
			assert.Contains(t, err.Error(), "must be configured", "allowed=%q", allowed)
		}
	}
}
