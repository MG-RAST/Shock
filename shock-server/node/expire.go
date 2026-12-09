package node

import (
	"regexp"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

var (
	Ttl         *NodeReaper
	ExpireRegex = regexp.MustCompile(`^(\d+)(M|H|D)$`)
)

func InitReaper() {
	Ttl = NewNodeReaper()
	cache.EvictionGuard = cacheEvictionGuard
	cache.References = beginRefPass
}

// evictionFetchableTypes are the location types a cached copy may be evicted
// for: types FMOpen downloads from, spelled as FMOpen matches them. Shock
// locations, whatever the case of the type, never count although FMOpen
// tries them (a production Shock location rejects the key and lacks objects);
// Daos is not implemented. Restoring on read is not affected.
var evictionFetchableTypes = map[string]bool{"S3": true, "Azure": true}

// evictionFetchable reports whether a location of type t counts for eviction.
func evictionFetchable(t string) bool {
	if strings.EqualFold(t, "Shock") {
		return false
	}
	return evictionFetchableTypes[t]
}

// refetchable reports whether the data file of n can be downloaded again
// for sure, so that its cached copy may be evicted: n has an md5 to verify
// the download with, and FMOpen, walking n.Locations in their order, reaches a
// location entry with stored=true whose configuration is Persistent and of
// type S3 or Azure (evictionFetchable). FMOpen tries every location in turn
// (stored or not) and goes on after a failed or unsupported one, but gives up
// at the first location ID missing from the configuration; such a location
// (or one without a configuration) before that entry makes n not refetchable.
func (n *Node) refetchable() bool {
	if n.File.Checksum["md5"] == "" {
		return false
	}
	for _, loc := range n.Locations {
		lc, ok := conf.LocationsMap[loc.ID]
		if !ok || lc == nil {
			return false
		}
		if loc.Stored && lc.Persistent && evictionFetchable(lc.Type) {
			return true
		}
	}
	return false
}

// dataReferenceQuery matches the other nodes whose file.path names the data
// file of id (copy and subset nodes), whatever the data root was spelled like.
// The suffix regex is not anchored and gives the file.path_1 index no bounds
// of its own; $gt "" (true for every path the regex matches) does: the index
// scan skips the empty and missing paths (every node owning its data file
// stores ""). findCopies runs it hinted and with a time limit.
func dataReferenceQuery(id string) db.M {
	return db.M{
		"file.path": db.M{"$gt": "", "$regex": "/" + regexp.QuoteMeta(id+".data") + "$"},
		"id":        db.M{"$ne": id},
	}
}

// refFailed charges a failed database call of the guard to the time budget
// of the pass; replaced in tests.
var refFailed = cache.RefFailed

// cacheEvictionGuard is the cache.EvictionGuard of the server. The cached copy
// of node id is evicted only if all of these hold:
//   - the node lock is free (taken without waiting: Delete, updates, uploads
//     and index builds hold it) and the node is not in transit (FMOpen
//     download, upload);
//   - the node exists. Orphans (node not in the database) are never evicted,
//     only dropped from the cache map: a copy node may have taken over their
//     data file as a symlink into the cache dir; the cleanup tool handles them;
//   - the cache dir is not pinned and the node's data file is a symlink into
//     it (otherwise there is no cached copy);
//   - the node can be fetched again (refetchable);
//   - no other node references the node's data file (copy/subset nodes;
//     cacheReferenced, with the reference snapshot of the pass and, where it
//     is not conclusive, an exact query made under the node lock).
//
// Failed database calls (the node lookup, the reference check) are charged
// to the time budget of the pass (cache.RefFailed). An id that is not in the
// snapshot of the pass (cached after it was read) is no failure: it is kept
// until the next pass.
//
// While the eviction runs the node lock is held and the node is marked in
// transit, so FMOpen waits instead of downloading into the directory being
// pruned. Only an orphan or a pinned cache dir drops the entry from the cache
// map (GuardDrop; a dropped entry is not added again until the next download).
// Any other reason may pass (a busy node, a database error, a copy node
// deleted later, a location stored later, a data file not linked yet) and
// gives GuardSkip, so the entry is checked again on the next pass.
func cacheEvictionGuard(id string) (d cache.Decision, release func()) {
	if !locker.NodeLockMgr.TryLockNode(id) {
		return cache.GuardSkip, nil
	}
	TransitMapMutex.Lock()
	if _, busy := conf.TransitMap[id]; busy {
		TransitMapMutex.Unlock()
		locker.NodeLockMgr.UnlockNode(id)
		return cache.GuardSkip, nil
	}
	conf.TransitMap[id] = struct{}{}
	TransitMapMutex.Unlock()
	reserved := func() {
		TransitMapMutex.Lock()
		delete(conf.TransitMap, id)
		TransitMapMutex.Unlock()
		locker.NodeLockMgr.UnlockNode(id)
	}
	decide := func(d cache.Decision, why string) (cache.Decision, func()) {
		if d == cache.GuardEvict {
			return d, reserved
		}
		logger.Debug(2, "(CacheReaper) not evicting %s: %s", id, why)
		reserved()
		return d, nil
	}

	start := time.Now()
	n, err := Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			return decide(cache.GuardDrop, "node not in the database (orphan, left to the cleanup tool)")
		}
		refFailed(time.Since(start), err)
		logger.Errorf("(CacheReaper) cannot load node %s: %s", id, err.Error())
		return decide(cache.GuardSkip, "cannot load node")
	}
	if cache.Pinned(id) {
		return decide(cache.GuardDrop, "cache dir pinned")
	}
	if !cache.IsCachedCopy(id) {
		return decide(cache.GuardSkip, "data file missing or not a link into the cache dir")
	}
	if !n.refetchable() {
		return decide(cache.GuardSkip, "no md5, or no stored persistent S3 or Azure location that FMOpen reaches")
	}
	start = time.Now()
	referenced, err := cacheReferenced(id, n.File.Path)
	if err == errNotInSnapshot {
		return decide(cache.GuardSkip, err.Error())
	}
	if err != nil {
		refFailed(time.Since(start), err)
		logger.Errorf("(CacheReaper) cannot check which nodes refer to the data file of %s: %s", id, err.Error())
		return decide(cache.GuardSkip, "reference check failed")
	}
	if referenced {
		return decide(cache.GuardSkip, "data file referenced by another node")
	}
	return decide(cache.GuardEvict, "")
}

