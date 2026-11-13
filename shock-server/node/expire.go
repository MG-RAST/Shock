package node

import (
	"regexp"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/db"
)

var (
	Ttl         *NodeReaper
	ExpireRegex = regexp.MustCompile(`^(\d+)(M|H|D)$`)
)

func InitReaper() {
	Ttl = NewNodeReaper()
	cache.EvictionGuard = cacheEvictionGuard
}

// cacheEvictionGuard is the cache.EvictionGuard of the server. The cached copy
// of node id may be evicted when the node no longer exists in the database or
// has a location configured as Persistent, from which FMOpen downloads it
// again. While the eviction runs the node is reserved: the node lock (held by
// Delete, updates, uploads and index builds, which write into the node
// directories) is taken, and the node is marked in transit, so FMOpen waits
// instead of downloading into the cache directory being removed. A node that
// is already in transit (a download is running) is not evicted.
func cacheEvictionGuard(id string) (evict bool, release func()) {
	if err := locker.NodeLockMgr.LockNode(id); err != nil {
		logger.Errorf("(CacheReaper) cannot lock node %s: %s", id, err.Error())
		return false, nil
	}
	TransitMapMutex.Lock()
	if _, busy := conf.TransitMap[id]; busy {
		TransitMapMutex.Unlock()
		locker.NodeLockMgr.UnlockNode(id)
		return false, nil
	}
	conf.TransitMap[id] = struct{}{}
	TransitMapMutex.Unlock()
	release = func() {
		TransitMapMutex.Lock()
		delete(conf.TransitMap, id)
		TransitMapMutex.Unlock()
		locker.NodeLockMgr.UnlockNode(id)
	}

	n, err := Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			return true, release // orphan: the cache directory is all that is left
		}
		logger.Errorf("(CacheReaper) cannot load node %s: %s", id, err.Error())
		release()
		return false, nil
	}
	for _, loc := range n.Locations {
		if lc, ok := conf.LocationsMap[loc.ID]; ok && lc.Persistent {
			return true, release
		}
	}
	release()
	return false, nil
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
		// query to get expired nodes
		nodes := Nodes{}
		query := nr.getQuery()
		nodes.GetAll(query)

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

			// garbage collection: remove old nodes from Lockers, value is hours old
			locker.NodeLockMgr.RemoveOld(1)
			locker.FileLockMgr.RemoveOld(6)
			locker.IndexLockMgr.RemoveOld(6)

		}

	}
}

func (nr *NodeReaper) getQuery() (query db.M) {
	hasExpire := db.M{"expiration": db.M{"$exists": true}}   // has the field
	toExpire := db.M{"expiration": db.M{"$ne": time.Time{}}} // value has been set, not default
	isExpired := db.M{"expiration": db.M{"$lt": time.Now()}} // value is too old
	query = db.M{"$and": []db.M{hasExpire, toExpire, isExpired}}
	return
}
