// Package apikey implements personal API keys: secrets with which a user's
// own programs log in as that user without a browser or a token that ends
// soon ([Auth] api_keys).
//
// A key belongs to the login it was made with. It gives that login's rights,
// those of the accounts linked to it included, but never admin rights, and
// with read_only only GET and HEAD requests. Only the sha256 of the
// secret is stored; the secret is shown once, when the key is made.
//
// The login cache is that of one server process, as with account links: a
// server sharing the database learns that a key was revoked when its cached
// login ends.
package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	// SecretPrefix marks an API key, so a wrong or revoked one is refused
	// without being passed to other auth methods.
	SecretPrefix = "shockkey_"
	// MaxDays is the longest validity of a key, and the default.
	MaxDays = 365
	// maxKeys is how many valid keys a login can have.
	maxKeys = 20
	// maxName is the longest name of a key, in bytes.
	maxName = 64
	// keepExpired is how long an expired key is still listed.
	keepExpired = 30 * 24 * time.Hour
	// useInterval is how exact the last use of a key is recorded.
	useInterval = time.Minute
	// useTimeout limits how long recording it can hold up a request.
	useTimeout = 3 * time.Second
)

var (
	// ErrNotKey means the header does not carry an API key.
	ErrNotKey = errors.New("(apikey) not an API key")
	// ErrRefused is wrapped by the errors of Create that the user caused.
	ErrRefused = errors.New("no API key was made")
)

// Key is a key as stored and listed.
type Key struct {
	Hash        string     `bson:"_id" json:"-"` // sha256 hex of the secret
	Id          string     `bson:"id" json:"id"` // first digits of the hash
	Name        string     `bson:"name" json:"name"`
	LoginUuid   string     `bson:"login_uuid" json:"-"`
	Login       string     `bson:"login" json:"login"` // username
	ReadOnly    bool       `bson:"read_only" json:"read_only"`
	Created     time.Time  `bson:"created" json:"created"`
	Expires     time.Time  `bson:"expires" json:"expires"`
	LastUsed    *time.Time `bson:"last_used,omitempty" json:"last_used"` // null: never
	LastAddress string     `bson:"last_address,omitempty" json:"last_address"`
}

func collection() *mongo.Collection { return db.Collection("APIKeys") }

// Initialize creates the indexes. Requires db.Initialize.
func Initialize() error {
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := collection().Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "login_uuid", Value: 1}}},
		{Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(int32(keepExpired / time.Second))},
	})
	return err
}

// createMu makes counting a login's keys and adding one a single step.
var createMu sync.Mutex

// Create makes a key for the login u used and returns it with its secret.
func Create(u *user.User, name string, days int, readOnly bool) (*Key, string, error) {
	refuse := func(reason string) (*Key, string, error) {
		return nil, "", fmt.Errorf("%w: %s", ErrRefused, reason)
	}
	login, err := user.FindByUuid(u.LoginUuid())
	if err != nil {
		return nil, "", err
	}
	if u.ServiceKey != "" || u.APIKey != "" || conf.IsDelegate(login.Username) {
		return refuse("only a person's own login can have one")
	}
	if name == "" || len(name) > maxName || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return refuse(fmt.Sprintf("it needs a name of at most %d printable characters", maxName))
	}
	if days < 1 || days > MaxDays {
		return refuse(fmt.Sprintf("it can be valid for 1 to %d days", MaxDays))
	}

	createMu.Lock()
	defer createMu.Unlock()
	ctx, cancel := db.Ctx()
	defer cancel()
	now := time.Now().UTC().Truncate(time.Millisecond) // as MongoDB stores it
	n, err := collection().CountDocuments(ctx, db.M{"login_uuid": login.Uuid, "expires": db.M{"$gt": now}})
	if err != nil {
		return nil, "", err
	}
	if n >= maxKeys {
		return refuse(fmt.Sprintf("%s has %d keys, the most allowed", login.Username, n))
	}
	b := make([]byte, 32)
	rand.Read(b) // never fails
	secret := SecretPrefix + hex.EncodeToString(b)
	h := hash(secret)
	k := &Key{Hash: h, Id: h[:12], Name: name, LoginUuid: login.Uuid, Login: login.Username,
		ReadOnly: readOnly, Created: now, Expires: now.AddDate(0, 0, days)}
	if _, err := collection().InsertOne(ctx, k); err != nil {
		return nil, "", err
	}
	return k, secret, nil
}

