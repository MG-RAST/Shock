package node

import (
	"errors"
	"os"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// md5Store answers the checksum-md5 lookup of CreateNodeUploadFor with every
// basic node of that md5, ignoring the ACL part of the query (so the test
// also covers the check of each match), and records the query.
type md5Store struct {
	*memStore
	queries []db.M
}

func (s *md5Store) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
	md5, _ := q["file.checksum.md5"].(string)
	*results = Nodes{}
	for _, n := range s.nodes {
		if md5 != "" && n.File.Checksum["md5"] == md5 && n.Type == "basic" {
			*results = append(*results, copyNode(n))
		}
	}
	return len(*results), nil
}

func useMD5Store(t *testing.T) *md5Store {
	t.Helper()
	useLogger()
	s := &md5Store{memStore: &memStore{nodes: map[string]*Node{}}}
	prev := store
	store = s
	t.Cleanup(func() { store = prev })
	return s
}

// addSource stores a basic node owned by owner, readable by readers (which
// may include "public"), optionally with a data file and md5.
func (s *md5Store) addSource(t *testing.T, owner string, readers []string, md5 string) *Node {
	t.Helper()
	n := New("")
	n.Type = "basic"
	n.Acl.SetOwner(owner)
	for _, r := range readers {
		n.Acl.Set(r, acl.Rights{"read": true})
	}
	mustOK(t, n.Mkdir())
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	if md5 != "" {
		n.File.Checksum["md5"] = md5
		n.File.Size = 4
		mustOK(t, os.WriteFile(n.ownDataPath(), []byte("data"), 0o600))
	}
	mustOK(t, s.Upsert(n))
	return n
}

func createFor(t *testing.T, u *user.User, params map[string]string) (*Node, error) {
	t.Helper()
	n, err := CreateNodeUploadFor(u, nil, params, nil)
	if n != nil {
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
	}
	return n, err
}

// copy_data and parent_node sources the user may not read give an error
// wrapping ErrSourceUnauthorized (401 in the controller, was 400).
func TestCreateCopySourceUnauthorized(t *testing.T) {
	s := useMD5Store(t)
	me := &user.User{Uuid: "me"}
	private := s.addSource(t, "other", []string{"other"}, "")
	// owner "public" alone is not public read: CanRead decides
	publicOwned := s.addSource(t, "public", nil, "")

	for _, key := range []string{"copy_data", "parent_node"} {
		for _, src := range []*Node{private, publicOwned} {
			_, err := createFor(t, me, map[string]string{key: src.Id})
			assert.True(t, errors.Is(err, ErrSourceUnauthorized), "%s=%s: %v", key, src.Acl.Owner, err)
		}
	}
}

// A source with public read rights, owned by someone else, may be copied.
func TestCreateCopySourcePublicRead(t *testing.T) {
	s := useMD5Store(t)
	src := s.addSource(t, "other", []string{"other", "public"}, "")
	n, err := createFor(t, &user.User{Uuid: "me"}, map[string]string{"copy_data": src.Id})
	mustOK(t, err)
	assert.Equal(t, "copy", n.Type)
}

// The checksum-md5 dedup only uses nodes the user can read: an unreadable
// match is skipped without an error (which would reveal that it exists), a
// readable one is copied.
func TestCreateMD5DedupOnlyReadable(t *testing.T) {
	s := useMD5Store(t)
	me := &user.User{Uuid: "me"}
	s.addSource(t, "other", []string{"other"}, "0123456789abcdef0123456789abcdef")

	n, err := createFor(t, me, map[string]string{"checksum-md5": "0123456789abcdef0123456789abcdef"})
	mustOK(t, err)
	assert.Equal(t, "basic", n.Type, "not a copy of the unreadable node")
	assert.Equal(t, "", n.File.Path)
	if assert.NotEmpty(t, s.queries) {
		assert.Contains(t, s.queries[0], "$or", "the query is restricted to readable nodes")
	}

	readable := s.addSource(t, "other", []string{"other", "me"}, "0123456789abcdef0123456789abcdef")
	n, err = createFor(t, me, map[string]string{"checksum-md5": "0123456789abcdef0123456789abcdef"})
	mustOK(t, err)
	assert.Equal(t, "copy", n.Type)
	assert.Equal(t, readable.ownDataPath(), n.File.Path)

	// admins read everything, without the ACL restriction
	s.queries = nil
	_, err = createFor(t, &user.User{Uuid: "admin", Admin: true}, map[string]string{"checksum-md5": "0123456789abcdef0123456789abcdef"})
	mustOK(t, err)
	if assert.NotEmpty(t, s.queries) {
		assert.NotContains(t, s.queries[0], "$or")
	}
}
