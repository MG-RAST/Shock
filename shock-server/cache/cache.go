package cache

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	// remove for production :-)
)

// Item information to manage file expiration on cache servers
type Item struct {
	UUID      string    `bson:"uuid" json:"uuid" `                   // e.g. node UUID
	Access    time.Time `bson:"last_accessed" json:"last_accessed" ` // e.g. access time
	Type      string    `bson:"type" json:"type"`
	Size      int64     `bson:"size" json:"size"  `        // e.g. size in bytes
	CreatedOn time.Time `bson:"url" json:"url" yaml:"URL"` // e.g. creation of local copy
}

// CacheMap store UUID, size, type, atime and ctime in separate (sorted) table for access by fileReaper
var CacheMap map[string]*Item

// CacheMapLock lock write access to the CacheMap
var CacheMapLock = sync.RWMutex{}

// Path2uuid extract uuid from path
func path2uuid(fpath string) string {

	ext := path.Ext(fpath)                     // identify extension
	filename := strings.TrimSuffix(fpath, ext) // find filename
	uuid := path.Base(filename)                // implement basename cmd

	return uuid
}

// Initialize find all *.data files for nodes and populate cache
// only call if global --is-cache=true
func Initialize() (err error) {

	if conf.PATH_CACHE == "" { // no PATH_CACHE set will stop
		logger.Infof("(cache) not initializing; not configured)")
		return
	}

	//logger.Info(fmt.Sprintf("(cache) initializing: %s)\n ", DataRoot))
	//
	Pattern := fmt.Sprintf("%s/*/*/*/*/*.data", conf.PATH_CACHE)

	//debug
	logger.Infof("(cache->Initialize) listing files for Pattern: %s", Pattern)

	nodefiles, err := filepath.Glob(Pattern)

	if err != nil {
		logger.Errorf("(cache->Initialize) error reading %s (Error:%s)", Pattern, err.Error())
		return
	}
	CacheMap = make(map[string]*Item)

	for _, file := range nodefiles {

		var fileinfo os.FileInfo
		fileinfo, err = os.Stat(file)

		if err != nil {
			logger.Errorf("(cache->Initialize) error reading %s (Error:%s)", file, err.Error())
			continue
		}
		filename := path2uuid(file)

		var entry Item

		entry.UUID = filename
		entry.Size = fileinfo.Size()
		entry.CreatedOn = fileinfo.ModTime()
		entry.Access = fileinfo.ModTime()
		now := time.Now()
		age := entry.CreatedOn
		diff := now.Sub(age)
		hours := diff.Hours()

		logger.Infof("(cache->Initialize) added UUID %s, Size: %d, age(h): %f", entry.UUID, entry.Size, hours)

		// add the map bits
		CacheMap[entry.UUID] = &entry

	}
	return
}

// Add an entry to the Cache for ID
func Add(ID string, size int64) {

	var entry Item

	entry.UUID = ID
	entry.Size = size
	entry.CreatedOn = time.Now()
	entry.Access = entry.CreatedOn

	CacheMapLock.Lock()
	defer CacheMapLock.Unlock()

	if CacheMap == nil { // no cache_path configured, Initialize did not run
		return
	}
	CacheMap[entry.UUID] = &entry

	logger.Infof("(Cache-->Add) added file: %s with size: %d", ID, size)

	return
}

// NodeLocation is a location entry of a node
type NodeLocation struct {
	ID     string
	Stored bool
}

// NodeInfo is what the eviction needs to know about a node
type NodeInfo struct {
	Found     bool           // the node exists in MongoDB
	Locations []NodeLocation // the node's location entries
	HasMD5    bool           // file.checksum.md5 is set (FMOpen cannot verify a download without it)
}

