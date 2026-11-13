package node

import (
	"fmt"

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
	cache.LockNode = cacheLockNode
	cache.LockTransit = cacheLockTransit
}

// cacheLookupNode loads the node and counts the other nodes whose file.path is its data file
func cacheLookupNode(id string) (found bool, locations []string, referenced bool, err error) {
	n, err := Load(id)
	if err == mgo.ErrNotFound {
		return false, nil, false, nil
	}
	if err != nil {
		return
	}
	found = true
	for _, loc := range n.Locations {
		locations = append(locations, loc.ID)
	}
	session := db.Connection.Session.Copy()
	defer session.Close()
	c := session.DB(conf.MONGODB_DATABASE).C("Nodes")
	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(id), id)
	count, err := c.Find(bson.M{"file.path": dataFilePath, "id": bson.M{"$ne": id}}).Count()
	referenced = count > 0
	return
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

// pinCacheFor pins this node's cache node dir if movedDataFile (the data file another node took
// over) is a symlink into it, and reports whether it did
func (node *Node) pinCacheFor(movedDataFile string) bool {
	cacheNodeDir, ok := cache.NodeDir(node.Id)
	if !ok || movedDataFile == "" || !cache.LinksInto(movedDataFile, cacheNodeDir) {
		return false
	}
	if err := cache.Pin(node.Id, movedDataFile); err != nil {
		logger.Errorf("(Node->pinCacheFor) cannot pin %s for %s: %s", cacheNodeDir, movedDataFile, err.Error())
	}
	logger.Infof("(Node->pinCacheFor) %s points into %s, keeping that cache dir", movedDataFile, cacheNodeDir)
	return true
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
