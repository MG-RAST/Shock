package node

import (
	"fmt"
	"regexp"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"gopkg.in/mgo.v2"
	"gopkg.in/mgo.v2/bson"
)

func init() {
	cache.LookupNode = cacheLookupNode
	cache.Referenced = cacheReferenced
	cache.LockNode = cacheLockNode
	cache.LockTransit = cacheLockTransit
}

// dataFileRefQuery selects the nodes other than id whose file.path refers to id's data file. The
// path is matched by its suffix "/<id>.data": data_path can be spelled differently in file.path.
func dataFileRefQuery(id string) bson.M {
	return bson.M{
		"file.path": bson.RegEx{Pattern: "/" + regexp.QuoteMeta(id) + `\.data$`},
		"id":        bson.M{"$ne": id},
	}
}

// cacheLookupNode loads the node: its locations and whether it has an md5
func cacheLookupNode(id string) (info cache.NodeInfo, err error) {
	n, err := Load(id)
	if err == mgo.ErrNotFound {
		return cache.NodeInfo{}, nil
	}
	if err != nil {
		return
	}
	info.Found = true
	for _, loc := range n.Locations {
		info.Locations = append(info.Locations, cache.NodeLocation{ID: loc.ID, Stored: loc.Stored})
	}
	info.HasMD5 = n.File.Checksum["md5"] != ""
	return
}

// cacheReferenced reports whether another node's file.path refers to id's data file
func cacheReferenced(id string) (referenced bool, err error) {
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	count, err := c.Find(dataFileRefQuery(id)).Count()
	return count > 0, err
}

// cacheLockNode takes the node lock if it is free
func cacheLockNode(id string) (unlock func(), ok bool) {
	if !locker.NodeLockMgr.TryLockNode(id) {
		return nil, false
	}
	return func() { locker.NodeLockMgr.UnlockNode(id) }, true
}

// cacheLockTransit holds TransitMapMutex unless id is in transit; while it is held no download can start or finish
func cacheLockTransit(id string) (unlock func(), ok bool) {
	TransitMapMutex.Lock()
	if conf.TransitMap[id] {
		TransitMapMutex.Unlock()
		return nil, false
	}
	return TransitMapMutex.Unlock, true
}

// pinCacheFor pins this node's cache node dir if dataFile (the data file a copy node is about to
// take over as referrer) is a symlink into it. It reports whether it pinned; err != nil means the
// cache dir is needed but could not be pinned, and the caller must not go on.
func (node *Node) pinCacheFor(dataFile string, referrer string) (pinned bool, err error) {
	cacheNodeDir, ok := cache.NodeDir(node.Id)
	if !ok || dataFile == "" || !cache.LinksInto(dataFile, cacheNodeDir) {
		return false, nil
	}
	if err = cache.Pin(node.Id, referrer); err != nil {
		err = fmt.Errorf("(Node->pinCacheFor) %s points into %s which cannot be pinned: %s", dataFile, cacheNodeDir, err.Error())
		logger.Errorf("%s", err.Error())
		return false, err
	}
	logger.Infof("(Node->pinCacheFor) %s points into %s and is taken over by %s, keeping that cache dir", dataFile, cacheNodeDir, referrer)
	return true, nil
}

// removeCacheDir removes the cache node dir of a deleted node; a running download leaves it to the cache reaper
func (node *Node) removeCacheDir() {
	if _, ok := cache.NodeDir(node.Id); !ok {
		return
	}
	unlock, ok := cacheLockTransit(node.Id)
	if !ok {
		logger.Infof("(Node->removeCacheDir) %s is in transit, leaving its cache dir to the reaper", node.Id)
		return
	}
	defer unlock()
	if err := cache.RemoveNodeDir(node.Id); err != nil {
		logger.Errorf("(Node->removeCacheDir) %s: %s", node.Id, err.Error())
	}
}
