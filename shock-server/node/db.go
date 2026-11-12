package node

import (
	"bytes"
	"errors"
	"io/ioutil"
	"path/filepath"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// mongodb has hard limit of 16 MB docuemnt size
var DocumentMaxByte = 16777216

// Page selects a slice of a result set. Limit follows MongoDB: 0 means no
// limit, and a negative limit returns at most -Limit documents.
type Page struct {
	Limit, Offset int
}

// Store is the persistence interface for nodes. Filters are driver-neutral
// maps; order is a field name, prefixed with "-" for descending.
type Store interface {
	EnsureIndexes() error
	// Find returns the matching nodes; with a page it also returns the total count.
	Find(q db.M, results *Nodes, order string, page *Page) (count int, err error)
	Distinct(q db.M, field string) ([]any, error)
	Load(id string) (*Node, error)
	Upsert(n *Node) error
	Delete(q db.M) error
}

// store is the active node store.
var store Store = mongoStore{}

type mongoStore struct{}

func nodesCollection() (*mongo.Collection, error) { return db.CollectionE("Nodes") }

func ascIndex(field string, unique bool) mongo.IndexModel {
	m := mongo.IndexModel{Keys: bson.D{{Key: field, Value: 1}}}
	if unique {
		m.Options = options.Index().SetUnique(true)
	}
	return m
}

func (mongoStore) EnsureIndexes() error {
	models := []mongo.IndexModel{}
	for _, f := range []string{"acl.owner", "acl.read", "acl.write", "acl.delete", "created_on", "expiration",
		"type", "priority", "file.path", "file.virtual_parts", "file.checksum.md5", "file.checksum.sha256"} {
		models = append(models, ascIndex(f, false))
	}
	models = append(models, ascIndex("id", true))
	if conf.MONGODB_ATTRIBUTE_INDEXES != "" {
		for _, v := range strings.Split(conf.MONGODB_ATTRIBUTE_INDEXES, ",") {
			models = append(models, ascIndex("attributes."+strings.TrimSpace(v), false))
		}
	}
	c, err := nodesCollection()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.Indexes().CreateMany(ctx, models)
	return err
}

func sortSpec(order string) bson.D {
	if order == "" {
		order = "created_on"
	}
	if strings.HasPrefix(order, "-") {
		return bson.D{{Key: order[1:], Value: -1}}
	}
	return bson.D{{Key: order, Value: 1}}
}

func (mongoStore) Find(q db.M, results *Nodes, order string, page *Page) (count int, err error) {
	if q == nil {
		q = db.M{}
	}
	c, err := nodesCollection()
	if err != nil {
		return 0, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	opts := options.Find().SetSort(sortSpec(order))
	if page != nil {
		n, err := c.CountDocuments(ctx, q)
		if err != nil {
			return 0, err
		}
		count = int(n)
		opts.SetLimit(int64(page.Limit)).SetSkip(int64(page.Offset))
	}
	cur, err := c.Find(ctx, q, opts)
	if err != nil {
		return 0, err
	}
	*results = Nodes{}
	if err = cur.All(ctx, results); err != nil {
		return 0, err
	}
	results.DBInit()
	return count, nil
}

func (mongoStore) Distinct(q db.M, field string) ([]any, error) {
	if q == nil {
		q = db.M{}
	}
	c, err := nodesCollection()
	if err != nil {
		return nil, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	var results []any
	err = c.Distinct(ctx, field, q).Decode(&results)
	return results, err
}

func (mongoStore) Load(id string) (*Node, error) {
	c, err := nodesCollection()
	if err != nil {
		return nil, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	n := new(Node)
	if err := c.FindOne(ctx, db.M{"id": id}).Decode(n); err != nil {
		return nil, db.NotFound(err)
	}
	n.DBInit()
	return n, nil
}

func (mongoStore) Upsert(n *Node) error {
	c, err := nodesCollection()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.ReplaceOne(ctx, db.M{"id": n.Id}, n, options.Replace().SetUpsert(true))
	return err
}

func (mongoStore) Delete(q db.M) error {
	c, err := nodesCollection()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.DeleteMany(ctx, q)
	return err
}

// Initialize creates the indexes of the Nodes collection.
func Initialize() {
	store.EnsureIndexes()
}

func HasAttributeField(a string) bool {
	if strings.TrimSpace(a) == "" {
		return false
	}
	for _, b := range strings.Split(conf.MONGODB_ATTRIBUTE_INDEXES, ",") {
		if a == strings.TrimSpace(b) {
			return true
		}
	}
	return false
}

func dbDelete(q db.M) error { return store.Delete(q) }

func dbUpsert(n *Node) error { return store.Upsert(n) }

func dbFind(q db.M, results *Nodes, order string, options map[string]int) (count int, err error) {
	limit, hasLimit := options["limit"]
	offset, hasOffset := options["offset"]
	if hasLimit != hasOffset {
		return 0, errors.New("store.db.Find options limit and offset must be used together")
	}
	var page *Page
	if hasLimit {
		page = &Page{Limit: limit, Offset: offset}
	}
	return store.Find(q, results, order, page)
}

// DbFindDistinct returns the distinct values of attributes.<d> among the matching nodes.
func DbFindDistinct(q db.M, d string) (results interface{}, err error) {
	return store.Distinct(q, "attributes."+d)
}

func Load(id string) (n *Node, err error) {
	return store.Load(id)
}

func LoadNodes(ids []string) (n Nodes, err error) {
	if _, err = dbFind(db.M{"id": db.M{"$in": ids}}, &n, "", nil); err == nil {
		return n, err
	}
	return nil, err
}

// decodeSidecar decodes a node .bson sidecar (written by this or an older,
// mgo-based Shock) with embedded documents as plain maps, as from the database.
func decodeSidecar(b []byte, n *Node) error {
	dec := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(b)))
	dec.DefaultDocumentMap()
	return dec.Decode(n)
}

// encodeSidecar encodes a node for its .bson sidecar with the same rules as
// the database writes (see db.BSONOptions).
func encodeSidecar(n *Node) ([]byte, error) {
	buf := new(bytes.Buffer)
	enc := bson.NewEncoder(bson.NewDocumentWriter(buf))
	enc.NilMapAsEmpty()
	enc.NilSliceAsEmpty()
	enc.NilByteSliceAsEmpty()
	if err := enc.Encode(n); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ReloadFromDisk(path string) (err error) {
	id := filepath.Base(path)
	nbson, err := ioutil.ReadFile(path + "/" + id + ".bson")
	if err != nil {
		return
	}
	node := new(Node)
	if err = decodeSidecar(nbson, node); err == nil {
		if err = dbUpsert(node); err != nil {
			return err
		}
	}
	return
}