// Hooks provided by the node package (the cache package cannot import it).
var (
	// LookupNode loads the node from MongoDB; err != nil means unknown.
	// remove calls it under the node lock of id; see refFailBudget for what its errors do to the pass.
	LookupNode func(id string) (info NodeInfo, err error)
	// Referenced reports whether another node's file.path ends in "/<id>.data"; err != nil means unknown
	// (always for an id that was not in the CacheMap, IDs, when the pass started).
	// remove calls it under the node lock of id; see refFailBudget for what its errors do to the pass.
	Referenced func(id string) (referenced bool, err error)
	// LockNode locks the node without waiting; ok is false if it is locked by someone else.
	LockNode func(id string) (unlock func(), ok bool)
	// LockTransit locks the transit map; ok is false (and nothing is locked) if the node is in transit.
	LockTransit func(id string) (unlock func(), ok bool)
)

// refFailBudget is how much time the failed MongoDB calls of remove (LookupNode and Referenced) may
// take in one reaper pass, in total, before the eviction part of the pass ends. remove holds the
// node lock of the candidate during both calls, so the time lost to failures is what is limited, not
// their number: a query timeout costs its whole duration (the fresh check's maxTime; Load has none and
// runs into the client's socket timeout), while a failure tied to one node (e.g. a decode error) costs
// about nothing and does not stop the pass. Successes do not reset the sum. Each failed call is
// timed on the monotonic clock (time.Since around the call), which runs twice as fast on the
// production host: 2 min there is 1 min real, and one socket timeout (db.DbTimeout, 1200 s on that
// clock) alone exceeds it.
const refFailBudget = 2 * time.Minute

// passClock is the clock that times the failed calls of remove (time.Now, so passClock().Sub(start)
// is time.Since(start)); a seam for the tests
var passClock = time.Now

// errorf logs the errors of the pass state (the end of the evictions, eviction for space skipped); a
// seam for the tests
var errorf = logger.Errorf

// pass is the state of the eviction part of the current reaper pass (the cache_ttl expiry, then
// EvictForSpace); BeginPass resets it
var pass struct {
	sync.Mutex
	failures int           // LookupNode and Referenced calls failed in this pass
	failed   time.Duration // the time they took, in total
	stopped  bool          // no more evictions in this pass
	why      string        // why they were stopped
}

// BeginPass starts the eviction part of a reaper pass: evictions are allowed again and the time of
// failed MongoDB calls starts at zero.
func BeginPass() {
	pass.Lock()
	defer pass.Unlock()
	pass.failures, pass.failed, pass.stopped, pass.why = 0, 0, false, ""
}

// Stopped reports whether evictions were ended for the rest of the current pass; the cache_ttl loop
// and EvictForSpace stop when it is true.
func Stopped() bool {
	pass.Lock()
	defer pass.Unlock()
	return pass.stopped
}

// stopReason is why the evictions of the current pass were stopped ("" if they were not)
func stopReason() string {
	pass.Lock()
	defer pass.Unlock()
	return pass.why
}

// refFailed records a failed MongoDB call of remove (LookupNode or Referenced) that took took: once
// the failed calls of the pass took refFailBudget in total, its evictions end (logged once).
func refFailed(took time.Duration, err error) {
	pass.Lock()
	defer pass.Unlock()
	pass.failures++
	pass.failed += took
	if pass.failed >= refFailBudget && !pass.stopped {
		pass.stopped = true
		pass.why = fmt.Sprintf("%d failed node lookups or reference checks took %s in this pass (budget %s; last: %s)", pass.failures, pass.failed, refFailBudget, err.Error())
		errorf("(Cache-->Remove) %s; no more cache copies are evicted in this pass", pass.why)
	}
}

// pinSuffix names the marker file <cache node dir>/<id><pinSuffix>. A pinned cache node dir
// holds the target of another node's data symlink and is never removed by the cache code.
const pinSuffix = ".pinned"

var uuidRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// nodeDir returns <root>/<aa>/<bb>/<cc>/<id>; ok is false for ids that are not node uuids
func nodeDir(root string, id string) (dir string, ok bool) {
	if root == "" || !uuidRegex.MatchString(id) {
		return "", false
	}
	return filepath.Join(root, id[0:2], id[2:4], id[4:6], id), true
}

