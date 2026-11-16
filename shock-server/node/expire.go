package node

import (
	"regexp"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"gopkg.in/mgo.v2/bson"
)

var (
	Ttl         *NodeReaper
	ExpireRegex = regexp.MustCompile(`^(\d+)(M|H|D)$`)
)

func InitReaper() {
	Ttl = NewNodeReaper()
}

type NodeReaper struct{}

func NewNodeReaper() *NodeReaper {
	return &NodeReaper{}
}

func (nr *NodeReaper) Handle() {
	waitDuration := time.Duration(conf.EXPIRE_WAIT) * time.Minute
MainLoop:
	for {

		// sleep
		time.Sleep(waitDuration)
		// query to get expired nodes
		nodes := Nodes{}
		query := nr.getQuery()
		nodes.GetAll(query)

		// garbage collection once per pass (not only after an expired node): remove old unlocked
		// entries from the Lockers, value is hours old
		locker.NodeLockMgr.RemoveOld(1)
		locker.FileLockMgr.RemoveOld(6)
		locker.IndexLockMgr.RemoveOld(6)

		// loop thru all nodes
		for _, n := range nodes {
			logger.Debug(6, "Reaper->Checking for expired node: %s", n.Id)

			// delete expired nodes; a locked node (e.g. a restore for a copy) is skipped until the next pass
			deleted, err := n.delete(true)
			if err == errNodeBusy {
				logger.Infof("(Reaper) node %s (or a copy node of it) is locked, skipping it this pass", n.Id)
				continue
			}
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
				if err == errNodeBusy {
					logger.Infof("(Reaper) node %s (or a copy node of it) is locked, skipping it this pass", n.Id)
					continue
				}
				if err != nil {
					err_msg := "err:@nExpireNodeFiles: " + err.Error()
					logger.Error(err_msg)
				}
				if expired == true {
					// node is gone
					continue
				}
			}

			//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
			// we do not start deletings files if we are not in cache mode
			// we might want to change this, if we are in shock-migrate or we do not have a cache_path we skip this
			if conf.PATH_CACHE == "" {
				continue MainLoop
			}
		}
		if conf.PATH_CACHE != "" {
			// FILE REAPER: evict cache copies not accessed for cache_ttl hours (see cache.Remove for what is kept)
			for _, ID := range cache.Expired(time.Duration(conf.CACHE_TTL) * time.Hour) {
				logger.Debug(3, "(Reaper-->CacheMapLoop) %s not accessed for %d hours, evicting", ID, conf.CACHE_TTL)
				if err := cache.Remove(ID); err != nil {
					logger.Errorf("(Reaper-->CacheMapLoop) %s", err.Error())
				}
			}
			// then, if the cache filesystem is at or above the high watermark, evict least recently used copies
			cache.EvictForSpace(conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK)
		}
	}
	return
}

func (nr *NodeReaper) getQuery() (query bson.M) {
	hasExpire := bson.M{"expiration": bson.M{"$exists": true}}   // has the field
	toExpire := bson.M{"expiration": bson.M{"$ne": time.Time{}}} // value has been set, not default
	isExpired := bson.M{"expiration": bson.M{"$lt": time.Now()}} // value is too old
	query = bson.M{"$and": []bson.M{hasExpire, toExpire, isExpired}}
	return
}
