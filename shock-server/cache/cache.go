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

// initDone is closed when Initialize has run for the first time
// (Initialized).
var (
	initDone     = make(chan struct{})
	initDoneOnce sync.Once
)

// Initialized returns a channel that is closed once Initialize has returned
// for the first time (also with an error or without a cache_path). Until
// then a cache.Add may be overwritten by the CacheMap Initialize builds.
func Initialized() <-chan struct{} { return initDone }

// Initialize find all *.data files for nodes and populate cache
// only call if global --is-cache=true
func Initialize() (err error) {
	defer initDoneOnce.Do(func() { close(initDone) })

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

// dirs returns the cache and data node directories of ID, the cache node
// directory with and without symlinks resolved, and an error if ID is invalid
// or the two directories overlap.
func dirs(fn string, ID string) (cacheDir, dataDir string, cacheRoots []string, err error) {
	var ok, ok2 bool
	cacheDir, ok = CachePath(ID)
	dataDir, ok2 = nodeDir(conf.PATH_DATA, ID)
	if !ok || !ok2 {
		err = fmt.Errorf("(Cache-->%s) invalid node id %q", fn, ID)
		return
	}
	cacheRoots = resolvedPaths(cacheDir)
	for _, d := range resolvedPaths(dataDir) {
		for _, c := range cacheRoots {
			if within(d, c) || within(c, d) {
				err = fmt.Errorf("(Cache-->%s) cache directory %s overlaps data directory %s, not removing", fn, cacheDir, dataDir)
				return
			}
		}
	}
	return
}

// Pinned reports whether the cache node directory of ID holds KeepMarker.
func Pinned(ID string) bool {
	cacheDir, ok := CachePath(ID)
	if !ok {
		return false
	}
	_, err := os.Lstat(filepath.Join(cacheDir, KeepMarker))
	return err == nil
}

// IsCachedCopy reports whether the data file PATH_DATA/aa/bb/cc/ID/ID.data
// is a symlink into the cache node directory of ID, i.e. whether the node's
// data is a cached copy at all.
func IsCachedCopy(ID string) bool {
	dataDir, ok := nodeDir(conf.PATH_DATA, ID)
	if !ok {
		return false
	}
	return LinksInto(filepath.Join(dataDir, ID+".data"), ID)
}

// Evict removes the cached copy of the data file of node ID; the cache
// reaper calls it with the node reserved. The rule:
//   - only if PATH_DATA/aa/bb/cc/ID/ID.data is a symlink into the cache node
//     directory PATH_CACHE/aa/bb/cc/ID; otherwise (missing, a regular file,
//     a link elsewhere) ID is not a cached copy and nothing is deleted;
//   - a pinned cache node directory (KeepMarker) is not touched;
//   - it deletes that symlink, then the file ID.data in the cache node
//     directory. Nothing else in the data node directory goes (not the
//     .bson sidecar even if it is a symlink, not idx/, no regular file), and
//     idx/ in the cache node directory stays as well, because the downloads
//     (S3Download, ShockDownload) restore only the data file;
//   - the cache node directory is then removed only if it is empty, or
//     holds nothing but an empty idx/ directory that the data node directory
//     does not link to (os.Remove, never recursive).
//
// The CacheMap entry of ID is dropped in every case. evicted reports whether
// the data file was removed.
func Evict(ID string) (evicted bool, err error) {
	if conf.PATH_CACHE == "" {
		return
	}
	defer Forget(ID)

	cacheDir, dataDir, cacheRoots, err := dirs("Evict", ID)
	if err != nil {
		return
	}
	if Pinned(ID) {
		logger.Infof("(Cache-->Evict) keeping %s, it is pinned", cacheDir)
		return
	}
	dataLink := filepath.Join(dataDir, ID+".data")
	if !linkPointsInto(dataLink, cacheRoots) {
		logger.Infof("(Cache-->Evict) %s is not a link into %s, not a cached copy", dataLink, cacheDir)
		return
	}

	// remove the link first: if this fails the copy stays usable
	if err = os.Remove(dataLink); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("(Cache-->Evict) cannot remove symlink %s: %s", dataLink, err.Error())
	}
	evicted = true
	cacheFile := filepath.Join(cacheDir, ID+".data")
	if fi, lerr := os.Lstat(cacheFile); lerr == nil && !fi.IsDir() {
		if err = os.Remove(cacheFile); err != nil && !os.IsNotExist(err) {
			return evicted, fmt.Errorf("(Cache-->Evict) cannot remove %s: %s", cacheFile, err.Error())
		}
	}
	err = nil

	// prune directories that are empty now; os.Remove fails on anything else
	if !linkPointsInto(filepath.Join(dataDir, "idx"), cacheRoots) {
		cacheIdx := filepath.Join(cacheDir, "idx")
		if fi, lerr := os.Lstat(cacheIdx); lerr == nil && fi.IsDir() {
			_ = os.Remove(cacheIdx)
		}
	}
	if rerr := os.Remove(cacheDir); rerr != nil && !os.IsNotExist(rerr) {
		logger.Debug(2, "(Cache-->Evict) leaving %s: %s", cacheDir, rerr.Error())
	}
	logger.Infof("(Cache-->Evict) evicted cached copy of %s", ID)
	return
}

