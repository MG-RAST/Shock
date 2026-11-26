package node

import (
	"errors"
	"io/ioutil"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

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

// nodeQueryMaxTime bounds the queries of the reaper, Delete and copy creation other than the copies
// query (the virtual-parts check, the expired nodes, the md5 match) on the server, below the
// client's real socket timeout like findCopiesMaxTime. They are index lookups (milliseconds); the
// bound is for a struggling server, so that it stops the query itself.
const nodeQueryMaxTime = 5 * time.Minute

// sortByCreated sorts nodes by created_on, oldest first, as dbFind's Sort("created_on") did (a
// missing created_on decodes as the zero time and sorts first, as MongoDB sorts a missing field
// first). Nodes with the same created_on keep the order the server returned them in; MongoDB's
// order of such ties was not defined either.
func sortByCreated(nodes Nodes) {
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].CreatedOn.Before(nodes[j].CreatedOn) })
}

// dbAllByCreated returns every node the query built by q selects, oldest first (sortByCreated), with
// DBInit applied as dbFind does. The order is set here, not by the server: a server-side sort could
// make the planner prefer created_on_1 over the hinted index, or exceed the in-memory sort limit.
func dbAllByCreated(q func(c *mgo.Collection) *mgo.Query) (nodes Nodes, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	if err = q(session.DB(conf.MONGODB_DATABASE).C("Nodes")).All(&nodes); err != nil {
		return nil, err
	}
	sortByCreated(nodes)
	nodes.DBInit()
	return
}

// virtualRefsQuery finds one virtual node that has id among its parts (Delete refuses to delete
// such a node): one document, the id only, Delete only needs to know whether there is one. Not
// hinted: the filter has one indexable predicate (an equality on file.virtual_parts, which
// file.virtual_parts_1 answers), no $ne and no sort, so the planner has no worse plan to pick; a
// hint would only make every Delete fail ("bad hint") where that index is missing or still building.
func virtualRefsQuery(c *mgo.Collection, id string) *mgo.Query {
	return c.Find(bson.M{"file.virtual_parts": id}).Select(bson.M{"id": 1, "_id": 0}).Limit(1).SetMaxTime(nodeQueryMaxTime)
}

// oneFound maps the error of a One query to whether it found a document: mgo.ErrNotFound is
// "none" (no error), any other error is unknown
func oneFound(err error) (found bool, rerr error) {
	if err == mgo.ErrNotFound {
		return false, nil
	}
	return err == nil, err
}

// dbFindVirtualRefs reports whether a virtual node has id among its parts
func dbFindVirtualRefs(id string) (found bool, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	var d struct {
		Id string `bson:"id"`
	}
	return oneFound(virtualRefsQuery(session.DB(conf.MONGODB_DATABASE).C("Nodes"), id).One(&d))
}

// md5MatchQuery finds the oldest basic node (created_on) with file.checksum.md5 md5
// (CreateNodeUpload with checksum-md5 makes a copy of it), as dbFind's sort on created_on did, but
// one document instead of every match (a common md5, e.g. the empty file's, matches many nodes).
// Hinted on file.checksum.md5_1: the sort then cannot use created_on_1, and the server sorts the
// matches in memory keeping only the top one (no fetch of every node in created_on order).
func md5MatchQuery(c *mgo.Collection, md5 string) *mgo.Query {
	return c.Find(bson.M{"file.checksum.md5": md5, "type": "basic"}).Hint("file.checksum.md5").Sort("created_on").Limit(1).SetMaxTime(nodeQueryMaxTime)
}

// dbFindByMD5 returns the oldest basic node with file.checksum.md5 md5 (none or one node)
func dbFindByMD5(md5 string) (nodes Nodes, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	if err = md5MatchQuery(session.DB(conf.MONGODB_DATABASE).C("Nodes"), md5).All(&nodes); err != nil {
		return nil, err
	}
	nodes.DBInit()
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
