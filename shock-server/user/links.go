package user

import (
	"errors"
	"fmt"
	"sync"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A person may log in in several ways, e.g. with BV-BRC and with Google. Each
// login has its own user record. Linking marks one of them as a login of
// another, the main account (linked_to = its uuid); there are no chains. After
// a login through any of them the user is the main account and also has the
// rights of the others (User.Others). Nodes and their ACLs are not changed, so
// unlinking separates the accounts again: each keeps what names it.
//
// The checks and the login cache are those of one server process, as Shock's
// locks are: servers sharing a database do not see each other's changes at once.

// maxLinks is how many logins can be linked to one account.
const maxLinks = 10

// ErrLinkRefused is wrapped by the errors of Link that the user caused.
var ErrLinkRefused = errors.New("accounts cannot be linked")

// linkMu makes the checks and the update of Link one step.
var linkMu sync.Mutex

// Is reports whether uuid is one of u's logins.
func (u *User) Is(uuid string) bool {
	if uuid == u.Uuid {
		return true
	}
	for _, o := range u.Others {
		if o == uuid {
			return true
		}
	}
	return false
}

// Uuids returns the uuids of all of u's logins.
func (u *User) Uuids() []string {
	return append([]string{u.Uuid}, u.Others...)
}

// LoginUuid returns the uuid of the login used, which is not u.Uuid if it is
// linked to that account. FindByUuid and ResolveLinks give u again from it.
func (u *User) LoginUuid() string {
	if u.login != nil {
		return u.login.Uuid
	}
	return u.Uuid
}

// LogName names u in the log, with the login used if it is a linked one.
func (u *User) LogName() string {
	s := u.Username + " (" + u.Uuid + ")"
	if u.login != nil {
		s += " logged in as " + u.login.Username + " (" + u.login.Uuid + ")"
	}
	return s
}

// LinkedLogins returns the user records linked to the main account uuid.
func LinkedLogins(uuid string) (l Users, err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	cur, err := db.Collection("Users").Find(ctx, db.M{"linked_to": uuid}, options.Find().SetSort(db.M{"username": 1}))
	if err != nil {
		return nil, err
	}
	err = cur.All(ctx, &l)
	return
}

// ResolveLinks turns u, a login just checked, into its main account and sets
// Others. Admin stays that of the login used: an admin's rights are not
// available through a linked login. Links of a delegate are ignored, since a
// delegate is recognised by its username.
func (u *User) ResolveLinks() error {
	login, err := FindByUuid(u.Uuid)
	if err != nil {
		return err
	}
	main := login
	if login.LinkedTo != "" {
		if main, err = FindByUuid(login.LinkedTo); db.IsNotFound(err) {
			return nil
		} else if err != nil {
			return err
		}
	}
	linked, err := LinkedLogins(main.Uuid)
	if err != nil {
		return err
	}
	if len(linked) == 0 || conf.IsDelegate(main.Username) {
		return nil
	}
	others := make([]string, 0, len(linked))
	for _, l := range linked {
		if conf.IsDelegate(l.Username) {
			if l.Uuid == u.Uuid {
				return nil
			}
			continue
		}
		others = append(others, l.Uuid)
	}
	if login.Uuid != main.Uuid {
		u.login = login
	}
	u.Uuid, u.Username, u.Fullname, u.Email = main.Uuid, main.Username, main.Fullname, main.Email
	u.Others = others
	return nil
}

// Link makes login another login of the account main. The caller has checked
// a credential of each. Linking the same two again changes nothing. A login
// without a user record gets one, but only if it can be linked.
func Link(main, login *User) error {
	linkMu.Lock()
	defer linkMu.Unlock()
	refuse := func(reason string) error { return fmt.Errorf("%w: %s", ErrLinkRefused, reason) }
	if main.Username == login.Username {
		return refuse("both credentials are of " + main.Username)
	}
	for _, u := range []*User{main, login} {
		if conf.IsDelegate(u.Username) {
			return refuse(u.Username + " is a delegate")
		}
	}
	m, err := FindByUuid(main.Uuid)
	if err != nil {
		return err
	}
	l := &User{}
	if id, err := LookupUuid(login.Username); err == nil {
		if l, err = FindByUuid(id); err != nil {
			return err
		}
	} else if !db.IsNotFound(err) {
		return err
	}
	if m.LinkedTo != "" {
		return refuse(m.Username + " is itself linked to another account; log in with that one")
	}
	if l.LinkedTo == m.Uuid {
		return nil
	}
	if l.LinkedTo != "" {
		return refuse(l.Username + " is already linked to another account")
	}
	if l.Uuid != "" {
		if sub, err := LinkedLogins(l.Uuid); err != nil {
			return err
		} else if len(sub) > 0 {
			return refuse(l.Username + " has linked logins of its own; remove them first")
		}
	}
	if have, err := LinkedLogins(m.Uuid); err != nil {
		return err
	} else if len(have) >= maxLinks {
		return refuse(fmt.Sprintf("%s has %d linked logins, the most allowed", m.Username, len(have)))
	}
	if l.Uuid == "" {
		l = &User{Username: login.Username, Fullname: login.Fullname}
		if err := l.SetMongoInfo(); err != nil {
			return err
		}
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = db.Collection("Users").UpdateOne(ctx, db.M{"uuid": l.Uuid}, db.M{"$set": db.M{"linked_to": m.Uuid}})
	return err
}

// Unlink removes the link of the login username. Unless mainUuid is "" (an
// admin), it must be linked to that account. It returns db.ErrNotFound when
// there is no such link.
func Unlink(username, mainUuid string) error {
	linkMu.Lock()
	defer linkMu.Unlock()
	q := db.M{"username": username, "linked_to": db.M{"$exists": true}}
	if mainUuid != "" {
		q["linked_to"] = mainUuid
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := db.Collection("Users").UpdateOne(ctx, q, db.M{"$unset": db.M{"linked_to": ""}})
	if err == nil && res.MatchedCount == 0 {
		err = db.ErrNotFound
	}
	return err
}
