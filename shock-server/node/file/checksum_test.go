package file

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHasher(t *testing.T) {
	tests := []struct {
		name, data, md5, sha256 string
	}{
		{"empty", "", "d41d8cd98f00b204e9800998ecf8427e", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"abc", "abc", "900150983cd24fb0d6963f7d28e17f72", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHasher()
			_, err := io.Copy(h, strings.NewReader(tt.data))
			assert.NoError(t, err)
			m := map[string]string{"other": "kept"}
			h.SetChecksums(m)
			assert.Equal(t, tt.md5, m["md5"])
			assert.Equal(t, tt.sha256, m["sha256"])
			assert.Equal(t, "kept", m["other"])
		})
	}
}
