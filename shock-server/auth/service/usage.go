package service

import (
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// maxAddresses is how many addresses are kept per key; the one used least
// recently is dropped first.
const maxAddresses = 100

// usageCollection keeps the uses across restarts.
const usageCollection = "ServiceKeyUsage"

// Address is a client address a key was used from.
type Address struct {
	Address  string    `bson:"address" json:"address"`
	LastUsed time.Time `bson:"last_used" json:"last_used"`
}

// usage is the record of one key.
type usage struct {
	Hash      string    `bson:"_id"`
	Addresses []Address `bson:"addresses"`
	dirty     bool
}

var (
	usageMu sync.Mutex
	uses    = map[string]*usage{}
)

// Used records a request made with the key hash from addr. It returns
// e.ErrCredentialsRejected if the key is no longer in force or not accepted
// from there.
func Used(hash string, addr netip.Addr) error {
	k, ok := inForce()[hash]
	if !ok {
		return e.ErrCredentialsRejected
	}
	if k.from != nil && !contains(k.from, addr) {
		logger.Errorf("service key %s %s refused: not accepted from address %s", k.name, k.id(), addr)
		return e.ErrCredentialsRejected
	}
	now, a := time.Now().UTC(), addr.String()

	usageMu.Lock()
	defer usageMu.Unlock()
	u := uses[hash]
	if u == nil {
		u = &usage{Hash: hash}
		uses[hash] = u
	}
	u.dirty = true
	oldest := 0
	for i := range u.Addresses {
		if u.Addresses[i].Address == a {
			u.Addresses[i].LastUsed = now
			return nil
		}
		if u.Addresses[i].LastUsed.Before(u.Addresses[oldest].LastUsed) {
			oldest = i
		}
	}
	logger.Infof("service key %s %s used from a new address: %s", k.name, k.id(), a)
	if len(u.Addresses) >= maxAddresses {
		u.Addresses[oldest] = Address{a, now}
	} else {
		u.Addresses = append(u.Addresses, Address{a, now})
	}
	return nil
}

// KeyInfo describes a key in force.
type KeyInfo struct {
	Name      string     `json:"name"`
	Key       string     `json:"key"` // first digits of the hash
	From      []string   `json:"from"`
	LastUsed  *time.Time `json:"last_used"` // null: never
	Addresses []Address  `json:"addresses"` // latest first
}

// Keys lists the keys in force and their uses, by name.
func Keys() []KeyInfo {
	usageMu.Lock()
	defer usageMu.Unlock()
	l := []KeyInfo{}
	for hash, k := range inForce() {
		i := KeyInfo{Name: k.name, Key: k.id(), From: []string{}, Addresses: []Address{}}
		for _, p := range k.from {
			i.From = append(i.From, p.String())
		}
		if u := uses[hash]; u != nil && len(u.Addresses) > 0 {
			i.Addresses = append(i.Addresses, u.Addresses...)
			sort.Slice(i.Addresses, func(a, b int) bool { return i.Addresses[a].LastUsed.After(i.Addresses[b].LastUsed) })
			i.LastUsed = &i.Addresses[0].LastUsed
		}
		l = append(l, i)
	}
	sort.Slice(l, func(a, b int) bool {
		if l[a].Name != l[b].Name {
			return l[a].Name < l[b].Name
		}
		return l[a].Key < l[b].Key
	})
	return l
}

// LoadUsage reads the saved uses. They are information only, so an error is
// logged and the server starts without them.
func LoadUsage() {
	ctx, cancel := db.Ctx()
	defer cancel()
	var l []*usage
	cur, err := db.Collection(usageCollection).Find(ctx, db.M{})
	if err == nil {
		err = cur.All(ctx, &l)
	}
	if err != nil {
		logger.Error("service keys: reading their last use: " + err.Error())
		return
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	for _, u := range l {
		if uses[u.Hash] == nil {
			uses[u.Hash] = u
		}
	}
}

// SaveUsage saves the uses of the keys regularly. It never returns.
func SaveUsage() {
	for {
		time.Sleep(saveInterval)
		saveUsage()
	}
}

// saveUsage writes the uses that changed since the last call.
func saveUsage() {
	usageMu.Lock()
	var l []usage
	for _, u := range uses {
		if u.dirty {
			u.dirty = false
			l = append(l, usage{Hash: u.Hash, Addresses: append([]Address(nil), u.Addresses...)})
		}
	}
	usageMu.Unlock()
	for _, u := range l {
		ctx, cancel := db.Ctx()
		_, err := db.Collection(usageCollection).ReplaceOne(ctx, db.M{"_id": u.Hash}, u, options.Replace().SetUpsert(true))
		cancel()
		if err != nil {
			logger.Error("service keys: saving their last use: " + err.Error())
			usageMu.Lock()
			uses[u.Hash].dirty = true
			usageMu.Unlock()
		}
	}
}