// NodeDir returns the cache node dir of id; ok is false if no cache_path is set or id is not a node uuid
func NodeDir(id string) (dir string, ok bool) {
	return nodeDir(conf.PATH_CACHE, id)
}

// within reports whether p is dir or below dir (lexically, both cleaned)
func within(p string, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// LinksInto reports whether link is a symlink whose target lies inside dir.
// The target is read with os.Readlink and compared lexically; the link is never followed.
func LinksInto(link string, dir string) bool {
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	target = filepath.Clean(target)
	dirs := []string{filepath.Clean(dir)}
	if abs, aerr := filepath.Abs(dir); aerr == nil {
		dirs = append(dirs, abs)
	}
	// the parent may be spelled differently (symlinked cache_path); the node dir itself is not resolved
	if real, rerr := filepath.EvalSymlinks(filepath.Dir(dir)); rerr == nil {
		dirs = append(dirs, filepath.Join(real, filepath.Base(dir)))
	}
	for _, d := range dirs {
		if within(target, d) {
			return true
		}
	}
	return false
}

// removeLinksInto removes the symlinks in dataNodeDir and in dataNodeDir/idx that point into
// cacheNodeDir, except <id>.bson. Regular files, directories and other symlinks are left alone.
func removeLinksInto(dataNodeDir string, cacheNodeDir string, id string) (err error) {
	for _, dir := range []string{dataNodeDir, filepath.Join(dataNodeDir, "idx")} {
		fi, lerr := os.Lstat(dir)
		if lerr != nil || !fi.IsDir() { // missing, a symlink or not a directory: do not descend
			continue
		}
		entries, rerr := ioutil.ReadDir(dir) // entries are lstat'ed
		if rerr != nil {
			err = rerr
			continue
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if dir == dataNodeDir && e.Name() == id+".bson" { // the node's sidecar is never removed
				continue
			}
			if e.Mode()&os.ModeSymlink != 0 && LinksInto(p, cacheNodeDir) {
				if rmerr := os.Remove(p); rmerr != nil && !os.IsNotExist(rmerr) {
					err = rmerr
				}
			}
		}
	}
	return
}

// onlyDirs reports whether dir contains nothing but (empty) directories; symlinks are not followed
func onlyDirs(dir string) bool {
	clean := true
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || !fi.IsDir() {
			clean = false
			return errors.New("stop")
		}
		return nil
	})
	return clean
}

// Pin marks the cache node dir of id as the target of the data symlink referrer of another node.
// The marker is created with O_EXCL: newly is true only if this call created it. If a marker exists
// already (another hand-over pinned the dir) referrer is appended to it and newly is false; the
// caller must then never Unpin, the earlier hand-over still needs the dir.
func Pin(id string, referrer string) (newly bool, err error) {
	dir, ok := NodeDir(id)
	if !ok {
		return false, fmt.Errorf("(Cache-->Pin) no cache node dir for %s", id)
	}
	marker := filepath.Join(dir, id+pinSuffix)
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err == nil {
		newly = true
	} else if os.IsExist(err) {
		f, err = os.OpenFile(marker, os.O_WRONLY|os.O_APPEND, 0644)
	}
	if err != nil {
		return false, err
	}
	_, err = f.WriteString(referrer + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil && newly { // a marker this call created but could not fill: the caller aborts
		os.Remove(marker)
		newly = false
	}
	return
}

// Unpin removes the pin marker of id if it was written for referrer (a takeover that was undone)
func Unpin(id string, referrer string) (err error) {
	dir, ok := NodeDir(id)
	if !ok {
		return
	}
	marker := filepath.Join(dir, id+pinSuffix)
	b, err := ioutil.ReadFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return
	}
	if string(b) != referrer+"\n" {
		return fmt.Errorf("(Cache-->Unpin) %s was written for %q, not for %s; keeping it", marker, strings.TrimSpace(string(b)), referrer)
	}
	return os.Remove(marker)
}

