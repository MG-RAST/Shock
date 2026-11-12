package node

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckLocalPath(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		allowed string
		wantErr bool
	}{
		{"empty config refuses", "/etc/passwd", "", true},
		{"only separators refuses", "/etc/passwd", ", ,", true},
		{"inside allowed", "/data/import/a.txt", "/data/import", false},
		{"trailing slash in config", "/data/import/a.txt", "/data/import/", false},
		{"sibling prefix refused", "/data/import2/a.txt", "/data/import", true},
		{"dotdot escape refused", "/data/import/../secret", "/data/import", true},
		{"second entry matches", "/b/x", "/a,,/b", false},
		{"relative path refused", "data/import/a.txt", "/data/import", true},
		{"empty path refused", "", "/data/import", true},
		{"the directory itself refused", "/data/import", "/data/import", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLocalPath(tt.path, tt.allowed)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
