package cache

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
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

// KeepMarker is the name of a file in a cache node directory that Remove
// leaves on disk. Node.Delete creates it when a copy node took over the
// deleted node's data file, which is a symlink into that directory.
const KeepMarker = ".shock-keep"

// Path2uuid extract uuid from path
func Path2uuid(fpath string) string {

	ext := path.Ext(fpath)                     // identify extension
	filename := strings.TrimSuffix(fpath, ext) // find filename
	uuid := path.Base(filename)                // implement basename cmd

	return uuid
}

// nodeDir returns root/aa/bb/cc/id; ok is false for an id that cannot name a
// node directory (too short or containing a path separator).
func nodeDir(root string, id string) (dir string, ok bool) {
	if root == "" || len(id) < 6 || strings.ContainsAny(id, "/\\\x00") {
		return "", false
	}
	return filepath.Join(root, id[0:2], id[2:4], id[4:6], id), true
}

// CachePath returns the cache node directory of id.
func CachePath(id string) (string, bool) {
	return nodeDir(conf.PATH_CACHE, id)
}

// Initialize find all *.data files for nodes and populate cache
// only call if global --is-cache=true
func Initialize() (err error) {

	if conf.PATH_CACHE == "" { // no PATH_CACHE set will stop
		logger.Infof("(cache) not initializing; not configured)")
		return
	}

	Pattern := fmt.Sprintf("%s/*/*/*/*/*.data", conf.PATH_CACHE)

	//debug
	logger.Infof("(cache->Initialize) listing files for Pattern: %s", Pattern)

	nodefiles, err := filepath.Glob(Pattern)

	if err != nil {
		logger.Errorf("(cache->Initialize) error reading %s (Error:%s)", Pattern, err.Error())
		return
	}
	entries := make(map[string]*Item)

	for _, file := range nodefiles {

		fileinfo, serr := os.Stat(file)
		if serr != nil {
			logger.Errorf("(cache->Initialize) error reading %s (Error:%s)", file, serr.Error())
			continue
		}

		var entry Item
		entry.UUID = Path2uuid(file)
		entry.Size = fileinfo.Size()
		entry.CreatedOn = fileinfo.ModTime()
		// the last access before the restart is unknown; the reaper counts the
		// TTL from the time the copy was written
		entry.Access = fileinfo.ModTime()

		logger.Infof("(cache->Initialize) added UUID %s, Size: %d, age(h): %f", entry.UUID, entry.Size, time.Since(entry.CreatedOn).Hours())

		entries[entry.UUID] = &entry
	}

	CacheMapLock.Lock()
	CacheMap = entries
	CacheMapLock.Unlock()
	return
}

// Add an entry to the Cache for ID
func Add(ID string, size int64) {

	now := time.Now()
	entry := &Item{UUID: ID, Size: size, CreatedOn: now, Access: now}

	CacheMapLock.Lock()
	defer CacheMapLock.Unlock()

	if CacheMap == nil {
		CacheMap = make(map[string]*Item)
	}
	CacheMap[ID] = entry

	logger.Infof("(Cache-->Add) added file: %s with size: %d", ID, size)
}

// Forget removes the entry for ID from the CacheMap and leaves the disk alone.
func Forget(ID string) {
	CacheMapLock.Lock()
	defer CacheMapLock.Unlock()
	delete(CacheMap, ID)
}

// Remove evicts the cached copy of node ID and its CacheMap entry. On disk it
// deletes the cache node directory PATH_CACHE/aa/bb/cc/ID and, in the data
// node directory PATH_DATA/aa/bb/cc/ID and its idx/ directory, the symlinks
// whose target lies inside that cache node directory. Regular files (e.g. the
// .bson sidecar), directories and other symlinks in the data node directory
// are never removed, and no symlink is followed while deleting. A cache node
// directory holding KeepMarker is left on disk.
func Remove(ID string) (err error) {
	// return immediately if system is not setup to be cache
	if conf.PATH_CACHE == "" {
		return
	}
	defer Forget(ID)

	cacheDir, ok := CachePath(ID)
	dataDir, ok2 := nodeDir(conf.PATH_DATA, ID)
	if !ok || !ok2 {
		return fmt.Errorf("(Cache-->Remove) invalid node id %q", ID)
	}
	cacheRoots := resolvedPaths(cacheDir)
	for _, d := range resolvedPaths(dataDir) {
		for _, c := range cacheRoots {
			if within(d, c) || within(c, d) {
				return fmt.Errorf("(Cache-->Remove) cache directory %s overlaps data directory %s, not removing", cacheDir, dataDir)
			}
		}
	}

	if _, serr := os.Lstat(filepath.Join(cacheDir, KeepMarker)); serr == nil {
		logger.Infof("(Cache-->Remove) keeping %s, it holds the data file of a copy node", cacheDir)
		return nil
	}

	// remove the links first: if this fails the copy stays usable
	if err = removeLinksInto(dataDir, cacheRoots); err != nil {
		return
	}
	idxDir := filepath.Join(dataDir, "idx")
	if fi, lerr := os.Lstat(idxDir); lerr == nil && fi.IsDir() { // a real directory, not a symlink to one
		if err = removeLinksInto(idxDir, cacheRoots); err != nil {
			return
		}
	}

	// os.RemoveAll removes symlinks inside cacheDir without following them
	if err = os.RemoveAll(cacheDir); err != nil {
		return fmt.Errorf("(Cache-->Remove) cannot remove %s: %s", cacheDir, err.Error())
	}
	logger.Infof("(Cache-->Remove) removed cached copy of %s", ID)
	return nil
}

// Keep marks the cache node directory of ID with KeepMarker so that Remove
// does not delete it, and drops the CacheMap entry.
func Keep(ID string) (err error) {
	Forget(ID)
	cacheDir, ok := CachePath(ID)
	if !ok {
		return fmt.Errorf("(Cache-->Keep) invalid node id %q", ID)
	}
	return os.WriteFile(filepath.Join(cacheDir, KeepMarker), nil, 0600)
}

// LinksInto reports whether p is a symlink whose target lies inside the cache
// node directory of ID.
func LinksInto(p string, ID string) bool {
	cacheDir, ok := CachePath(ID)
	if !ok {
		return false
	}
	return linkPointsInto(p, resolvedPaths(cacheDir))
}

// removeLinksInto removes the symlinks directly in dir that point into one of
// roots. A missing dir is not an error.
func removeLinksInto(dir string, roots []string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("(Cache-->Remove) cannot read %s: %s", dir, err.Error())
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if !linkPointsInto(p, roots) {
			continue
		}
		if err = os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("(Cache-->Remove) cannot remove symlink %s: %s", p, err.Error())
		}
	}
	return nil
}

// linkPointsInto reports whether p is a symlink whose target, as written or
// with all symlinks resolved, lies inside one of roots.
func linkPointsInto(p string, roots []string) bool {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(p)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(p), target)
	}
	for _, t := range resolvedPaths(filepath.Clean(target)) {
		for _, r := range roots {
			if within(t, r) {
				return true
			}
		}
	}
	return false
}

// resolvedPaths returns p and, if it exists and differs, p with all symlinks
// resolved.
func resolvedPaths(p string) []string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil && r != p {
		return []string{p, r}
	}
	return []string{p}
}

// within reports whether p is root or lies below it.
func within(p string, root string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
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
	logger.Debug(3, "(Cache-->Touch) lru for %s updated to %s", ID, entry.Access)
}
