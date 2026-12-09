package node

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// memStore keeps copies of nodes in memory; Upsert fails with failUpsert when set.
type memStore struct {
	mu         sync.Mutex
	nodes      map[string]*Node
	failUpsert error
}

func copyNode(n *Node) *Node {
	c := *n
	c.Indexes = Indexes{}
	for k, v := range n.Indexes {
		i := *v
		c.Indexes[k] = &i
	}
	return &c
}

func (s *memStore) EnsureIndexes() error { return nil }
func (s *memStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	return 0, errors.New("not implemented")
}
func (s *memStore) Distinct(q db.M, field string) ([]any, error) {
	return nil, errors.New("not implemented")
}
func (s *memStore) Delete(q db.M) error { return errors.New("not implemented") }
func (s *memStore) Load(id string) (*Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return copyNode(n), nil
}
func (s *memStore) Upsert(n *Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failUpsert != nil {
		return s.failUpsert
	}
	s.nodes[n.Id] = copyNode(n)
	return nil
}

// useMemStore installs a memStore holding a node with id and its directories.
func useMemStore(t *testing.T, id string) (*memStore, *Node) {
	t.Helper()
	s := &memStore{nodes: map[string]*Node{}}
	prev := store
	store = s
	t.Cleanup(func() { store = prev })
	n := &Node{Id: id, Indexes: Indexes{}}
	if err := n.Mkdir(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	if err := s.Upsert(n); err != nil {
		t.Fatal(err)
	}
	return s, n
}

func TestLockAndLoadSeesChangesMadeUnderTheLock(t *testing.T) {
	id := "a1b2c3d4-0000-4000-8000-00000000lock"
	s, _ := useMemStore(t, id)
	stale, err := Load(id)
	if err != nil {
		t.Fatal(err)
	}

	// another request holds the lock and adds an uploaded index meanwhile
	if err := locker.NodeLockMgr.LockNode(id); err != nil {
		t.Fatal(err)
	}
	got := make(chan *Node, 1)
	go func() {
		n, err := LockAndLoad(id)
		assert.NoError(t, err)
		got <- n
	}()
	select {
	case <-got:
		t.Fatal("LockAndLoad returned while the node was locked")
	case <-time.After(100 * time.Millisecond):
	}
	s.mu.Lock()
	s.nodes[id].Indexes["chunks"] = &IdxInfo{Type: "chunks", TotalUnits: 2, Uploaded: true}
	s.mu.Unlock()
	locker.NodeLockMgr.UnlockNode(id)

	n := <-got
	defer locker.NodeLockMgr.UnlockNode(id)
	if n == nil {
		t.FailNow()
	}
	if assert.Contains(t, n.Indexes, "chunks") {
		assert.True(t, n.Indexes["chunks"].Uploaded)
	}
	assert.NotContains(t, stale.Indexes, "chunks", "a node loaded before the lock does not see the change")
}

func TestLockAndLoadReleasesTheLockOnLoadError(t *testing.T) {
	useMemStore(t, "a1b2c3d4-0000-4000-8000-0000000exist")
	missing := "a1b2c3d4-0000-4000-8000-00000missing"
	_, err := LockAndLoad(missing)
	assert.Error(t, err)
	// the lock is free again
	if err := locker.NodeLockMgr.LockNode(missing); err != nil {
		t.Fatal(err)
	}
	locker.NodeLockMgr.UnlockNode(missing)
}

func writeIndexFile(t *testing.T, n *Node, name, content string) string {
	t.Helper()
	p, err := n.IndexTempPath(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func readIndexFile(t *testing.T, n *Node, name string) string {
	t.Helper()
	b, err := os.ReadFile(n.IndexPath() + "/" + name + ".idx")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// indexDirEntries lists the names of the files in the index directory.
func indexDirEntries(t *testing.T, n *Node) []string {
	t.Helper()
	des, err := os.ReadDir(n.IndexPath())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

func TestInstallIndex(t *testing.T) {
	id := "a1b2c3d4-0000-4000-8000-0000install"
	s, n := useMemStore(t, id)

	tmp := writeIndexFile(t, n, "chunks", "first")
	first := &IdxInfo{Type: "chunks", TotalUnits: 1, Sha256: "s1", Uploaded: true}
	if err := n.InstallIndex("chunks", tmp, first); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "first", readIndexFile(t, n, "chunks"))
	assert.Equal(t, []string{"chunks.idx"}, indexDirEntries(t, n))
	stored, _ := s.Load(id)
	assert.Equal(t, "s1", stored.Indexes["chunks"].Sha256)

	// the save fails: neither the file nor the entry change, the temp file is gone
	s.failUpsert = errors.New("db down")
	tmp = writeIndexFile(t, n, "chunks", "second")
	err := n.InstallIndex("chunks", tmp, &IdxInfo{Type: "chunks", TotalUnits: 2, Sha256: "s2", Uploaded: true})
	assert.EqualError(t, err, "(node.dbUpsert) db down")
	assert.Equal(t, "first", readIndexFile(t, n, "chunks"))
	assert.Equal(t, []string{"chunks.idx"}, indexDirEntries(t, n))
	assert.Same(t, first, n.Indexes["chunks"])
	stored, _ = s.Load(id)
	assert.Equal(t, "s1", stored.Indexes["chunks"].Sha256)

	// a new index whose save fails leaves no entry and no file
	tmp = writeIndexFile(t, n, "other", "x")
	assert.Error(t, n.InstallIndex("other", tmp, &IdxInfo{Type: "other", TotalUnits: 1}))
	assert.NotContains(t, n.Indexes, "other")
	assert.Equal(t, []string{"chunks.idx"}, indexDirEntries(t, n))
	s.failUpsert = nil

	// the rename fails after the save: the previous entry is saved again
	err = n.InstallIndex("chunks", n.IndexPath()+"/gone.tmp", &IdxInfo{Type: "chunks", TotalUnits: 3, Sha256: "s3", Uploaded: true})
	assert.Error(t, err)
	assert.Equal(t, "first", readIndexFile(t, n, "chunks"))
	stored, _ = s.Load(id)
	assert.Equal(t, "s1", stored.Indexes["chunks"].Sha256)

	// replacing works
	tmp = writeIndexFile(t, n, "chunks", "fourth")
	if err := n.InstallIndex("chunks", tmp, &IdxInfo{Type: "chunks", TotalUnits: 4, Sha256: "s4", Uploaded: true}); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "fourth", readIndexFile(t, n, "chunks"))
	assert.Equal(t, []string{"chunks.idx"}, indexDirEntries(t, n))
	stored, _ = s.Load(id)
	assert.Equal(t, "s4", stored.Indexes["chunks"].Sha256)
}

func TestCheckSubsetIndex(t *testing.T) {
	n := &Node{Id: "nid", Indexes: Indexes{
		"line":   &IdxInfo{Type: "line"},
		"chunks": &IdxInfo{Type: "chunks", Uploaded: true},
		"built":  &IdxInfo{Type: "subset"},
	}}
	for _, c := range []struct {
		parent, name string
		admin        bool
		msg          string
	}{
		{"", "x", false, "Index type subset requires parent_index param."},
		{"record", "x", false, "Node nid does not have index of type record."},
		{"line", "", false, "Index type subset requires index_name param."},
		{"line", "line", false, "line is a reserved index name and cannot be used to create a custom subset index."},
		{"line", "bai", false, "bai is a reserved index name and cannot be used to create a custom subset index."},
		{"line", "subset", false, "subset is a reserved index name"},
		{"line", "column2", false, "column2 is a reserved index name"},
		{"line", "../x", false, `invalid index name "../x", it must match ^[A-Za-z0-9_.-]{1,64}$ and must not be . or ..`},
		{"line", "chunks", false, "chunks is an uploaded index and can only be replaced by an admin, the node owner or a delegate with write access to the node."},
		{"line", "chunks", true, ""},
		{"line", "built", false, ""},
		{"chunks", "new.v1", false, ""},
	} {
		err := CheckSubsetIndex(n, &SubsetIndexParams{ParentIndex: c.parent, IndexName: c.name, Admin: c.admin})
		if c.msg == "" {
			assert.NoError(t, err, "%s/%s", c.parent, c.name)
			continue
		}
		if assert.Error(t, err, "%s/%s", c.parent, c.name) {
			assert.Equal(t, c.msg, err.Error())
			assert.Equal(t, c.name == "chunks", errors.Is(err, ErrSubsetOverUploaded), c.name)
		}
	}
}

// A subset index may replace an uploaded index only if MayReplace allows it
// for the node as it is now, not as it was when the request started.
func TestCheckSubsetIndexMayReplaceUsesCurrentNode(t *testing.T) {
	n := &Node{}
	n.Indexes = map[string]*IdxInfo{"line": {}, "chunks": {Uploaded: true}}
	n.Acl.Owner = "owner-1"
	p := &SubsetIndexParams{ParentIndex: "line", IndexName: "chunks",
		MayReplace: func(n *Node) bool { return n.Acl.Owner == "owner-1" }}
	if err := CheckSubsetIndex(n, p); err != nil {
		t.Fatalf("owner refused: %v", err)
	}
	n.Acl.Owner = "owner-2"
	if err := CheckSubsetIndex(n, p); !errors.Is(err, ErrSubsetOverUploaded) {
		t.Fatalf("after the owner changed: got %v, want ErrSubsetOverUploaded", err)
	}
}
