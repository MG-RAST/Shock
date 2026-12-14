package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// TestUpdateMoveFileInvalidLaterParameter checks that a move_file path
// upload whose other parameters are invalid fails before the file is moved:
// the source file stays in place with its content and the node directory
// holds no data file (the caller removes the node directory on error).
func TestUpdateMoveFileInvalidLaterParameter(t *testing.T) {
	needMove(t)
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")

	attrFile := filepath.Join(t.TempDir(), "attributes.json")
	for _, c := range []struct {
		name   string
		params map[string]string
		files  bool
	}{
		{"attributes_str", map[string]string{"attributes_str": "{bad"}, false},
		{"attributes and attributes_str", map[string]string{"attributes_str": "{}"}, true},
		{"linkage without ids", map[string]string{"linkage": "parent"}, false},
		{"priority", map[string]string{"priority": "x"}, false},
		{"expiration", map[string]string{"expiration": "soon"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newImportNode(t)
			params := map[string]string{"path": src, "action": "move_file"}
			for k, v := range c.params {
				params[k] = v
			}
			files := file.FormFiles{}
			if c.files {
				mustOK(t, os.WriteFile(attrFile, []byte("{}"), 0600))
				files["attributes"] = file.FormFile{Name: "attributes.json", Path: attrFile, Checksum: map[string]string{}}
			}
			assert.Error(t, n.Update(params, files, true))

			got, err := os.ReadFile(src)
			mustOK(t, err)
			assert.Equal(t, "good", string(got), "source file in place with its content")
			_, err = os.Lstat(n.ownDataPath())
			assert.True(t, errors.Is(err, os.ErrNotExist), "no data file in the node directory")
		})
	}
}

// TestUpdateMoveFileWithFileName checks that a valid move_file path upload
// moves the file into the node and that file_name still sets the name.
func TestUpdateMoveFileWithFileName(t *testing.T) {
	needMove(t)
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")
	s := &memStore{nodes: map[string]*Node{}}
	prev := store
	store = s
	t.Cleanup(func() { store = prev })

	n := newImportNode(t)
	params := map[string]string{"path": src, "action": "move_file", "file_name": "lk-named.txt", "attributes_str": `{"k":"v"}`, "priority": "3"}
	mustOK(t, n.Update(params, file.FormFiles{}, true))

	_, err := os.Lstat(src)
	assert.True(t, errors.Is(err, os.ErrNotExist), "move_file removes the source")
	got, err := os.ReadFile(n.ownDataPath())
	mustOK(t, err)
	assert.Equal(t, "good", string(got))
	stored, err := s.Load(n.Id)
	mustOK(t, err)
	assert.Equal(t, "lk-named.txt", stored.File.Name)
	assert.Equal(t, int64(4), stored.File.Size)
	assert.Equal(t, 3, stored.Priority)
	assert.Equal(t, map[string]interface{}{"k": "v"}, stored.Attributes)
}
