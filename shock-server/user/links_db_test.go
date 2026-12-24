package user

import (
	"sync"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func newLogin(t *testing.T, realm string) *User {
	u := &User{Username: uuid.NewString()[:8] + realm}
	assert.NoError(t, u.SetMongoInfo())
	return u
}

// login returns what a login as u gives after the credential was checked.
func login(t *testing.T, u *User) *User {
	l := &User{Username: u.Username}
	assert.NoError(t, l.SetMongoInfo())
	assert.NoError(t, l.ResolveLinks())
	return l
}

func TestLinks(t *testing.T) {
	needDB(t)
	a, g, b := newLogin(t, "@bvbrc"), newLogin(t, "@google"), newLogin(t, "@bvbrc")

	assert.Equal(t, a.Uuid, login(t, a).Uuid)
	assert.Empty(t, login(t, a).Others)

	assert.NoError(t, Link(a, g))
	assert.NoError(t, Link(a, g), "again")
	for _, u := range []*User{a, g} {
		l := login(t, u)
		assert.Equal(t, a.Uuid, l.Uuid)
		assert.Equal(t, a.Username, l.Username)
		assert.ElementsMatch(t, []string{a.Uuid, g.Uuid}, l.Uuids())
		assert.True(t, l.Is(a.Uuid) && l.Is(g.Uuid))
		assert.False(t, l.Is(b.Uuid) || l.Is("public") || l.Is(""))
	}

	// no chains, no second main account, no self link
	for _, p := range [][2]*User{{b, g}, {g, b}, {b, a}, {a, a}, {g, a}} {
		assert.ErrorIs(t, Link(p[0], p[1]), ErrLinkRefused)
	}
	assert.Empty(t, login(t, b).Others)

	// admin rights belong to the exact login
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("Users").UpdateOne(ctx, db.M{"uuid": a.Uuid}, db.M{"$set": db.M{"shock_admin": true}})
	assert.NoError(t, err)
	assert.True(t, login(t, a).Admin)
	assert.False(t, login(t, g).Admin)

	// a link of a delegate is ignored and cannot be made
	old := conf.Delegates
	t.Cleanup(func() { conf.Delegates = old })
	conf.Delegates = []string{a.Username}
	assert.Equal(t, g.Uuid, login(t, g).Uuid)
	assert.Empty(t, login(t, g).Others)
	assert.ErrorIs(t, Link(a, b), ErrLinkRefused)
	conf.Delegates = []string{g.Username}
	assert.Equal(t, g.Uuid, login(t, g).Uuid)
	assert.Empty(t, login(t, a).Others)
	conf.Delegates = old

	// only the account itself (or an admin: "") removes a link
	assert.True(t, db.IsNotFound(Unlink(g.Username, b.Uuid)))
	assert.True(t, db.IsNotFound(Unlink(a.Username, "")))
	assert.NoError(t, Unlink(g.Username, a.Uuid))
	assert.Equal(t, g.Uuid, login(t, g).Uuid)
	assert.Empty(t, login(t, a).Others)
	assert.True(t, db.IsNotFound(Unlink(g.Username, "")))
}

// TestLinkConcurrent: opposite links made at the same time give one link.
func TestLinkConcurrent(t *testing.T) {
	needDB(t)
	for i := 0; i < 10; i++ {
		a, b := newLogin(t, "@bvbrc"), newLogin(t, "@google")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, p := range [][2]*User{{a, b}, {b, a}} {
			wg.Add(1)
			go func() { defer wg.Done(); errs[j] = Link(p[0], p[1]) }()
		}
		wg.Wait()
		assert.True(t, (errs[0] == nil) != (errs[1] == nil), "%v", errs)
	}
}

func TestLinkLimit(t *testing.T) {
	needDB(t)
	a := newLogin(t, "@bvbrc")
	for i := 0; i < maxLinks; i++ {
		assert.NoError(t, Link(a, newLogin(t, "@google")))
	}
	assert.ErrorIs(t, Link(a, newLogin(t, "@google")), ErrLinkRefused)
}
