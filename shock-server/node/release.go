package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

// s3Upload uploads the data file of a node to an S3 location (S3Upload);
// replaced in tests.
var s3Upload = S3Upload

// s3Download downloads the data file of a node from an S3 location for
// FMOpen (S3Download); replaced in tests.
var s3Download = S3Download

// releaseLink gives the data file its name in the cache dir when it is
// released (a hard link, then the data path is replaced by the symlink);
// replaced in tests (e.g. to fail with EXDEV and force the copy path).
var releaseLink = os.Link

// storedAt reports whether n has a location entry locID with stored=true.
func (n *Node) storedAt(locID string) bool {
	for _, loc := range n.Locations {
		if loc.ID == locID && loc.Stored {
			return true
		}
	}
	return false
}

// releaseRefusal returns why the data file of n must not be released, "" if
// it may be. See releaseLocalData.
func (n *Node) releaseRefusal() string {
	switch {
	case conf.PATH_CACHE == "":
		return "no cache_path"
	case n.File.Virtual:
		return "virtual node"
	case n.File.Checksum["md5"] == "":
		return "no md5"
	case !n.OwnsDataFile():
		return "the data file is not the node's own (copy/subset node or a kept file)"
	case !n.storedAt(conf.DEFAULT_LOCATION):
		return fmt.Sprintf("not stored at %s", conf.DEFAULT_LOCATION)
	case !n.refetchable():
		return "not refetchable (no stored persistent S3 or Azure location that FMOpen reaches)"
	case cache.Pinned(n.Id):
		return "cache dir pinned for a copy node"
	case n.HasFileLock():
		return "file lock held (upload in progress)"
	}
	for name := range n.Indexes {
		if n.HasIndexLock(name) {
			return fmt.Sprintf("index %s is being built", name)
		}
	}
	fi, err := os.Lstat(n.ownDataPath())
	if err != nil {
		return "no data file: " + err.Error()
	}
	if !fi.Mode().IsRegular() {
		return "the data file is not a regular file (already a cached copy, or a link)"
	}
	if n.File.Size != fi.Size() {
		return fmt.Sprintf("the data file has %d bytes, the node %d", fi.Size(), n.File.Size)
	}
	return ""
}

// releaseLocalData turns the data file of n, stored and verified at
// conf.DEFAULT_LOCATION, into a cached copy: the file moves to
// PATH_CACHE/aa/bb/cc/<id>/<id>.data, PATH_DATA/aa/bb/cc/<id>/<id>.data
// becomes a symlink to it, and it is registered with cache.Add, which is the
// state FMOpen/handleDataFile leaves after a download. From then on the cache
// reaper may evict it (cacheEvictionGuard) and FMOpen downloads it again.
// Index files stay where they are.
//
// The caller holds the node lock. Nothing is done (logged at Debug) unless
// [Cache] auto_upload_release is on and releaseRefusal finds no reason
// against it, or (logged as error) if moving fails; the data file is then
// left in place. The node is marked in transit meanwhile, so the cache
// reaper and downloads keep away.
//
// See moveToCache for the move itself and why every intermediate state is
// safe.
func releaseLocalData(n *Node) (released bool) {
	if !conf.AUTO_UPLOAD_RELEASE {
		return false
	}
	if why := n.releaseRefusal(); why != "" {
		logger.Debug(2, "(releaseLocalData) keeping the data file of %s: %s", n.Id, why)
		return false
	}

	TransitMapMutex.Lock()
	if n.CheckTransit() {
		TransitMapMutex.Unlock()
		logger.Debug(2, "(releaseLocalData) keeping the data file of %s: node in transit", n.Id)
		return false
	}
	n.SetInTransit()
	TransitMapMutex.Unlock()
	defer n.UnSetInTransitLocked()

	size, err := moveToCache(n.Id)
	if err != nil {
		logger.Errorf("(releaseLocalData) data file of %s not released: %s", n.Id, err.Error())
		return false
	}
	cache.Add(n.Id, size)
	logger.Infof("(releaseLocalData) data file of %s released to the cache (stored at %s)", n.Id, conf.DEFAULT_LOCATION)
	return true
}

