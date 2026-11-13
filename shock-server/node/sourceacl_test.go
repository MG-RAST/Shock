package node

import (
	"testing"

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
