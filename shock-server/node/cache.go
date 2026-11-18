package node

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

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

// Seams for the unit tests: MongoDB, downloads and the copy-node and copy-source locks
var (
	findNodes   = dbFind
	deleteNodes = dbDelete
	saveNode    = func(n *Node) error { return n.Save() }
	loadNode    = Load
	openData    = FMOpen
	lockNode    = func(id string) error { return locker.NodeLockMgr.LockNode(id) }
	unlockNode  = func(id string) { locker.NodeLockMgr.UnlockNode(id) }
	tryLockNode = func(id string) bool { return locker.NodeLockMgr.TryLockNode(id) }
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

// Error kinds of Delete and of creating a copy or subset node; test them with errors.Is.
var (
	// ErrDataFileMissing: Delete found copies of a node with a file whose data file is missing (HTTP 409)
	ErrDataFileMissing = errors.New("data file missing")
	// ErrSourceDataUnavailable: the data file of the source is missing and could not be restored (HTTP 503)
	ErrSourceDataUnavailable = errors.New("source data unavailable")
	// ErrSourceNotFound: the copy_data or parent_node node does not exist (HTTP 404)
	ErrSourceNotFound = errors.New("source node not found")
	// ErrSourceLookup: the copy_data or parent_node node (or the owner of its data file) could not be loaded (HTTP 500)
	ErrSourceLookup = errors.New("source node lookup failed")
	// ErrSourceBusy: the node owning the source's data file could not be locked (HTTP 503)
	ErrSourceBusy = errors.New("source node busy")
	// ErrCopyOfSelf: the source's data file belongs to the node being written (HTTP 400)
	ErrCopyOfSelf = errors.New("source data belongs to the target node")
)

// kindError carries one of the error kinds above with its own message
type kindError struct {
	kind error
	msg  string
}

func (e *kindError) Error() string { return e.msg }
func (e *kindError) Unwrap() error { return e.kind }

func kindErrorf(kind error, format string, a ...interface{}) error {
	return &kindError{kind: kind, msg: fmt.Sprintf(format, a...)}
}

// copyIDs lists the ids of nodes, comma separated
func copyIDs(nodes Nodes) string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.Id)
	}
	return strings.Join(ids, ",")
}

// withFiles reports whether one of nodes has a file (only such a copy can take a data file over)
func withFiles(nodes Nodes) bool {
	for _, n := range nodes {
		if n.HasFile() {
			return true
		}
	}
	return false
}

// copySourceAttempts is how often lockCopySource locks an owner and finds that the owner changed
const copySourceAttempts = 3

// copySourceLockWait is how long lockCopySource tries to lock an owner (every copySourceLockPoll)
// before it gives up with ErrSourceBusy; variables for the tests
var (
	copySourceLockWait = 60 * time.Second
	copySourceLockPoll = 50 * time.Millisecond
)

// tryLockOwner locks node id if it becomes free within copySourceLockWait. It never waits on the
// lock itself: the caller holds the target node's lock (target -> owner), while Delete and
// ExpireNodeFiles hold an owner and wait for its copies (owner -> copies); waiting here could close
// that cycle and hang both for the 30 minute lock timeout.
func tryLockOwner(id string) bool {
	deadline := time.Now().Add(copySourceLockWait)
	for {
		if tryLockNode(id) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(copySourceLockPoll)
	}
}

// ownedDataFile matches a file.path ".../<uuid>/<uuid>.data"; both uuids must be equal
var ownedDataFile = regexp.MustCompile(`/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.data$`)

// dataOwner returns the id of the node whose data dir holds the data file of n: n itself if
// file.path is empty, else the uuid of a file.path ending in "/<uuid>/<uuid>.data". Any other
// file.path (keep_file) is external: the owner is n and there is nothing to restore.
func dataOwner(n *Node) (owner string, external bool) {
	if n.File.Path == "" {
		return n.Id, false
	}
	m := ownedDataFile.FindStringSubmatch(n.File.Path)
	if m == nil || m[1] != m[2] {
		return n.Id, true
	}
	return m[1], false
}

// sourceLoadError turns a failed load of the source node src into an error for the caller
func sourceLoadError(src string, err error) error {
	if err == mgo.ErrNotFound {
		return kindErrorf(ErrSourceNotFound, "copy not created: node %s not found", src)
	}
	return kindErrorf(ErrSourceLookup, "(node.Load) %s", err.Error())
}