type NodeReaper struct{}

func NewNodeReaper() *NodeReaper {
	return &NodeReaper{}
}

func (nr *NodeReaper) Handle() {
	waitDuration := time.Duration(conf.EXPIRE_WAIT) * time.Minute
	for {

		// sleep
		time.Sleep(waitDuration)
		nr.pass()
	}
}

// pass deletes the expired nodes (or their data files) and then collects the
// old entries of the lock managers, also when no node expired.
func (nr *NodeReaper) pass() {
	// query to get expired nodes (on an error: none in this pass)
	nodes, err := findExpiredNodes(nr.getQuery())
	if err != nil {
		logger.Errorf("(Reaper) cannot read the expired nodes (query hinted on the expiration_1 index), no node expires in this pass: %s", err.Error())
	}

	// loop thru all nodes
	for _, n := range nodes {
		logger.Debug(6, "Reaper->Checking for expired node: %s", n.Id)

		// delete expired nodes
		deleted, err := n.Delete()
		if err != nil {
			err_msg := "err:@node_ExpireNode: " + err.Error()
			logger.Error(err_msg)
		}
		if deleted == true {
			// node is gone
			continue
		}

		// global conf NODE_DATA_REMOVAL has to be true to delete files in DATA PATH
		if conf.NODE_DATA_REMOVAL == true {
			expired, err := n.ExpireNodeFiles()
			if err != nil {
				err_msg := "err:@nExpireNodeFiles: " + err.Error()
				logger.Error(err_msg)
			}
			if expired == true {
				// node is gone
				continue
			}
		}
	}

	// garbage collection: remove old nodes from Lockers, value is hours old
	locker.NodeLockMgr.RemoveOld(1)
	locker.FileLockMgr.RemoveOld(6)
	locker.IndexLockMgr.RemoveOld(6)
}

func (nr *NodeReaper) getQuery() (query db.M) {
	hasExpire := db.M{"expiration": db.M{"$exists": true}}   // has the field
	toExpire := db.M{"expiration": db.M{"$ne": time.Time{}}} // value has been set, not default
	isExpired := db.M{"expiration": db.M{"$lt": time.Now()}} // value is too old
	query = db.M{"$and": []db.M{hasExpire, toExpire, isExpired}}
	return
}