// HoldsData reports whether the cache node dir of id has a *.data entry at its top level. A cache
// node dir that cannot be read counts as holding data; a missing one does not.
func HoldsData(id string) bool {
	dir, ok := NodeDir(id)
	if !ok {
		return false
	}
	entries, err := ioutil.ReadDir(dir)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		return true
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".data") {
			return true
		}
	}
	return false
}

// isPinned reports whether the pin marker exists; a marker that cannot be checked counts as present
func isPinned(cacheNodeDir string, id string) bool {
	_, err := os.Lstat(filepath.Join(cacheNodeDir, id+pinSuffix))
	return err == nil || !os.IsNotExist(err)
}

// IsPinned reports whether the cache node dir of id is pinned: it holds the target of another
// node's data symlink, and nothing may be written into it or removed from it.
func IsPinned(id string) bool {
	dir, ok := NodeDir(id)
	return ok && isPinned(dir, id)
}

// Forget removes ID from the CacheMap without touching the disk
func Forget(ID string) {
	CacheMapLock.Lock()
	defer CacheMapLock.Unlock()
	delete(CacheMap, ID)
}

// RemoveNodeDir removes the cache node dir of a deleted node unless it is pinned
func RemoveNodeDir(ID string) (err error) {
	dir, ok := NodeDir(ID)
	if !ok {
		return
	}
	if isPinned(dir, ID) {
		logger.Infof("(Cache-->RemoveNodeDir) %s is pinned, keeping it", dir)
		return
	}
	err = os.RemoveAll(dir)
	Forget(ID)
	return
}

// Expired returns the IDs in the CacheMap that were not accessed within ttl
func Expired(ttl time.Duration) (ids []string) {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	for id, entry := range CacheMap {
		if time.Since(entry.Access) >= ttl {
			ids = append(ids, id)
		}
	}
	return
}

// recentlyUsed reports whether ID is in the CacheMap and was accessed within minAge
func recentlyUsed(ID string, minAge time.Duration) bool {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	entry, ok := CacheMap[ID]
	return ok && time.Since(entry.Access) < minAge
}

// lastUse is the access time of entry, or its creation time if it was never accessed
func lastUse(entry *Item) time.Time {
	if entry.Access.IsZero() {
		return entry.CreatedOn
	}
	return entry.Access
}

// IDs returns the IDs in the CacheMap, in no particular order. The reaper takes them at the start of
// a pass: the reference snapshot records the references of these ids only (see Referenced).
func IDs() (ids []string) {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	ids = make([]string, 0, len(CacheMap))
	for id := range CacheMap {
		ids = append(ids, id)
	}
	return
}

// LRU returns the IDs in the CacheMap, least recently used first
func LRU() (ids []string) {
	type use struct {
		id string
		at time.Time
	}
	CacheMapLock.RLock()
	uses := make([]use, 0, len(CacheMap))
	for id, entry := range CacheMap {
		uses = append(uses, use{id, lastUse(entry)})
	}
	CacheMapLock.RUnlock()
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].at.Equal(uses[j].at) {
			return uses[i].id < uses[j].id
		}
		return uses[i].at.Before(uses[j].at)
	})
	for _, u := range uses {
		ids = append(ids, u.id)
	}
	return
}

// fetchableTypes are the location types a cache copy may be evicted for: FMOpen downloads from
// them (its type names, exact). Shock is not one of them, whatever its Persistent flag: a Shock
// location ("britain") was found unable to serve data (key rejected, objects missing). FMOpen still
// tries every location on a read; this only decides eviction (cache_ttl and disk usage).
var fetchableTypes = map[string]bool{"S3": true, "Azure": true}

// evictionSource reports whether a location of type t counts as a source to restore an evicted
// cache copy from; a Shock location never does, in any spelling ("Shock", "shock")
func evictionSource(t string) bool {
	if strings.EqualFold(t, "shock") {
		return false
	}
	return fetchableTypes[t]
}