// lockCopySource locks the node that owns the data file of node srcID (srcID itself, or the node
// its file.path points into) for a copy or subset node selfID that is about to refer to that data
// file. The owner's data file is restored through openData (FMOpen) if the owner has a file and its
// data file is missing locally. It returns srcID as loaded under the lock and the unlock function;
// the caller keeps the lock until the new node is saved. Lock order: selfID (held by the caller),
// then the owner, taken with a bounded try (tryLockOwner; busy -> ErrSourceBusy). On error nothing
// is locked.
func lockCopySource(selfID string, srcID string) (src *Node, unlock func(), err error) {
	src, err = loadNode(srcID)
	if err != nil {
		return nil, nil, sourceLoadError(srcID, err)
	}
	owner, external := dataOwner(src)
	for attempt := 1; ; attempt++ {
		if owner == selfID {
			return nil, nil, kindErrorf(ErrCopyOfSelf, "copy not created: the data file of node %s belongs to node %s itself", srcID, selfID)
		}
		if !tryLockOwner(owner) {
			return nil, nil, kindErrorf(ErrSourceBusy, "copy not created: node %s that owns the data file of %s stayed locked for %s; retry", owner, srcID, copySourceLockWait)
		}
		src, err = loadNode(srcID)
		if err != nil {
			unlockNode(owner)
			return nil, nil, sourceLoadError(srcID, err)
		}
		now, ext := dataOwner(src)
		if now == owner {
			external = ext
			break
		}
		// a delete handed the data file over between the load and the lock
		unlockNode(owner)
		if attempt >= copySourceAttempts {
			return nil, nil, kindErrorf(ErrSourceBusy, "copy not created: the owner of the data file of node %s kept changing (last %s, now %s); retry", srcID, owner, now)
		}
		logger.Infof("(lockCopySource) the data file of %s moved from %s to %s, locking again", srcID, owner, now)
		owner = now
	}
	held := owner
	unlock = func() { unlockNode(held) }
	if external || src.File.Virtual {
		return src, unlock, nil
	}

	dataFile := getPath(owner) + "/" + owner + ".data"
	o := src
	if owner != src.Id {
		o, err = loadNode(owner)
		if err != nil {
			if err != mgo.ErrNotFound {
				unlock()
				return nil, nil, kindErrorf(ErrSourceLookup, "(node.Load) %s", err.Error())
			}
			// file.path points into the dir of a deleted node: usable only if the file is there
			if _, serr := os.Stat(dataFile); serr != nil {
				unlock()
				return nil, nil, kindErrorf(ErrSourceDataUnavailable, "copy not created: data file of %s missing locally and not restorable: node %s does not exist (%s)", owner, owner, serr.Error())
			}
			return src, unlock, nil
		}
	}
	if !o.HasFile() {
		return src, unlock, nil
	}
	if _, serr := os.Stat(dataFile); serr == nil {
		return src, unlock, nil
	}
	logger.Infof("(lockCopySource) the data file %s of node %s is missing, restoring it for node %s", dataFile, owner, selfID)
	f, ferr := openData(dataFile)
	if ferr == nil {
		f.Close()
		_, ferr = os.Stat(dataFile)
	}
	if ferr != nil {
		unlock()
		err = kindErrorf(ErrSourceDataUnavailable, "copy not created: data file of %s missing locally and not restorable: %s", owner, ferr.Error())
		logger.Errorf("(lockCopySource) %s", err.Error())
		return nil, nil, err
	}
	logger.Infof("(lockCopySource) restored %s", dataFile)
	return src, unlock, nil
}

// handOverDataFile moves the data file of node to the first copy node that has a file (its
// file.path is cleared) and points the other copies at it. The copies are locked first, then
// reloaded: a copy that is gone or whose file.path no longer refers to node's data file is left
// alone; only file.path of the reloaded copies is changed. If no remaining copy has a file nothing
// is handed over (owner == nil). The copy nodes stay locked until unlock is called (always call it).
// tryOnly (the reaper) returns errNodeBusy at once if a copy is locked. If the moved file is a
// symlink into the node's cache dir that dir is pinned first (pinned=true). On any error the move,
// the saves and the pin are undone where possible.
func (node *Node) handOverDataFile(dataFile string, copies Nodes, tryOnly bool) (unlock func(), owner *Node, pinned bool, err error) {
	var locked []string
	unlock = func() {
		for _, id := range locked {
			unlockNode(id)
		}
	}
	for _, c := range copies {
		if tryOnly {
			if !tryLockNode(c.Id) {
				logger.Infof("(Node->handOverDataFile) copy node %s of %s is locked, skipping %s this pass", c.Id, node.Id, node.Id)
				err = errNodeBusy
				return
			}
		} else if err = lockNode(c.Id); err != nil {
			err = errors.New("This node has a data file linked to another node which could not be locked during data file copy: " + err.Error())
			return
		}
		locked = append(locked, c.Id)
	}

	// the copies as they are now, under their locks (a PUT may have changed them while we waited)
	var current Nodes
	for _, c := range copies {
		r, lerr := loadNode(c.Id)
		if lerr == mgo.ErrNotFound {
			logger.Infof("(Node->handOverDataFile) copy node %s of %s was deleted, leaving it out", c.Id, node.Id)
			continue
		}
		if lerr != nil {
			err = fmt.Errorf("(Node->handOverDataFile) cannot reload copy node %s of %s: %s; nothing was changed", c.Id, node.Id, lerr.Error())
			logger.Errorf("%s", err.Error())
			return
		}
		if !strings.HasSuffix(r.File.Path, "/"+node.Id+".data") {
			logger.Infof("(Node->handOverDataFile) copy node %s no longer refers to the data file of %s (file.path %q), leaving it out", c.Id, node.Id, r.File.Path)
			continue
		}
		if owner == nil && r.HasFile() {
			owner = r
			continue
		}
		current = append(current, r)
	}
	if owner == nil {
		if len(current) != 0 {
			logger.Infof("(Node->handOverDataFile) none of the %d node(s) [%s] referring to the data file of %s has a file, no hand-over", len(current), copyIDs(current), node.Id)
		}
		return
	}
	// the new owner is saved first: until then no other copy points at its data file
	current = append(Nodes{owner}, current...)

	newDataFile := fmt.Sprintf("%s/%s.data", getPath(owner.Id), owner.Id)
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
	for i, c := range current {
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