func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// List returns the keys of the logins, also those that expired a short time
// ago, by login and name.
func List(loginUuids []string) ([]Key, error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	cur, err := collection().Find(ctx, db.M{"login_uuid": db.M{"$in": loginUuids}},
		options.Find().SetSort(bson.D{{Key: "login", Value: 1}, {Key: "name", Value: 1}, {Key: "id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	l := []Key{}
	err = cur.All(ctx, &l)
	return l, err
}

// Delete revokes the key id and returns it. Unless loginUuids is nil (an
// admin), it must belong to one of them. It returns db.ErrNotFound when there
// is no such key. The caller drops the cached login (auth.ForgetKey).
func Delete(id string, loginUuids []string) (*Key, error) {
	q := db.M{"id": id}
	if loginUuids != nil {
		q["login_uuid"] = db.M{"$in": loginUuids}
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	k := &Key{}
	if err := collection().FindOneAndDelete(ctx, q).Decode(k); err != nil {
		return nil, db.NotFound(err)
	}
	usedMu.Lock()
	delete(used, k.Hash)
	usedMu.Unlock()
	return k, nil
}

// find returns the key with this hash if it is valid, else db.ErrNotFound.
func find(hash string) (*Key, error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	k := &Key{}
	if err := collection().FindOne(ctx, db.M{"_id": hash}).Decode(k); err != nil {
		return nil, db.NotFound(err)
	}
	if !conf.AUTH_API_KEYS || !time.Now().Before(k.Expires) || conf.IsDelegate(k.Login) {
		return nil, db.ErrNotFound
	}
	return k, nil
}

// Valid reports whether the key with this hash is still accepted.
func Valid(hash string) (bool, error) {
	_, err := find(hash)
	if db.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// IsKey reports whether header carries an API key, valid or not.
func IsKey(header string) bool {
	_, secret, _ := strings.Cut(header, " ")
	return strings.HasPrefix(strings.TrimSpace(secret), SecretPrefix)
}

// Auth returns the user of the key in header and when the key ends. Errors:
// ErrNotKey when the header carries no key, e.ErrCredentialsRejected for an
// unknown or expired one, e.ErrAuthUnavailable when MongoDB fails.
func Auth(header string) (*user.User, time.Time, error) {
	if !IsKey(header) {
		return nil, time.Time{}, ErrNotKey
	}
	scheme, secret, _ := strings.Cut(header, " ")
	secret = strings.TrimSpace(secret)
	if s := strings.ToLower(scheme); s != "bearer" && s != "oauth" {
		return nil, time.Time{}, e.ErrCredentialsRejected
	}
	fail := func(err error) (*user.User, time.Time, error) {
		if db.IsNotFound(err) {
			return nil, time.Time{}, e.ErrCredentialsRejected
		}
		return nil, time.Time{}, fmt.Errorf("(apikey) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
	}
	k, err := find(hash(secret))
	if err != nil {
		return fail(err)
	}
	u, err := user.FindByUuid(k.LoginUuid)
	if err != nil {
		return fail(err)
	}
	u.Admin, u.APIKey, u.ReadOnly = false, k.Hash, k.ReadOnly
	return u, k.Expires, nil
}

var (
	usedMu sync.Mutex
	used   = map[string]time.Time{} // when the last use of a key was saved
)

// Used records a request made with the key.
func Used(hash string, addr netip.Addr) {
	now := time.Now().UTC()
	usedMu.Lock()
	if now.Sub(used[hash]) < useInterval {
		usedMu.Unlock()
		return
	}
	used[hash] = now
	usedMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), useTimeout)
	defer cancel()
	// no upsert: the key may have been revoked meanwhile
	if _, err := collection().UpdateOne(ctx, db.M{"_id": hash}, db.M{"$set": db.M{"last_used": now, "last_address": addr.String()}}); err != nil {
		logger.Error("api key: last use not saved: " + err.Error())
	}
}
