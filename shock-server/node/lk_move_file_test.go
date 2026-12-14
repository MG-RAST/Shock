package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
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

// lkUpsertHookStore is a memStore whose Upsert runs hook and fails with its
// error, if hook is set.
type lkUpsertHookStore struct {
	*memStore
	hook func() error
}

func (s *lkUpsertHookStore) Upsert(n *Node) error {
	if s.hook != nil {
		return s.hook()
	}
	return s.memStore.Upsert(n)
}

// lkSaveFails installs a store whose Upsert runs hook and fails with its
// error.
func lkSaveFails(t *testing.T, hook func() error) {
	t.Helper()
	prev := store
	store = &lkUpsertHookStore{memStore: &memStore{nodes: map[string]*Node{}}, hook: hook}
	t.Cleanup(func() { store = prev })
}

// TestUpdateMoveFileSaveFails checks that a move_file path upload whose save
// fails after the move puts the file back at its path with its content, for
// PUT (Update of an existing node) and POST (CreateNodeUpload); the node
// directory holds no data file afterwards (POST removes it).
func TestUpdateMoveFileSaveFails(t *testing.T) {
	needMove(t)
	useLogger()
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")
	lkSaveFails(t, func() error { return errors.New("store unavailable") })
	params := func() map[string]string { return map[string]string{"path": src, "action": "move_file"} }

	t.Run("PUT", func(t *testing.T) {
		n := newImportNode(t)
		err := n.Update(params(), file.FormFiles{}, false)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "store unavailable")
			assert.NotErrorIs(t, err, errMovedFileKept)
		}
		got, rerr := os.ReadFile(src)
		mustOK(t, rerr)
		assert.Equal(t, "good", string(got), "source file back with its content")
		_, serr := os.Lstat(n.ownDataPath())
		assert.True(t, errors.Is(serr, os.ErrNotExist), "no data file in the node directory")
	})

	t.Run("POST", func(t *testing.T) {
		n, err := CreateNodeUpload(copyAdmin, params(), file.FormFiles{})
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "store unavailable")
		}
		got, rerr := os.ReadFile(src)
		mustOK(t, rerr)
		assert.Equal(t, "good", string(got), "source file back with its content")
		if assert.NotNil(t, n) {
			_, serr := os.Lstat(n.Path())
			assert.True(t, errors.Is(serr, os.ErrNotExist), "node directory removed")
		}
	})
}

// TestUpdateMoveFileSaveFailsSourceTaken checks that when the save fails
// after a move_file import and a new file was created at the source path
// meanwhile, the new file is not replaced and the moved file is kept in the
// node directory (POST does not remove it, only the rest of the directory).
func TestUpdateMoveFileSaveFailsSourceTaken(t *testing.T) {
	needMove(t)
	useLogger()
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")
	lkSaveFails(t, func() error {
		if err := os.WriteFile(src, []byte("new file"), 0600); err != nil {
			return err
		}
		return errors.New("store unavailable")
	})
	params := func() map[string]string { return map[string]string{"path": src, "action": "move_file"} }

	t.Run("PUT", func(t *testing.T) {
		mustOK(t, os.WriteFile(src, []byte("good"), 0600))
		n := newImportNode(t)
		err := n.Update(params(), file.FormFiles{}, false)
		assert.ErrorIs(t, err, errMovedFileKept)
		got, rerr := os.ReadFile(src)
		mustOK(t, rerr)
		assert.Equal(t, "new file", string(got), "file at the source path not replaced")
		got, rerr = os.ReadFile(n.ownDataPath())
		mustOK(t, rerr)
		assert.Equal(t, "good", string(got), "moved file kept in the node directory")
	})

	t.Run("POST", func(t *testing.T) {
		mustOK(t, os.WriteFile(src, []byte("good"), 0600))
		n, err := CreateNodeUpload(copyAdmin, params(), file.FormFiles{})
		assert.ErrorIs(t, err, errMovedFileKept)
		if !assert.NotNil(t, n) {
			return
		}
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		got, rerr := os.ReadFile(src)
		mustOK(t, rerr)
		assert.Equal(t, "new file", string(got), "file at the source path not replaced")
		got, rerr = os.ReadFile(n.ownDataPath())
		mustOK(t, rerr)
		assert.Equal(t, "good", string(got), "moved file kept in the node directory")
		entries, rerr := os.ReadDir(n.Path())
		mustOK(t, rerr)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.Equal(t, []string{n.Id + ".data"}, names, "only the data file is left in the node directory")
	})
}

// TestUpdatePartsNodeRefusesPath checks that a request on a parts node with
// a path import, alone or together with a part file, is refused before
// anything is moved or assembled: the source file and the part upload stay
// in place, no part is recorded and no assembly is started.
func TestUpdatePartsNodeRefusesPath(t *testing.T) {
	needMove(t)
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")
	for _, withPart := range []bool{true, false} {
		t.Run(fmt.Sprintf("part file %v", withPart), func(t *testing.T) {
			n := newImportNode(t)
			mustOK(t, n.initParts("1", ""))
			files := file.FormFiles{}
			partPath := filepath.Join(t.TempDir(), "part1")
			if withPart {
				mustOK(t, os.WriteFile(partPath, []byte("part"), 0600))
				files["1"] = file.FormFile{Name: "part1", Path: partPath, Checksum: map[string]string{}}
			}
			t.Cleanup(func() { locker.FileLockMgr.Remove(n.Id) })
			err := n.Update(map[string]string{"path": src, "action": "move_file"}, files, true)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "path parameter")
			}

			got, rerr := os.ReadFile(src)
			mustOK(t, rerr)
			assert.Equal(t, "good", string(got), "source file in place with its content")
			_, serr := os.Lstat(n.ownDataPath())
			assert.True(t, errors.Is(serr, os.ErrNotExist), "no data file in the node directory")
			assert.Equal(t, 0, n.Parts.Length, "no part recorded")
			assert.Nil(t, locker.FileLockMgr.Get(n.Id), "no assembly started")
			if withPart {
				_, serr = os.Stat(partPath)
				assert.NoError(t, serr, "part upload not moved")
			}
		})
	}
}