// fmopenTriesNext are the location types after which FMOpen goes on to the next location when the
// download fails (its switch, exact names). Daos is not one: DaosDownload is not implemented and
// returns success, so FMOpen stops there without data. FMOpen skips any other type without a word.
var fmopenTriesNext = map[string]bool{"S3": true, "Azure": true, "Shock": true}

// refetchable reports whether FMOpen can restore the node after eviction: it has an md5 and FMOpen,
// walking the node's locations in their order, reaches a location entry with stored=true whose
// config is Persistent and of type S3 or Azure (see fetchableTypes) before anything it cannot be
// trusted to get past: an unknown location id, a type FMOpen does not handle, or Daos. FMOpen
// itself is not changed by this; it decides eviction only.
func refetchable(info NodeInfo) bool {
	if !info.HasMD5 {
		return false
	}
	for _, l := range info.Locations {
		loc, ok := conf.LocationsMap[l.ID]
		if !ok || loc == nil || !fmopenTriesNext[loc.Type] {
			return false
		}
		if l.Stored && loc.Persistent && evictionSource(loc.Type) {
			return true
		}
	}
	return false
}

// Remove evicts the cache copy of node ID if it was not accessed within cache_ttl hours and removes
// ID from the CacheMap; see remove.
func Remove(ID string) (err error) {
	_, _, err = remove(ID, time.Duration(conf.CACHE_TTL)*time.Hour)
	return
}

// Reasons remove returns for a cache copy it did not evict
const (
	skipNotNode     = "not a node id"
	skipLocked      = "locked"
	skipError       = "error"
	skipOrphan      = "orphan"
	skipNotFetch    = "not refetchable"
	skipReferenced  = "referenced"
	skipTransit     = "in transit"
	skipRecent      = "recently used"
	skipPinned      = "pinned"
	skipNoData      = "data file missing"
	skipNotCached   = "not a cache copy"
	skipBsonInCache = "bson in cache"
	skipStopped     = "pass stopped" // EvictForSpace only: not tried, the evictions of the pass were stopped
)

