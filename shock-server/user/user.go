package user

import (
	"fmt"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Array of User
type Users []User

// User struct
type User struct {
	Uuid     string `bson:"uuid" json:"uuid"`
	Username string `bson:"username" json:"username"`
	Fullname string `bson:"fullname" json:"fullname"`
	Email    string `bson:"email" json:"email"`
	Password string `bson:"password" json:"-"`
	Admin    bool   `bson:"shock_admin" json:"shock_admin"`

	// LinkedTo is the uuid of the main account this login is linked to.
	LinkedTo string `bson:"linked_to,omitempty" json:"-"`
	// Others are the uuids of the other logins of the same person; set by
	// ResolveLinks, never stored.
	Others []string `bson:"-" json:"-"`
	// login is the login used, if ResolveLinks turned it into another account.
	login *User
	// ServiceKey is the hash of the service key used to log in, else "".
	ServiceKey string `bson:"-" json:"-"`
	// APIKey is the hash of the personal API key used to log in, else "".
	APIKey string `bson:"-" json:"-"`
	// ReadOnly: that key may not be used to change anything.
	ReadOnly bool `bson:"-" json:"-"`
}

// Initialize creates a copy of the mongodb connection and then uses that connection to
// create the Users collection in mongodb. Then, it ensures that there is a unique index
// on the uuid key and the username key in this collection, creating the indexes if necessary.
func Initialize() (err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	// one options value per index: the driver records the generated index name in it
	if _, err = c.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "uuid", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "username", Value: 1}}, Options: options.Index().SetUnique(true)},
	}); err != nil {
		return err
	}

	if conf.AUTH_ACCOUNT_LINKS {
		if _, err = c.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys: bson.D{{Key: "linked_to", Value: 1}}, Options: options.Index().SetSparse(true)}); err != nil {
			return err
		}
	}

	// Setting admin users based on config file.  First, set all users to Admin = false
	if _, err = c.UpdateMany(ctx, db.M{}, db.M{"$set": db.M{"shock_admin": false}}); err != nil {
		return err
	}

	// process list of amin users from config, create those that are missing
	for _, v := range conf.AdminUsers {
		info, err := c.UpdateMany(ctx, db.M{"username": v}, db.M{"$set": db.M{"shock_admin": true}})
		if err != nil {
			return err
		}
		if info.MatchedCount == 0 {
			if _, err := New(v, "", true); err != nil {
				return err
			}
		}
	}
	return
}

func New(username string, password string, isAdmin bool) (u *User, err error) {
	u = &User{Uuid: uuid.NewString(), Username: username, Password: password, Admin: isAdmin}
	err = u.Save()
	if err != nil {
		u = nil
	}
	return
}

func FindByUuid(uuid string) (u *User, err error) {
	// Use mock if provided
	if MockFindByUuid != nil {
		return MockFindByUuid(uuid)
	}

	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	u = &User{Uuid: uuid}
	if err = c.FindOne(ctx, db.M{"uuid": u.Uuid}).Decode(u); err != nil {
		return nil, db.NotFound(err)
	}
	return
}

// FindByUsernamePassword returns the user with this username and password. An
// empty password never matches (users created by token login or by a delegate
// have none) and yields db.ErrNotFound.
func FindByUsernamePassword(username string, password string) (u *User, err error) {
	if password == "" {
		return nil, db.ErrNotFound
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	u = &User{}
	err = db.NotFound(c.FindOne(ctx, db.M{"username": username, "password": password}).Decode(u))
	if err != nil {
		if conf.DEBUG_AUTH {
			err = fmt.Errorf("(FindByUsernamePassword) (username: %s) c.Find returned: %w", username, err)
		}
		return
	}
	return
}

func AdminGet(u *Users) (err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	cur, err := c.Find(ctx, db.M{})
	if err != nil {
		return err
	}
	err = cur.All(ctx, u)
	return
}

// LookupUuid returns the uuid of an existing user. Unlike SetMongoInfo it never
// creates a user: it returns db.ErrNotFound when the username is unknown.
func LookupUuid(username string) (uuid string, err error) {
	uuid, _, err = dbGetInfo(username)
	return
}

// SetMongoInfo loads the uuid and admin flag of u.Username, creating the user
// record when the username is unknown. Use LookupUuid where a user must not be
// created. When a concurrent request creates the same username first, the
// record it created is used.
func (u *User) SetMongoInfo() (err error) {
	// Use mock if provided
	if MockSetMongoInfo != nil {
		return MockSetMongoInfo(u)
	}

	if uu, admin, err := dbGetInfo(u.Username); err == nil {
		u.Uuid = uu
		u.Admin = admin
		return nil
	} else {
		// this is a new user
		u.Uuid = uuid.NewString()
		// check if user is on admin list, if so set as true
		for _, v := range conf.AdminUsers {
			if v == u.Username {
				u.Admin = true
				break
			}
		}
		if err := u.Save(); err != nil {
			if !mongo.IsDuplicateKeyError(err) {
				return err
			}
			uu, admin, gerr := dbGetInfo(u.Username)
			if gerr != nil {
				return err
			}
			u.Uuid = uu
			u.Admin = admin
		}
	}
	return nil
}

func dbGetInfo(username string) (uuid string, admin bool, err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	u := User{}
	if err = db.NotFound(c.FindOne(ctx, db.M{"username": username}).Decode(&u)); err != nil {
		return "", false, err
	}
	return u.Uuid, u.Admin, nil
}

func (u *User) Save() (err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	c := db.Collection("Users")
	_, err = c.ReplaceOne(ctx, db.M{"uuid": u.Uuid}, u, options.Replace().SetUpsert(true))
	return
}
