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
}

// Initialize is an explicit init. Requires db.Initialize
// Indexes are applied to the collection at this time.
func Initialize() {
	ctx, cancel := db.Ctx()
	defer cancel()
	collection().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)})
}

// New preauth takes the id, type, node ids, and a map of options
func New(id string, t string, nids []string, opts map[string]string) (p *PreAuth, err error) {
	p = &PreAuth{Id: id, Type: t, Nodes: nids, Options: opts, ValidTill: time.Now().AddDate(0, 1, 0)}
	ctx, cancel := db.Ctx()
	defer cancel()
	if _, err = collection().ReplaceOne(ctx, db.M{"id": p.Id}, p, options.Replace().SetUpsert(true)); err != nil {
		return nil, err
	}
	return p, nil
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
