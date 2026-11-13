package cache

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path"
	"path/filepath"
	"regexp"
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

// Hooks provided by the node package (the cache package cannot import it).
var (
	// LookupNode reports whether the node exists in MongoDB, the IDs of its locations and
	// whether another node's file.path points at its data file. err != nil means unknown.
	LookupNode func(id string) (found bool, locations []string, referenced bool, err error)
	// LockNode locks the node without waiting; ok is false if it is locked by someone else.
	LockNode func(id string) (unlock func(), ok bool)
	// LockTransit locks the transit map; ok is false (and nothing is locked) if the node is in transit.
	LockTransit func(id string) (unlock func(), ok bool)
)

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
// cacheNodeDir. Regular files, directories and other symlinks are left alone.
func removeLinksInto(dataNodeDir string, cacheNodeDir string) (err error) {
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

// Pin marks the cache node dir of id as the target of the data symlink referrer of another node
func Pin(id string, referrer string) (err error) {
	dir, ok := NodeDir(id)
	if !ok {
		return fmt.Errorf("(Cache-->Pin) no cache node dir for %s", id)
	}
	return ioutil.WriteFile(filepath.Join(dir, id+pinSuffix), []byte(referrer+"\n"), 0644)
}

func isPinned(cacheNodeDir string, id string) bool {
	_, err := os.Lstat(filepath.Join(cacheNodeDir, id+pinSuffix))
	return err == nil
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

func recentlyUsed(ID string) bool {
	CacheMapLock.RLock()
	defer CacheMapLock.RUnlock()
	entry, ok := CacheMap[ID]
	return ok && time.Since(entry.Access) < time.Duration(conf.CACHE_TTL)*time.Hour
}

// refetchable reports whether one of the locations is configured as Persistent
func refetchable(locations []string) bool {
	for _, id := range locations {
		if loc, ok := conf.LocationsMap[id]; ok && loc != nil && loc.Persistent {
			return true
		}
	}
	return false
}

// Remove evicts the cache copy of node ID and removes ID from the CacheMap.
//
// Deleted on disk: the cache node dir <cache_path>/<aa>/<bb>/<cc>/<ID> and the symlinks in the data
// node dir (and its idx/) that point into it. Never deleted: regular files and directories in the
// data node dir (data file, .bson, real indexes), and anything outside these two node dirs.
//
// Nothing is deleted (and the entry is kept) if the node is locked, in transit, was accessed
// within cache_ttl, cannot be looked up, has no Persistent location or is the source of another
// node's file.path. If the node is not in MongoDB only the cache node dir is removed. If the data
// file is not a symlink into the cache node dir the node is not a cache item: only a cache node dir
// that holds nothing but empty directories is removed. Pinned cache node dirs are kept.
func Remove(ID string) (err error) {
	// return immediately if system is not setup to be cache
	if conf.PATH_CACHE == "" {
		return
	}
	cacheNodeDir, ok := NodeDir(ID)
	if !ok {
		logger.Infof("(Cache-->Remove) %q is not a node id, dropping it from the CacheMap", ID)
		Forget(ID)
		return
	}
	if LookupNode == nil {
		return fmt.Errorf("(Cache-->Remove) no node lookup, not removing %s", ID)
	}
	if LockNode != nil {
		unlock, locked := LockNode(ID)
		if !locked {
			logger.Infof("(Cache-->Remove) node %s is locked, not removing it now", ID)
			return
		}
		defer unlock()
	}
	found, locations, referenced, err := LookupNode(ID)
	if err != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot load node %s, not removing it: %s", ID, err.Error())
		return
	}
	if found && !refetchable(locations) {
		logger.Infof("(Cache-->Remove) node %s has no persistent location, keeping its cache copy", ID)
		return
	}
	if found && referenced {
		logger.Infof("(Cache-->Remove) the data file of node %s is used by other nodes, keeping its cache copy", ID)
		return
	}
	if LockTransit != nil {
		unlock, free := LockTransit(ID)
		if !free {
			logger.Infof("(Cache-->Remove) node %s is in transit, not removing it now", ID)
			return
		}
		defer unlock()
	}
	if recentlyUsed(ID) {
		return
	}
	if isPinned(cacheNodeDir, ID) {
		logger.Infof("(Cache-->Remove) %s is pinned, keeping it", cacheNodeDir)
		Forget(ID)
		return
	}

	if !found {
		logger.Infof("(Cache-->Remove) node %s does not exist, removing orphaned %s", ID, cacheNodeDir)
		err = os.RemoveAll(cacheNodeDir)
		if err == nil {
			Forget(ID)
		}
		return
	}

	dataNodeDir, _ := nodeDir(conf.PATH_DATA, ID)
	dataFile := filepath.Join(dataNodeDir, ID+".data")
	if _, lerr := os.Lstat(dataFile); lerr == nil && !LinksInto(dataFile, cacheNodeDir) {
		if onlyDirs(cacheNodeDir) {
			os.RemoveAll(cacheNodeDir)
		}
		logger.Infof("(Cache-->Remove) %s is not a symlink into %s, not a cache item", dataFile, cacheNodeDir)
		Forget(ID)
		return
	} else if lerr != nil && !os.IsNotExist(lerr) {
		err = fmt.Errorf("(Cache-->Remove) cannot check %s: %s", dataFile, lerr.Error())
		return
	}

	if err = removeLinksInto(dataNodeDir, cacheNodeDir); err != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot remove links of %s: %s", ID, err.Error())
		return
	}
	if err = os.RemoveAll(cacheNodeDir); err != nil {
		err = fmt.Errorf("(Cache-->Remove) cannot remove %s: %s", cacheNodeDir, err.Error())
		return
	}
	logger.Infof("(Cache-->Remove) evicted %s", ID)
	Forget(ID)
	return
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