// moveToCache moves the regular file PATH_DATA/.../<id>/<id>.data to
// PATH_CACHE/.../<id>/<id>.data and leaves an absolute symlink to it at the
// old path (as handleDataFile does).
//
// On one device the file gets its cache name by a hard link (a rename that
// keeps the old name); across devices, or where hard links fail, it is copied
// to a temporary name in the cache dir, synced, its size checked, and
// renamed to the cache name. Only then is the data file replaced by the
// symlink, in one rename. So the data path always holds the complete file
// (first the real file, then the link to the complete cache file) and is
// never missing, also not for readers that do not go through FMOpen; a crash
// leaves at worst an extra name or a temporary file in the cache dir, and a
// leftover cache file is replaced on the next attempt. On error the data
// file is in place and the cache name, if created, removed.
func moveToCache(id string) (size int64, err error) {
	dataFile := filepath.Join(uuid2Path(id), id+".data")
	cacheDir := uuid2CachePath(id)
	cacheFile := filepath.Join(cacheDir, id+".data")

	fi, err := os.Lstat(dataFile)
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", dataFile)
	}
	size = fi.Size()
	if err = os.MkdirAll(cacheDir, 0700); err != nil {
		return 0, fmt.Errorf("cannot create cache dir: %w", err)
	}

	// a cache file left by an earlier attempt (crash): the data file wins
	if cfi, lerr := os.Lstat(cacheFile); lerr == nil && !cfi.IsDir() {
		if err = os.Remove(cacheFile); err != nil {
			return 0, fmt.Errorf("cannot remove leftover %s: %w", cacheFile, err)
		}
	}

	if lerr := releaseLink(dataFile, cacheFile); lerr != nil {
		if errors.Is(lerr, syscall.EXDEV) {
			logger.Debug(2, "(releaseLocalData) %s: data and cache dir on different devices, copying", id)
		} else {
			logger.Debug(2, "(releaseLocalData) %s: hard link failed (%s), copying", id, lerr.Error())
		}
		if err = copyToCache(dataFile, cacheDir, cacheFile, size); err != nil {
			return 0, err
		}
	}

	// replace the data file by the link in one step
	tmpLink := filepath.Join(filepath.Dir(dataFile), "."+id+".data.release-link")
	os.Remove(tmpLink)
	if err = os.Symlink(cacheFile, tmpLink); err != nil {
		os.Remove(cacheFile)
		return 0, fmt.Errorf("cannot create link %s: %w", tmpLink, err)
	}
	if err = os.Rename(tmpLink, dataFile); err != nil {
		os.Remove(tmpLink)
		os.Remove(cacheFile)
		return 0, fmt.Errorf("cannot replace %s by a link to %s: %w", dataFile, cacheFile, err)
	}
	return size, nil
}

// copyToCache copies src (size bytes) to a temporary file in cacheDir,
// syncs it, checks its size and renames it to dst.
func copyToCache(src string, cacheDir string, dst string, size int64) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	// not named *.data: cache.Initialize must not take it for a copy
	tmp, err := os.CreateTemp(cacheDir, ".release-*.tmp")
	if err != nil {
		return fmt.Errorf("cannot create temporary file in %s: %w", cacheDir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	n, err := io.Copy(tmp, in)
	if err != nil {
		return fmt.Errorf("copying %s to %s: %w", src, tmpName, err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("syncing %s: %w", tmpName, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", tmpName, err)
	}
	fi, err := os.Stat(tmpName)
	if err != nil {
		return err
	}
	if n != size || fi.Size() != size {
		return fmt.Errorf("copy %s of %s has %d bytes (copied %d), expected %d", tmpName, src, fi.Size(), n, size)
	}
	if err = os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("cannot rename %s to %s: %w", tmpName, dst, err)
	}
	return nil
}
