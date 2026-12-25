// Package preauth implements persistent storage and retrieval of preauth requests
package preauth

import (
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func collection() *mongo.Collection { return db.Collection("PreAuth") }

type PreAuthResponse struct {
	Url       string `json:"url"`
	ValidTill string `json:"validtill"`
	Format    string `json:"format"`
	Filename  string `json:"filename"`
	Files     int    `json:"files"`
	Size      int64  `json:"size"`
}

type PreAuth struct {
	Id        string            `bson:"id" json:"id"`
	Type      string            `bson:"type" json:"type"`
	Nodes     []string          `bson:"nodes" json:"nodes"`
	Options   map[string]string `bson:"options" json:"options"`
	ValidTill time.Time         `bson:"validtill" json:"validtill"`
	// Creator is the uuid of the user who created the preauth ("public" for
	// an anonymous one). Delivery grants only what the creator can still
	// read. Records written before this field existed have none.
	Creator string `bson:"creator,omitempty" json:"creator,omitempty"`
	// ServiceKey is the hash of the service key the creator used, if any. The
	// preauth ends with that key.
	ServiceKey string `bson:"service_key,omitempty" json:"-"`
	// APIKey is the same for a personal API key.
	APIKey string `bson:"api_key,omitempty" json:"-"`
}

// Initialize is an explicit init. Requires db.Initialize
// Indexes are applied to the collection at this time.
func Initialize() {
	ctx, cancel := db.Ctx()
	defer cancel()
	collection().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)})
}

// New preauth takes the id, type, node ids, a map of options and the uuid of
// the creating user ("public" for an anonymous user) and, if they used one,
// the hash of their service key or personal API key
func New(id string, t string, nids []string, opts map[string]string, creator, serviceKey, apiKey string) (p *PreAuth, err error) {
	p = &PreAuth{Id: id, Type: t, Nodes: nids, Options: opts, ValidTill: time.Now().AddDate(0, 1, 0), Creator: creator, ServiceKey: serviceKey, APIKey: apiKey}
	ctx, cancel := db.Ctx()
	defer cancel()
	if _, err = collection().ReplaceOne(ctx, db.M{"id": p.Id}, p, options.Replace().SetUpsert(true)); err != nil {
		return nil, err
	}
	return p, nil
}

// Expired reports whether the preauth is past its ValidTill.
func (p *PreAuth) Expired() bool {
	return !time.Now().Before(p.ValidTill)
}

// Load preauth by id
func Load(id string) (p *PreAuth, err error) {
	p = &PreAuth{}
	ctx, cancel := db.Ctx()
	defer cancel()
	if err = collection().FindOne(ctx, db.M{"id": id}).Decode(p); err != nil {
		return nil, db.NotFound(err)
	}
	return p, nil
}

// Claim deletes the preauth with the given id and reports whether this call
// removed it. Of several concurrent callers for the same id only one gets
// true; the others (and callers for unknown ids) get false.
func Claim(id string) (claimed bool, err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := collection().DeleteOne(ctx, db.M{"id": id})
	if err != nil {
		return false, err
	}
	return res.DeletedCount == 1, nil
}

// Delete preauth by id
func Delete(id string) (err error) {
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = collection().DeleteMany(ctx, db.M{"id": id})
	return err
}
