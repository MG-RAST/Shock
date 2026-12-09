package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

func TestCanRead(t *testing.T) {
	n := &Node{}
	n.Acl.SetOwner("owner")
	n.Acl.Set("owner", acl.Rights{"read": true, "write": true, "delete": true})
	n.Acl.Set("reader", acl.Rights{"read": true})
	n.Acl.Set("writer", acl.Rights{"write": true})

	assert.True(t, n.CanRead(&user.User{Uuid: "owner"}))
	assert.True(t, n.CanRead(&user.User{Uuid: "reader"}))
	assert.True(t, n.CanRead(&user.User{Uuid: "admin", Admin: true}))
	assert.False(t, n.CanRead(&user.User{Uuid: "writer"}))
	assert.False(t, n.CanRead(&user.User{Uuid: "other"}))
	assert.False(t, n.CanRead(&user.User{Uuid: "public"}))

	// owner listed but removed from the read ACL still reads, as for GET /node/{id}
	n.Acl.UnSet("owner", acl.Rights{"read": true})
	assert.True(t, n.CanRead(&user.User{Uuid: "owner"}))

	n.Acl.Set("public", acl.Rights{"read": true})
	assert.True(t, n.CanRead(&user.User{Uuid: "other"}))
	assert.True(t, n.CanRead(&user.User{Uuid: "public"}))
}

func TestVirtualSources(t *testing.T) {
	assert.Nil(t, VirtualSources(nil))
	assert.Nil(t, VirtualSources(map[string]string{"source": "a,b"}))
	assert.Nil(t, VirtualSources(map[string]string{"type": "basic", "source": "a,b"}))
	assert.Nil(t, VirtualSources(map[string]string{"type": "virtual"}))
	assert.Equal(t, []string{"a", "b"}, VirtualSources(map[string]string{"type": "virtual", "source": "a,b"}))
	assert.Equal(t, []string{""}, VirtualSources(map[string]string{"type": "virtual", "source": ""}))
}

func TestCheckSourcesReadableNoIds(t *testing.T) {
	// no ids: nothing to check and no database access
	assert.NoError(t, CheckSourcesReadable(&user.User{Uuid: "u"}, nil))
}

// idStore is a memStore whose Find answers {"id": {"$in": ids}} in ids order.
type idStore struct{ *memStore }

func (s idStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	in, ok := q["id"].(db.M)["$in"].([]string)
	if !ok {
		return 0, errors.New("not implemented")
	}
	for _, id := range in {
		if n, err := s.Load(id); err == nil {
			*results = append(*results, n)
		}
	}
	return len(*results), nil
}

func useIDStore(t *testing.T, nodes ...*Node) {
	t.Helper()
	useLogger()
	ms := &memStore{nodes: map[string]*Node{}}
	for _, n := range nodes {
		ms.nodes[n.Id] = n
	}
	prev := store
	store = idStore{ms}
	t.Cleanup(func() { store = prev })
}

func virtualOver(id string, parts ...string) *Node {
	n := New("")
	n.Id = id
	n.File.Virtual = true
	n.File.VirtualParts = parts
	return n
}

// Sources of virtual sources are checked as well, at any depth, and cycles end.
func TestCheckSourcesReadableNested(t *testing.T) {
	reader := &user.User{Uuid: "reader"}
	src := New("")
	src.Id = "src"
	src.Acl.SetOwner("owner")
	v1 := virtualOver("v1", "src")
	v1.Acl.Set("public", acl.Rights{"read": true})
	v2 := virtualOver("v2", "v1")
	v2.Acl.Set("public", acl.Rights{"read": true})
	loopA := virtualOver("loopA", "loopB")
	loopA.Acl.Set("public", acl.Rights{"read": true})
	loopB := virtualOver("loopB", "loopA", "v2")
	loopB.Acl.Set("public", acl.Rights{"read": true})
	useIDStore(t, src, v1, v2, loopA, loopB)

	for _, ids := range [][]string{{"src"}, {"v1"}, {"v2"}, {"loopA"}} {
		err := CheckSourcesReadable(reader, ids)
		assert.ErrorIs(t, err, ErrSourceUnauthorized, "%v", ids)
		assert.ErrorContains(t, err, "source node src", "%v", ids)
	}

	src.Acl.Set("reader", acl.Rights{"read": true})
	for _, ids := range [][]string{{"src"}, {"v1"}, {"v2"}, {"loopA"}, {"missing"}} {
		assert.NoError(t, CheckSourcesReadable(reader, ids), "%v", ids)
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("needs /proc/self/fd")
	}
	return len(fds)
}

// A virtual node whose later source cannot be opened closes the earlier ones.
func TestFileReaderClosesOnFailedSource(t *testing.T) {
	data := filepath.Join(t.TempDir(), "ok.data")
	if err := os.WriteFile(data, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ok := New("")
	ok.Id = "fr-ok"
	ok.File.Path = data
	gone := New("")
	gone.Id = "fr-gone"
	gone.File.Path = filepath.Join(t.TempDir(), "fr-unknown.data") // missing, and not restorable
	v := virtualOver("fr-v", "fr-ok", "fr-gone")
	useIDStore(t, ok, gone, v)

	before := openFDs(t)
	for i := 0; i < 5; i++ {
		_, err := v.FileReader()
		assert.Error(t, err)
	}
	assert.Equal(t, before, openFDs(t), "no file descriptors leaked")
}

func TestSetCreatorAcl(t *testing.T) {
	creator := &user.User{Uuid: "creator"}
	full := acl.Rights{"read": true, "write": true, "delete": true}

	// no owner: the creator owns the node with full rights
	n := New("")
	setCreatorAcl(n, creator, nil)
	assert.Equal(t, "creator", n.Acl.Owner)
	assert.Equal(t, full, n.Acl.Check("creator"))

	// delegate: owner gets full rights, the delegate read and write only
	n = New("")
	setCreatorAcl(n, creator, &user.User{Uuid: "owner"})
	assert.Equal(t, "owner", n.Acl.Owner)
	assert.Equal(t, full, n.Acl.Check("owner"))
	assert.Equal(t, acl.Rights{"read": true, "write": true, "delete": false}, n.Acl.Check("creator"))

	// a preserved ACL granting the delegate delete loses that right
	n = New("")
	n.Acl.Set("creator", full)
	n.Acl.Set("other", acl.Rights{"read": true})
	setCreatorAcl(n, creator, &user.User{Uuid: "owner"})
	assert.Equal(t, acl.Rights{"read": true, "write": true, "delete": false}, n.Acl.Check("creator"))
	assert.Equal(t, acl.Rights{"read": true, "write": false, "delete": false}, n.Acl.Check("other"))

	// delegate naming itself as owner: same as no owner
	n = New("")
	setCreatorAcl(n, creator, creator)
	assert.Equal(t, "creator", n.Acl.Owner)
	assert.Equal(t, full, n.Acl.Check("creator"))
}
