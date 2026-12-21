package node

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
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
	_, lc := n.refetchLocation()
	return lc != nil
}

// refetchLocation returns the location entry that makes n refetchable and
// its configuration (nil if n is not refetchable).
func (n *Node) refetchLocation() (entry Location, lc *conf.LocationConfig) {
	if n.File.Checksum["md5"] == "" {
		return Location{}, nil
	}
	for _, loc := range n.Locations {
		c, ok := conf.LocationsMap[loc.ID]
		if !ok || c == nil {
			return Location{}, nil
		}
		if loc.Stored && c.Persistent && evictionFetchable(c.Type) {
			return loc, c
		}
	}
	return Location{}, nil
}

// evictS3 is the state of the S3 checks of the eviction guard in the current
// cache reaper pass: why they were stopped ("" while they are made). After
// the first check without an answer (store unreachable, timeout, script
// failure) no more checks are made and no copy that needs one is evicted in
// the pass. beginRefPass, run at the start of every pass that evicts, resets
// it.
var evictS3 struct {
	sync.Mutex
	stopped   string
	objErrors int // object errors in a row (errS3ObjectError)
}

// maxS3ObjectErrors is how many checks in a row the store may refuse with a
// client error before the S3 checks of the pass are stopped: a 403 or 400 for
// every object is a problem of the store or the credentials, not of an object.
const maxS3ObjectErrors = 5

func resetS3Checks() {
	evictS3.Lock()
	evictS3.stopped = ""
	evictS3.objErrors = 0
	evictS3.Unlock()
}

// s3ObjectError counts an object error (answered=false) or ends the row of
// them (answered=true); it reports whether the row reached maxS3ObjectErrors.
func s3ObjectError(answered bool) bool {
	evictS3.Lock()
	defer evictS3.Unlock()
	if answered {
		evictS3.objErrors = 0
		return false
	}
	evictS3.objErrors++
	return evictS3.objErrors >= maxS3ObjectErrors
}

func s3ChecksStopped() string {
	evictS3.Lock()
	defer evictS3.Unlock()
	return evictS3.stopped
}

func stopS3Checks(why string) {
	evictS3.Lock()
	evictS3.stopped = why
	evictS3.Unlock()
}

// evictionS3Refusal returns why the cached copy of n must not be evicted
// because its object in S3 is not confirmed, "" if it may be. It applies only
// with auto_upload_release (cacheEvictionGuard) and only if the location n is
// refetched from (refetchLocation) has type S3: one HEAD request
// (s3Head, bounded by s3HeadTimeout) must show the object with the node's
// size and the expected ETag:
//   - the ETag recorded in the location entry when this server released the
//     file after verifying the object against the content (releaseLocalData);
//   - without one (released by an older version, or the save failed), the
//     node's md5 if the object's ETag is an md5 (single-part), otherwise the
//     ETag computed from the local cached copy (read once).
//
// A missing object, another size or ETag, or a request for the object that
// the store refuses with a client error (errS3ObjectError: e.g. 403 for this
// key, 400 for an SSE-C object) keeps the copy and is logged as an error;
// the pass goes on with the next candidate. A check without an answer also
// stops the S3 checks for the rest of the pass (evictS3).
func evictionS3Refusal(n *Node) string {
	entry, lc := n.refetchLocation()
	if lc == nil || lc.Type != "S3" {
		return ""
	}
	if why := s3ChecksStopped(); why != "" {
		return "object in S3 not checked: " + why
	}
	out, found, err := s3Head(n.Id, lc)
	if errors.Is(err, errS3ObjectError) {
		// this object's failure (e.g. 403, 400): the pass goes on
		why := fmt.Sprintf("cannot check the object at %s: %s", lc.ID, err.Error())
		if s3ObjectError(false) {
			stopS3Checks(fmt.Sprintf("%d checks in a row were refused by the store, the last: %s", maxS3ObjectErrors, err.Error()))
			logger.Errorf("(CacheReaper) keeping the cached copy of %s: %s; %d checks in a row were refused, no more cached copies are checked against S3 or evicted for it in this pass", n.Id, why, maxS3ObjectErrors)
			return why
		}
		logger.Errorf("(CacheReaper) keeping the cached copy of %s: %s", n.Id, why)
		return why
	}
	if err == nil {
		s3ObjectError(true)
	}
	if err != nil {
		why := fmt.Sprintf("cannot check the object at %s: %s", lc.ID, err.Error())
		stopS3Checks(why)
		logger.Errorf("(CacheReaper) keeping the cached copy of %s: %s; no more cached copies are checked against S3 or evicted for it in this pass", n.Id, why)
		return why
	}
	if !found {
		why := fmt.Sprintf("no object at %s", lc.ID)
		logger.Errorf("(CacheReaper) keeping the cached copy of %s: %s", n.Id, why)
		return why
	}
	err = s3Confirms(out, n.File.Size, func(etag string) (string, error) {
		switch {
		case entry.ETag != "":
			return entry.ETag, nil
		case s3MD5ETag.MatchString(etag):
			return n.File.Checksum["md5"], nil
		}
		f, oerr := n.OpenLocalData()
		if oerr != nil {
			return "", oerr
		}
		defer f.Close()
		return s3ETag(f, n.File.Size)
	})
	if err != nil {
		why := fmt.Sprintf("object at %s not confirmed: %s", lc.ID, err.Error())
		logger.Errorf("(CacheReaper) keeping the cached copy of %s: %s", n.Id, why)
		return why
	}
	return ""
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
//     is not conclusive, an exact query made under the node lock);
//   - with auto_upload_release only: the object in S3 the node would be
//     fetched from again is confirmed (evictionS3Refusal), last, so that
//     each candidate costs at most one HEAD request.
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
	n, err := loadAny(id)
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
	if conf.AUTO_UPLOAD_RELEASE {
		if why := evictionS3Refusal(n); why != "" {
			return decide(cache.GuardSkip, why)
		}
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
		deleted, err := n.DeleteExpired()
		if errors.Is(err, errNotExpired) {
			// gone, or its expiration changed since the query
			logger.Debug(2, "(Reaper) %s", err.Error())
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

	RetryDataHolders()
	SweepDataHolders(time.Now())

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