// remove evicts the cache copy of node ID and removes ID from the CacheMap. evicted reports whether
// the copy was deleted; otherwise reason says why not.
//
// Deleted on disk: the cache node dir <cache_path>/<aa>/<bb>/<cc>/<ID> and the symlinks in the data
// node dir (and its idx/) that point into it. Never deleted: regular files and directories in the
// data node dir (data file, .bson, real indexes), <ID>.bson even if it is a symlink, and anything
// outside these two node dirs.
//
// Only forgotten (dropped from the CacheMap, nothing deleted): ids that are not node uuids, nodes not
// in MongoDB (orphans are left to the cleanup tool) and pinned cache dirs.
//
// Kept for a later pass (nothing deleted, the entry stays; these can change): nodes that are
// locked, in transit, accessed within minAge, cannot be looked up, whose data file another node's
// file.path refers to, nodes FMOpen could not restore (see refetchable), nodes whose data file is
// missing, nodes whose <ID>.bson is a symlink into the cache node dir, and nodes whose data file is
// not a symlink into the cache node dir (a cache node dir holding nothing but empty directories is
// removed for those, and then the entry is dropped: nothing is left to evict).
func remove(ID string, minAge time.Duration) (evicted bool, reason string, err error) {
	// return immediately if system is not setup to be cache
	if conf.PATH_CACHE == "" {
		return
	}
	cacheNodeDir, ok := NodeDir(ID)
	if !ok {
		logger.Infof("(Cache-->Remove) %q is not a node id, dropping it from the CacheMap", ID)
		Forget(ID)
		return false, skipNotNode, nil
	}
	if LookupNode == nil || Referenced == nil {
		return false, skipError, fmt.Errorf("(Cache-->Remove) no node lookup, not removing %s", ID)
	}
	if LockNode != nil {
		unlock, locked := LockNode(ID)
		if !locked {
			logger.Infof("(Cache-->Remove) node %s is locked, not removing it now", ID)
			return false, skipLocked, nil
		}
		defer unlock()
	}
	start := passClock()
	info, err := LookupNode(ID)
	if err != nil {
		refFailed(passClock().Sub(start), err)
		err = fmt.Errorf("(Cache-->Remove) cannot load node %s, not removing it: %s", ID, err.Error())
		return false, skipError, err
	}
	if !info.Found {
		logger.Infof("(Cache-->Remove) node %s does not exist, keeping %s for the cleanup tool, dropping it from the CacheMap", ID, cacheNodeDir)
		Forget(ID)
		return false, skipOrphan, nil
	}
	if !refetchable(info) {
		logger.Infof("(Cache-->Remove) node %s cannot be fetched again (no md5, or no stored persistent S3/Azure location FMOpen would reach), keeping its cache copy", ID)
		return false, skipNotFetch, nil
	}
	start = passClock()
	referenced, err := Referenced(ID)
	if err != nil {
		refFailed(passClock().Sub(start), err)
		err = fmt.Errorf("(Cache-->Remove) cannot check references to node %s, not removing it: %s", ID, err.Error())
		return false, skipError, err
	}
	if referenced {
		logger.Infof("(Cache-->Remove) the data file of node %s is used by other nodes, keeping its cache copy", ID)
		return false, skipReferenced, nil
	}
	if LockTransit != nil {
		unlock, free := LockTransit(ID)
		if !free {
			logger.Infof("(Cache-->Remove) node %s is in transit, not removing it now", ID)
			return false, skipTransit, nil
		}
		defer unlock()
	}
	if recentlyUsed(ID, minAge) {
		return false, skipRecent, nil
	}
	if isPinned(cacheNodeDir, ID) {
		logger.Infof("(Cache-->Remove) %s is pinned, keeping it", cacheNodeDir)
		Forget(ID)
		return false, skipPinned, nil
	}

	dataNodeDir, _ := nodeDir(conf.PATH_DATA, ID)
	dataFile := filepath.Join(dataNodeDir, ID+".data")
	if _, lerr := os.Lstat(dataFile); os.IsNotExist(lerr) {
		logger.Infof("(Cache-->Remove) %s does not exist, not a cache item, keeping %s", dataFile, cacheNodeDir)
		return false, skipNoData, nil
	} else if lerr != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot check %s: %s", dataFile, lerr.Error())
		return false, skipError, err
	}
	if !LinksInto(dataFile, cacheNodeDir) {
		if onlyDirs(cacheNodeDir) && os.RemoveAll(cacheNodeDir) == nil {
			Forget(ID) // nothing left in the cache to evict
		}
		logger.Infof("(Cache-->Remove) %s is not a symlink into %s, not a cache item", dataFile, cacheNodeDir)
		return false, skipNotCached, nil
	}
	if bsonFile := filepath.Join(dataNodeDir, ID+".bson"); LinksInto(bsonFile, cacheNodeDir) {
		logger.Infof("(Cache-->Remove) %s is a symlink into %s, keeping the cache copy", bsonFile, cacheNodeDir)
		return false, skipBsonInCache, nil
	}

	if err = removeLinksInto(dataNodeDir, cacheNodeDir, ID); err != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot remove links of %s: %s", ID, err.Error())
		return false, skipError, err
	}
	if err = os.RemoveAll(cacheNodeDir); err != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot remove %s: %s", cacheNodeDir, err.Error())
		return false, skipError, err
	}
	logger.Infof("(Cache-->Remove) evicted %s", ID)
	Forget(ID)
	return true, "", nil
}

// Touch update cache LRU info
func Touch(ID string) {

	CacheMapLock.Lock()
	defer CacheMapLock.Unlock()

	entry, ok := CacheMap[ID]
	if !ok {
		return
	}
	entry.Access = time.Now()
	logger.Infof("(Cache-->Touch) lru for  %s updated to %s", ID, time.Now())

}
