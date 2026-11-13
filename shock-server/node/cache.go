package node

import (
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/util"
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
// take over as referrer) is a symlink into it. pinned reports whether the dir is pinned now; newly
// whether this call created the marker (only then may an undo remove it). err != nil means the
// cache dir is needed but could not be pinned, and the caller must not go on.
func (node *Node) pinCacheFor(dataFile string, referrer string) (pinned bool, newly bool, err error) {
	cacheNodeDir, ok := cache.NodeDir(node.Id)
	if !ok || dataFile == "" || !cache.LinksInto(dataFile, cacheNodeDir) {
		return false, false, nil
	}
	if newly, err = cache.Pin(node.Id, referrer); err != nil {
		err = fmt.Errorf("(Node->pinCacheFor) %s points into %s which cannot be pinned: %s", dataFile, cacheNodeDir, err.Error())
		logger.Errorf("%s", err.Error())
		return false, false, err
	}
	if !newly {
		logger.Infof("(Node->pinCacheFor) %s was pinned already, %s added as referrer", cacheNodeDir, referrer)
	}
	logger.Infof("(Node->pinCacheFor) %s points into %s and is taken over by %s, keeping that cache dir", dataFile, cacheNodeDir, referrer)
	return true, newly, nil
}

// refusePinnedDownload returns an error if the cache node dir of uuid is pinned. A pinned dir holds
// the file another node's data symlink points at (a hand-over whose node delete failed); every
// download writes into the cache node dir in place (handleDataFile, ShockImport in cache mode,
// shockS3) and would truncate that file.
func refusePinnedDownload(fn string, uuid string, filepath string) error {
	if !cache.IsPinned(uuid) {
		return nil
	}
	dir, _ := cache.NodeDir(uuid)
	err := fmt.Errorf("(%s) %s is missing and the cache dir %s of node %s is pinned (it holds the data file another node took over); not downloading into it", fn, filepath, dir, uuid)
	logger.Errorf("%s", err.Error())
	return err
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

// Seams for the unit tests: MongoDB, downloads and the copy-node locks
var (
	findNodes   = dbFind
	deleteNodes = dbDelete
	saveNode    = func(n *Node) error { return n.Save() }
	loadNode    = Load
	openData    = FMOpen
	lockNode    = func(id string) error { return locker.NodeLockMgr.LockNode(id) }
	unlockNode  = func(id string) { locker.NodeLockMgr.UnlockNode(id) }
)

// findCopies returns the nodes whose file.path refers to the data file of node. The query scans the
// Nodes collection (suffix regex); a failure or timeout is returned before anything is changed.
func (node *Node) findCopies(caller string) (copies Nodes, err error) {
	if _, err = findNodes(dataFileRefQuery(node.Id), &copies, "", nil); err != nil {
		err = fmt.Errorf("(%s) cannot check which nodes use the data file of %s (file.path query): %s; nothing was changed", caller, node.Id, err.Error())
		logger.Errorf("%s", err.Error())
	}
	return
}

// dataLinksIntoOwnCache reports whether dataFile is a symlink (dangling or not) into the node's cache dir
func (node *Node) dataLinksIntoOwnCache(dataFile string) bool {
	dir, ok := cache.NodeDir(node.Id)
	return ok && cache.LinksInto(dataFile, dir)
}

// ownsCacheDir reports whether the node's cache dir goes with the node: its data file is a symlink
// into it or it holds no .data file. Any other cache dir is left to the cleanup tool.
func (node *Node) ownsCacheDir(dataFile string) bool {
	if _, ok := cache.NodeDir(node.Id); !ok {
		return false
	}
	return node.dataLinksIntoOwnCache(dataFile) || !cache.HoldsData(node.Id)
}

// restoreDataFile makes sure the data file that copy nodes are about to take over exists. A missing
// one (or a dangling symlink) is fetched again through FMOpen from the node's locations, exactly as a
// read would; err != nil means it is still missing and the caller must not go on.
func (node *Node) restoreDataFile(dataFile string, copies int) (err error) {
	_, serr := os.Stat(dataFile)
	if serr == nil {
		return nil
	}
	if !os.IsNotExist(serr) {
		return fmt.Errorf("(Node->restoreDataFile) cannot check the data file %s of node %s used by %d other node(s): %s; nothing was changed", dataFile, node.Id, copies, serr.Error())
	}
	logger.Infof("(Node->restoreDataFile) the data file %s of node %s is missing and used by %d other node(s), restoring it", dataFile, node.Id, copies)
	f, ferr := openData(dataFile)
	if ferr != nil {
		err = fmt.Errorf("(Node->restoreDataFile) the data file %s of node %s is missing, %d other node(s) use it and it could not be restored: %s; nothing was changed", dataFile, node.Id, copies, ferr.Error())
		logger.Errorf("%s", err.Error())
		return
	}
	f.Close()
	if _, serr = os.Stat(dataFile); serr != nil {
		err = fmt.Errorf("(Node->restoreDataFile) the data file %s of node %s is still missing after the restore: %s; nothing was changed", dataFile, node.Id, serr.Error())
		logger.Errorf("%s", err.Error())
	}
	return
}

// handOverDataFile moves the data file of node to the first copy node (whose file.path is cleared)
// and points the other copies at it. The copy nodes stay locked until unlock is called (always
// call it). If the moved file is a symlink into the node's cache dir that dir is pinned first
// (pinned=true). On any error the move, the saves and the pin are undone where possible.
func (node *Node) handOverDataFile(dataFile string, copies Nodes) (unlock func(), pinned bool, err error) {
	var locked []string
	unlock = func() {
		for _, id := range locked {
			unlockNode(id)
		}
	}
	for _, c := range copies {
		if err = lockNode(c.Id); err != nil {
			err = errors.New("This node has a data file linked to another node which could not be locked during data file copy: " + err.Error())
			return
		}
		locked = append(locked, c.Id)
	}

	newDataFile := fmt.Sprintf("%s/%s.data", getPath(copies[0].Id), copies[0].Id)
	// pin just before the move: nothing above can leave a pin behind
	var newlyPinned bool
	if pinned, newlyPinned, err = node.pinCacheFor(dataFile, newDataFile); err != nil {
		return
	}
	unpin := func() {
		if !newlyPinned { // a marker that existed before belongs to an earlier hand-over: never remove it
			return
		}
		if uerr := cache.Unpin(node.Id, newDataFile); uerr != nil {
			logger.Errorf("(Node->handOverDataFile) %s: cannot remove the pin: %s", node.Id, uerr.Error())
			return
		}
		pinned, newlyPinned = false, false
	}

	copied := false
	_, lerr := os.Lstat(newDataFile)
	preExisting := lerr == nil
	if rerr := os.Rename(dataFile, newDataFile); rerr != nil {
		if _, cerr := util.CopyFile(dataFile, newDataFile); cerr != nil {
			if !preExisting { // do not leave a partial copy behind
				if rmerr := os.Remove(newDataFile); rmerr != nil && !os.IsNotExist(rmerr) {
					logger.Errorf("(Node->handOverDataFile) cannot remove the partial copy %s: %s", newDataFile, rmerr.Error())
				}
			}
			unpin()
			err = errors.New("This node has a data file linked to another node and the data file could not be copied elsewhere to allow for node deletion.")
			return
		}
		copied = true
	}

	type saved struct {
		n    *Node
		path string
	}
	var done []saved
	for i, c := range copies {
		oldPath := c.File.Path
		if i == 0 {
			c.File.Path = ""
		} else {
			c.File.Path = newDataFile
		}
		serr := saveNode(c)
		if serr == nil {
			done = append(done, saved{c, oldPath})
			continue
		}
		c.File.Path = oldPath
		err = fmt.Errorf("(Node->handOverDataFile) cannot save copy node %s while handing over the data file of %s: %s", c.Id, node.Id, serr.Error())
		// undo: point the saved copies back at the data file first; the file goes back only if all of
		// them were restored. A copy that still says "" or newDataFile needs the file where it is now.
		restored := true
		for j := len(done) - 1; j >= 0; j-- {
			done[j].n.File.Path = done[j].path
			if rerr := saveNode(done[j].n); rerr != nil {
				restored = false
				logger.Errorf("(Node->handOverDataFile) cannot restore file.path %q of copy node %s: %s", done[j].path, done[j].n.Id, rerr.Error())
				err = fmt.Errorf("%s; copy node %s could not be restored (file.path %q)", err.Error(), done[j].n.Id, done[j].path)
			}
		}
		if !restored {
			// the copies not restored point at newDataFile (or own it); the restored ones point at
			// dataFile and make the next Delete restore it or abort
			err = fmt.Errorf("%s; the data file stays at %s", err.Error(), newDataFile)
			if pinned {
				err = fmt.Errorf("%s and the cache dir of %s stays pinned", err.Error(), node.Id)
			}
			logger.Errorf("%s", err.Error())
			return
		}
		var uerr error
		if copied {
			uerr = os.Remove(newDataFile)
		} else {
			uerr = os.Rename(newDataFile, dataFile)
		}
		if uerr != nil {
			if copied { // the original never moved: the copies, all restored, use it
				logger.Errorf("(Node->handOverDataFile) cannot remove the copy %s: %s", newDataFile, uerr.Error())
			} else {
				// the copies were restored but the file could not follow; keep the pin (the symlink at newDataFile needs the cache dir)
				err = fmt.Errorf("%s; the copy nodes were restored but the data file could not be moved back (%s) and stays at %s", err.Error(), uerr.Error(), newDataFile)
				logger.Errorf("%s", err.Error())
				return
			}
		}
		unpin()
		err = fmt.Errorf("%s; the hand-over was undone", err.Error())
		logger.Errorf("%s", err.Error())
		return
	}
	return
}