// Remove deletes the cache node directory PATH_CACHE/aa/bb/cc/ID of a deleted
// node, with everything in it (symlinks inside are not followed), and its
// CacheMap entry. It refuses while the data node directory still exists,
// and leaves a pinned directory (KeepMarker) alone.
func Remove(ID string) (err error) {
	// return immediately if system is not setup to be cache
	if conf.PATH_CACHE == "" {
		return
	}
	defer Forget(ID)

	cacheDir, dataDir, _, err := dirs("Remove", ID)
	if err != nil {
		return
	}
	if _, lerr := os.Lstat(dataDir); !os.IsNotExist(lerr) {
		return fmt.Errorf("(Cache-->Remove) data directory %s still exists, not removing %s", dataDir, cacheDir)
	}
	if Pinned(ID) {
		logger.Infof("(Cache-->Remove) keeping %s, it holds the data file of a copy node", cacheDir)
		return nil
	}
	if err = os.RemoveAll(cacheDir); err != nil {
		return fmt.Errorf("(Cache-->Remove) cannot remove %s: %s", cacheDir, err.Error())
	}
	logger.Infof("(Cache-->Remove) removed cache directory of %s", ID)
	return nil
}

// Pin pins the cache node directory of ID with KeepMarker so that neither
// Remove nor Evict deletes it and no download replaces its data file, and
// drops the CacheMap entry. The marker is created exclusively: an existing
// marker is left as it is and newly is false, so that a caller undoing its
// own work unpins only a pin it wrote (Unpin only if newly).
func Pin(ID string) (newly bool, err error) {
	Forget(ID)
	cacheDir, ok := CachePath(ID)
	if !ok {
		return false, fmt.Errorf("(Cache-->Pin) invalid node id %q", ID)
	}
	f, err := os.OpenFile(filepath.Join(cacheDir, KeepMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("(Cache-->Pin) %s", err.Error())
	}
	if err = f.Close(); err != nil {
		// the marker exists, which is all that matters
		logger.Errorf("(Cache-->Pin) closing marker of %s: %s", ID, err.Error())
	}
	return true, nil
}

// Keep is Pin without the report whether the pin is new.
func Keep(ID string) error {
	_, err := Pin(ID)
	return err
}

// Unpin removes the KeepMarker of ID; only for a pin the caller wrote itself
// (Pin reported newly), e.g. Node.Delete undoing an aborted takeover. A
// missing marker is not an error.
func Unpin(ID string) error {
	cacheDir, ok := CachePath(ID)
	if !ok {
		return fmt.Errorf("(Cache-->Unpin) invalid node id %q", ID)
	}
	if err := os.Remove(filepath.Join(cacheDir, KeepMarker)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("(Cache-->Unpin) %s", err.Error())
	}
	return nil
}

// HoldsData reports whether the cache node directory of ID contains an entry
// named *.data (file, symlink or anything else), e.g. a data file that a copy
// node links to. It errs on the safe side: for an invalid ID or a directory
// that cannot be read it reports true; a missing directory holds nothing.
func HoldsData(ID string) bool {
	cacheDir, ok := CachePath(ID)
	if !ok {
		return true
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return !os.IsNotExist(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".data") {
			return true
		}
	}
	return false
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
