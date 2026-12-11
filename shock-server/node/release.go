package node

import (
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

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

// s3Verify confirms that the object of a node exists at an S3 location with
// the node's size and content (S3Verify: a HEAD request, the ETag compared
// with the one computed from the content); replaced in tests.
var s3Verify = S3Verify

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
// it may be. transient is true if the reason may go away by itself (a file
// or index lock); the release is then tried again later (retryRelease).
// See releaseLocalData.
func (n *Node) releaseRefusal() (why string, transient bool) {
	switch {
	case conf.PATH_CACHE == "":
		return "no cache_path", false
	case n.File.Virtual:
		return "virtual node", false
	case n.File.Checksum["md5"] == "":
		return "no md5", false
	case !n.OwnsDataFile():
		return "the data file is not the node's own (copy/subset node or a kept file)", false
	case !n.storedAt(conf.DEFAULT_LOCATION):
		return fmt.Sprintf("not stored at %s", conf.DEFAULT_LOCATION), false
	case !n.refetchable():
		return "not refetchable (no stored persistent S3 or Azure location that FMOpen reaches)", false
	case cache.Pinned(n.Id):
		return "cache dir pinned for a copy node", false
	case n.HasFileLock():
		return "file lock held (upload in progress)", true
	}
	for name := range n.Indexes {
		if n.HasIndexLock(name) {
			return fmt.Sprintf("index %s is being built", name), true
		}
	}
	fi, err := os.Lstat(n.ownDataPath())
	if err != nil {
		return "no data file: " + err.Error(), false
	}
	if !fi.Mode().IsRegular() {
		return "the data file is not a regular file (already a cached copy, or a link)", false
	}
	if n.File.Size != fi.Size() {
		return fmt.Sprintf("the data file has %d bytes, the node %d", fi.Size(), n.File.Size), false
	}
	return "", false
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
// against it, or (logged at Info) unless s3Verify confirms right before the
// move that the object at DEFAULT_LOCATION exists with the node's size and
// content (the stored flag may also have been set through the locations
// API), or (logged as error) if moving fails; the data file is then left in
// place. After a release the ETag s3Verify confirmed is recorded in the
// location entry of DEFAULT_LOCATION of n (not saved here; see release),
// which the eviction guard compares with the object's (evictionS3Refusal). retry
// reports a refusal for a transient reason (file or index lock, node in
// transit, object not confirmed), see retryRelease. failed reports that
// moving the file failed (e.g. no space in the cache, a failed copy): not
// retried soon, but not final either, so the node keeps the mark of the
// recovery sweep (release). The node is marked in transit meanwhile, so
// the cache reaper and downloads keep away.
//
// See moveToCache for the move itself and why every intermediate state is
// safe.
func releaseLocalData(n *Node) (released bool, retry bool, failed bool) {
	if !conf.AUTO_UPLOAD_RELEASE {
		return false, false, false
	}
	if why, transient := n.releaseRefusal(); why != "" {
		logger.Debug(2, "(releaseLocalData) keeping the data file of %s: %s", n.Id, why)
		return false, transient, false
	}
	loc, ok := conf.LocationsMap[conf.DEFAULT_LOCATION]
	if !ok || loc == nil || loc.Type != "S3" {
		logger.Infof("(releaseLocalData) keeping the data file of %s: %s is not an S3 location", n.Id, conf.DEFAULT_LOCATION)
		return false, false, false
	}
	// may be a network error: transient
	verified, etag := s3Verify(n.Id, n, loc)
	if !verified {
		logger.Infof("(releaseLocalData) keeping the data file of %s: the object at %s could not be confirmed (S3Verify: exists with %d bytes and the ETag of the content)", n.Id, conf.DEFAULT_LOCATION, n.File.Size)
		return false, true, false
	}

	TransitMapMutex.Lock()
	if n.CheckTransit() {
		TransitMapMutex.Unlock()
		logger.Debug(2, "(releaseLocalData) keeping the data file of %s: node in transit", n.Id)
		return false, true, false
	}
	n.SetInTransit()
	TransitMapMutex.Unlock()
	defer n.UnSetInTransitLocked()

	size, err := moveToCache(n.Id, n.File.Checksum["md5"])
	if err != nil {
		logger.Errorf("(releaseLocalData) data file of %s not released: %s", n.Id, err.Error())
		return false, false, true
	}
	cache.Add(n.Id, size)
	for i := range n.Locations {
		if n.Locations[i].ID == conf.DEFAULT_LOCATION {
			n.Locations[i].ETag = etag
		}
	}
	logger.Infof("(releaseLocalData) data file of %s released to the cache (stored at %s, ETag %s)", n.Id, conf.DEFAULT_LOCATION, etag)
	return true, false, false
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
// never missing, also not for readers that do not go through FMOpen. A crash
// leaves at worst an extra name (the hard link or the complete renamed copy)
// or a temporary file in the cache dir. The next release attempt of the node
// (if it is queued again) first removes its temporary files, then takes a
// leftover cache file that is the data file itself (the hard link) or has its
// size and the md5 md5sum of the node (the copy) as the finished link or copy
// and only replaces the data file by the link; any other leftover is removed
// and the file linked or copied again. The cache file gets the current time as mtime, so
// that cache.Initialize does not take a released file for an old copy. On
// error the data file is in place and the cache name, if created, removed.
func moveToCache(id string, md5sum string) (size int64, err error) {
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

	// temporary files of an earlier attempt (crash during copyToCache)
	if tmps, gerr := filepath.Glob(filepath.Join(cacheDir, ".release-*.tmp")); gerr == nil {
		for _, tmp := range tmps {
			if rerr := os.Remove(tmp); rerr != nil {
				logger.Errorf("(releaseLocalData) cannot remove leftover %s: %s", tmp, rerr.Error())
			}
		}
	}

	// a cache file left by an earlier attempt (crash after the link or the
	// copy, before the data file was replaced): complete if it is the data
	// file (hard link) or has its size and the node's md5 (copy)
	leftover := false
	if cfi, lerr := os.Lstat(cacheFile); lerr == nil && !cfi.IsDir() {
		if cfi.Mode().IsRegular() && (os.SameFile(fi, cfi) || (cfi.Size() == size && md5sum != "" && fileMD5(cacheFile) == md5sum)) {
			leftover = true
			logger.Infof("(releaseLocalData) %s: completing the release with the leftover %s", id, cacheFile)
		} else if err = os.Remove(cacheFile); err != nil {
			return 0, fmt.Errorf("cannot remove leftover %s: %w", cacheFile, err)
		}
	}

	if !leftover {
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
	}

	// a hard link keeps the mtime of the upload; cache.Initialize ages
	// copies by mtime
	now := time.Now()
	if err = os.Chtimes(cacheFile, now, now); err != nil {
		os.Remove(cacheFile)
		return 0, fmt.Errorf("cannot set the mtime of %s: %w", cacheFile, err)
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

// fileMD5 returns the md5 of the file path as hex, "" if it cannot be read.
func fileMD5(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := md5.New()
	if _, err = io.Copy(h, f); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
