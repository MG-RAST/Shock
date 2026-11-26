package node

import (
	"errors"
	"io/ioutil"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"gopkg.in/mgo.v2"
	"gopkg.in/mgo.v2/bson"
)

// mongodb has hard limit of 16 MB docuemnt size
var DocumentMaxByte = 16777216

// Initialize creates a copy of the mongodb connection and then uses that connection to
// create the Nodes collection in mongodb. Then, it ensures that there is a unique index
// on the id key in this collection, creating the index if necessary.
func Initialize() {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	c.EnsureIndex(mgo.Index{Key: []string{"acl.owner"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"acl.read"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"acl.write"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"acl.delete"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"created_on"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"expiration"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"type"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"priority"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"file.path"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"file.virtual_parts"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"file.checksum.md5"}, Background: true})
	c.EnsureIndex(mgo.Index{Key: []string{"id"}, Unique: true})
	if conf.MONGODB_ATTRIBUTE_INDEXES != "" {
		for _, v := range strings.Split(conf.MONGODB_ATTRIBUTE_INDEXES, ",") {
			v = "attributes." + strings.TrimSpace(v)
			c.EnsureIndex(mgo.Index{Key: []string{v}, Background: true})
		}
	}
}

func HasAttributeField(a string) bool {
	for _, b := range strings.Split(conf.MONGODB_ATTRIBUTE_INDEXES, ",") {
		if a == strings.TrimSpace(b) {
			return true
		}
	}
	return false
}

func dbDelete(q bson.M) (err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	_, err = c.RemoveAll(q)
	return
}

func dbUpsert(n *Node) (err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	_, err = c.Upsert(bson.M{"id": n.Id}, &n)
	return
}

func dbFind(q bson.M, results *Nodes, order string, options map[string]int) (count int, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	if order == "" {
		order = "created_on"
	}
	if limit, has := options["limit"]; has {
		if offset, has := options["offset"]; has {
			query := c.Find(q).Sort(order)
			count, err = query.Count()
			if err != nil {
				count = 0
				return
			}
			err = query.Limit(limit).Skip(offset).All(results)
			if err != nil {
				return
			}
		} else {
			err = errors.New("store.db.Find options limit and offset must be used together")
			return
		}
	} else {
		err = c.Find(q).Sort(order).All(results)
		if err != nil {
			return
		}
	}
	results.DBInit()
	return
}

func dbFindD(q bson.D, results *Nodes, order string, options map[string]int) (count int, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	if order == "" {
		order = "created_on"
	}
	if limit, has := options["limit"]; has {
		if offset, has := options["offset"]; has {
			query := c.Find(q).Sort(order)
			count, err = query.Count()
			if err != nil {
				count = 0
				return
			}
			err = query.Limit(limit).Skip(offset).All(results)
			if err != nil {
				return
			}
		} else {
			err = errors.New("store.db.Find options limit and offset must be used together")
			return
		}
	} else {
		err = c.Find(q).Sort(order).All(results)
		if err != nil {
			return
		}
	}
	results.DBInit()
	return
}

func DbFindDistinct(q bson.M, d string) (results interface{}, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	err = c.Find(q).Distinct("attributes."+d, &results)
	return
}

func Load(id string) (n *Node, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	n = new(Node)
	err = c.Find(bson.M{"id": id}).One(&n)
	if err != nil {
		n = nil
		return
	}
	n.DBInit()

	// Causing errors downstream when path is absolute and not relative to DATA directory as defined in config
	if n.File.Path != "" {
		logger.Errorf("(Node.Load) filepath already set %s", n.File.Path)

		// Legacy rewrite, kept as it is. FileReader and dataOwner do not depend on it: they apply
		// shockDataFile to file.path, which takes any ".../<uuid>/<uuid>.data" with equal uuids
		// (whatever the root and aa/bb/cc, rewritten here or not) for the data file of node <uuid>,
		// getPath(uuid)/uuid.data. A path rewritten here whose last two names are not the same uuid
		// is not a shockDataFile; FileReader opens the rewritten path as an external file.
		if p, ok := legacyPathRewrite(n.File.Path); !ok {
			logger.Errorf("(Node.Load) Error matching file path %s", n.File.Path)
		} else {
			n.File.Path = p
			logger.Errorf("(Node.Load) Set path to %s ", n.File.Path)

		}

	}

	return
}

// legacyPathRe matches the aa/bb/cc/<dir>/<file>.data tail of a file.path (legacyPathRewrite)
var legacyPathRe = regexp.MustCompile(`(\w{2}\/\w{2}\/\w{2}\/[\w-]{36}\/.{36}\.data)$`)

// legacyPathRewrite is Load's rewrite of a non-empty file.path p: a path ending in
// aa/bb/cc/<36 chars>/<36 chars>.data becomes filepath.Join(PATH_DATA, that tail); ok is false (p
// is kept) if it does not end so.
func legacyPathRewrite(p string) (rewritten string, ok bool) {
	// get first six characters to create path elements aa/bb/cc/nodeID
	match := legacyPathRe.FindAllString(p, 1)
	if match == nil {
		return p, false
	}
	return filepath.Join(conf.PATH_DATA, match[0]), true
}

func LoadNodes(ids []string) (n Nodes, err error) {
	if _, err = dbFind(bson.M{"id": bson.M{"$in": ids}}, &n, "", nil); err == nil {
		return n, err
	}
	return nil, err
}

func ReloadFromDisk(path string) (err error) {
	id := filepath.Base(path)
	nbson, err := ioutil.ReadFile(path + "/" + id + ".bson")
	if err != nil {
		return
	}
	node := new(Node)
	if err = bson.Unmarshal(nbson, &node); err == nil {
		if err = dbUpsert(node); err != nil {
			return err
		}
	}
	return
}
