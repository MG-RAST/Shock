package node

import (
	"archive/zip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

// Restore on demand from the node archive (see nodearchive.go). A reader
// that needs an index file (idx/<path>) or the subset index <id>.subset.idx
// of a node asks for its path through IndexFile, SubsetIndexFile,
// EnsureIndexFiles, EnsureBamIndex or restoreSourceFiles. If the file is
// missing and the node's record in NodeArchives shows an uploaded archive
// at a location that is still configured with type S3 and the same bucket
// and URL, <id>.node.zip is downloaded into PATH_DATA/temp, checked against
// the size and sha256 of the record, and its index files and subset index
// that are missing locally are unpacked (unpackNodeArchive). <id>.bson is
// never unpacked (MongoDB holds the node), nor the data file (FMOpen fetches
// that). Otherwise, and if the restore fails (logged), the reader goes on as
// before and gets the error it got before for a missing file. No node lock
// is taken: one restore per node runs at a time (restoreArchiveFiles), and
// files are put in place without replacing anything.

// archiveRestoreMaxEntries is the most entries a node archive may have to be
// unpacked.
const archiveRestoreMaxEntries = 10000

// restoredMax is how many nodes restoredArchives remembers; it starts again
// empty when that is reached.
const restoredMax = 10000

// restoreDownloadTimeout bounds the download of a node archive for a
// restore: the request that needs the file waits for it.
var restoreDownloadTimeout = 2 * time.Minute

// restoreRetryAfter is how long no restore is tried again for a node after
// one that did not bring back all the files asked for (no archive, failed
// download, not the recorded archive, file not in it).
var restoreRetryAfter = 5 * time.Minute

// s3DownloadArchive downloads a node archive into path (s3DownloadObject,
// stopped after timeout); replaced in tests.
var s3DownloadArchive = func(name string, path string, lc *conf.LocationConfig, timeout time.Duration) (string, error) {
	return s3DownloadObject(name, path, lc, timeout)
}

// errArchiveNotThere: the object of a recorded node archive is not at its
// location, or is not the archive of the record (size, sha256).
var errArchiveNotThere = errors.New("the recorded archive is not at the location")

var (
	// restoreMu guards restoring, restoredArchives and restoreNotBefore.
	restoreMu sync.Mutex
	// restoring holds, per node id, a channel closed when the running
	// restore of the node ends.
	restoring = map[string]chan struct{}{}
	// restoredArchives holds, per node id, the archive this process has
	// downloaded last for the node: its sha256 and the names of its entries.
	// An archive is not downloaded again for files it does not hold.
	restoredArchives = map[string]restoredArchive{}
	// restoreNotBefore holds, per node id, the time before which no restore
	// is tried again (restoreRetryAfter).
	restoreNotBefore = map[string]time.Time{}
)

type restoredArchive struct {
	sha256 string
	names  map[string]bool
}

// subsetIndexPath is the path of the subset index of node id.
func subsetIndexPath(id string) string {
	return getPath(id) + "/" + id + ".subset.idx"
}

// missingFiles returns the paths that do not exist (Lstat).
func missingFiles(paths []string) (missing []string) {
	for _, p := range paths {
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, p)
		}
	}
	return missing
}

// archiveEntryName returns the name in the node archive of node id of the
// file at path p: <id>.subset.idx or idx/<path>, "" for any other path.
func archiveEntryName(id string, p string) string {
	if p == subsetIndexPath(id) {
		return id + ".subset.idx"
	}
	rel, err := filepath.Rel(getIndexPath(id), p)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return "idx/" + filepath.ToSlash(rel)
}

// restoreArchiveFiles restores the files of paths (in the node directory of
// node id) that are missing from the node archive of id, if node archives
// are on and there is one (see above). Only files of allowed are unpacked:
// the files the node has now, so that a file deleted since the upload (a
// deleted index) does not come back. One restore per node runs at a time: a
// caller that finds one running waits for it to end and then looks again.
// After a restore that did not bring back all of paths, none is tried for
// the node for restoreRetryAfter. A failure is logged; the caller then opens
// its file as before.
func restoreArchiveFiles(id string, allowed []string, paths ...string) {
	restoreFiles(id, allowed, paths, false)
}

// restoreFiles is restoreArchiveFiles for a request (forWorker false) or for
// the archive worker (forWorker true: the pause after a restore that left
// files missing does not apply, and the download may take
// archiveScriptTimeout). err is the error of the restore, also returned (and
// not only logged) so that the worker can tell why files are still missing.
func restoreFiles(id string, allowed []string, paths []string, forWorker bool) (err error) {
	if len(missingFiles(paths)) == 0 || !archiveEnabled() {
		return nil
	}
	var ch chan struct{}
	for {
		restoreMu.Lock()
		if until, wait := restoreNotBefore[id]; wait && !forWorker && time.Now().Before(until) {
			restoreMu.Unlock()
			return nil
		}
		running, busy := restoring[id]
		if !busy {
			ch = make(chan struct{})
			restoring[id] = ch
			restoreMu.Unlock()
			break
		}
		restoreMu.Unlock()
		<-running
		if len(missingFiles(paths)) == 0 {
			return nil
		}
	}
	defer func() {
		restoreMu.Lock()
		delete(restoring, id)
		if len(missingFiles(paths)) > 0 {
			if len(restoreNotBefore) >= restoredMax {
				restoreNotBefore = map[string]time.Time{}
			}
			restoreNotBefore[id] = time.Now().Add(restoreRetryAfter)
		} else {
			delete(restoreNotBefore, id)
		}
		restoreMu.Unlock()
		close(ch)
	}()
	// a restore that ended right before may have put them back
	missing := missingFiles(paths)
	if len(missing) == 0 {
		return nil
	}
	// by entry name: the index directory may be a symlink into the cache
	want := map[string]bool{}
	for _, p := range append(append([]string{}, allowed...), paths...) {
		if name := archiveEntryName(id, p); name != "" {
			want[name] = true
		}
	}
	timeout := restoreDownloadTimeout
	if forWorker {
		timeout = archiveScriptTimeout
	}
	restored, unpacked, err := restoreNodeArchive(id, missing, want, timeout)
	if err != nil {
		naErrorf("(NodeArchive) node %s: %s missing locally, not restored from the archive %s: %s", id, strings.Join(missing, ", "), archiveObjectName(id), err.Error())
		return err
	}
	if restored > 0 {
		naInfof("(NodeArchive) node %s: restored %d file(s) from the archive %s", id, restored, archiveObjectName(id))
	}
	if still := missingFiles(missing); unpacked && len(still) > 0 {
		naErrorf("(NodeArchive) node %s: %s missing locally and not restored from the archive %s (not in it, or its place in the node directory cannot be used)", id, strings.Join(still, ", "), archiveObjectName(id))
	}
	return nil
}

// restoreNodeArchive downloads the archive of node id and unpacks it
// (unpackNodeArchive) if the record of id shows an uploaded archive at a
// location still configured with type S3 and the bucket and URL of the
// upload, and this process has not unpacked that archive before without
// missing (the files missing locally) among its entries. Otherwise it does
// nothing (restored 0, no error). The download goes to a temporary file in
// PATH_DATA/temp, removed in any case; an archive whose size or sha256 is not
// the one of the record is an error and nothing is unpacked. unpacked
// reports that the archive was downloaded and read.
func restoreNodeArchive(id string, missing []string, want map[string]bool, timeout time.Duration) (restored int, unpacked bool, err error) {
	r, err := arStore.get(id)
	if err != nil {
		return 0, false, fmt.Errorf("cannot read the record: %w", err)
	}
	if r == nil || r.UploadedAt == nil {
		logger.Debug(2, "(NodeArchive) node %s: no archive uploaded, nothing to restore", id)
		return 0, false, nil
	}
	lc, ok := conf.LocationsMap[r.Location]
	if !ok || lc == nil || lc.Type != "S3" {
		logger.Debug(2, "(NodeArchive) node %s: the archive location %q is not configured with type S3, nothing restored", id, r.Location)
		return 0, false, nil
	}
	if bucket, url := s3Address(lc); bucket != r.Bucket || url != r.URL {
		logger.Debug(2, "(NodeArchive) node %s: the location %s now has another bucket or URL than the archive upload, nothing restored", id, r.Location)
		return 0, false, nil
	}
	restoreMu.Lock()
	known, seen := restoredArchives[id]
	restoreMu.Unlock()
	if seen && known.sha256 == r.Sha256 {
		inArchive := false
		for _, p := range missing {
			if known.names[archiveEntryName(id, p)] {
				inArchive = true
			}
		}
		if !inArchive {
			logger.Debug(2, "(NodeArchive) node %s: the archive (sha256 %s) does not hold the missing files", id, r.Sha256)
			return 0, false, nil
		}
	}

	tempDir := filepath.Join(conf.PATH_DATA, "temp")
	if err = os.MkdirAll(tempDir, 0700); err != nil {
		return 0, false, err
	}
	f, err := os.CreateTemp(tempDir, "node-restore-*.zip")
	if err != nil {
		return 0, false, err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)
	if _, err = s3DownloadArchive(archiveObjectName(id), path, lc, timeout); err != nil {
		if msg := err.Error(); strings.Contains(msg, "(404)") || strings.Contains(msg, "NoSuchKey") {
			err = fmt.Errorf("%w: %w", errArchiveNotThere, err)
		}
		return 0, false, fmt.Errorf("download from %s: %w", r.Location, err)
	}
	if err = checkArchiveFile(path, r.Size, r.Sha256); err != nil {
		return 0, false, fmt.Errorf("%w: %w", errArchiveNotThere, err)
	}
	restored, names, err := unpackNodeArchive(id, path, want)
	if names != nil {
		restoreMu.Lock()
		if len(restoredArchives) >= restoredMax {
			restoredArchives = map[string]restoredArchive{}
		}
		restoredArchives[id] = restoredArchive{sha256: r.Sha256, names: names}
		restoreMu.Unlock()
	}
	return restored, names != nil, err
}

// checkArchiveFile checks that the file at path has size bytes and the
// sha256 (hex) sum.
func checkArchiveFile(path string, size int64, sum string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); n != size || got != sum {
		return fmt.Errorf("the downloaded archive (%d bytes, sha256 %s) is not the one recorded (%d bytes, sha256 %s), nothing unpacked", n, got, size, sum)
	}
	return nil
}

// restoreTarget returns where entry name of the node archive of node id is
// unpacked to: <id>.subset.idx into the node directory, idx/<rel> into the
// index directory (archiveIdxDir, created if there is none) if rel is a
// relative path of non-empty components other than "." and "..", without a
// backslash. Directories on the way below the index directory are created;
// one that exists as anything but a directory refuses the entry, so no
// symlink is followed. ok is false for any other name (also <id>.bson and
// the files of other nodes) and for a refused entry.
func restoreTarget(id string, name string) (target string, ok bool, err error) {
	if name == id+".subset.idx" {
		dir := getPath(id)
		if fi, lerr := os.Lstat(dir); lerr != nil || !fi.IsDir() {
			return "", false, nil
		}
		return filepath.Join(dir, name), true, nil
	}
	rel, isIdx := strings.CutPrefix(name, "idx/")
	if !isIdx || rel == "" || strings.Contains(rel, "\\") {
		return "", false, nil
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", false, nil
		}
	}
	dir, err := archiveIdxDir(id)
	if err != nil {
		return "", false, err
	}
	if dir == "" {
		dir = getIndexPath(id)
		if _, lerr := os.Lstat(dir); !errors.Is(lerr, fs.ErrNotExist) {
			// idx is something else than a directory or the node's cache idx
			return "", false, nil
		}
		if fi, lerr := os.Lstat(getPath(id)); lerr != nil || !fi.IsDir() {
			return "", false, nil
		}
		if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", false, err
		}
	}
	for _, p := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, p)
		fi, lerr := os.Lstat(dir)
		if errors.Is(lerr, fs.ErrNotExist) {
			if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", false, err
			}
			if fi, lerr = os.Lstat(dir); lerr != nil {
				return "", false, lerr
			}
		} else if lerr != nil {
			return "", false, lerr
		}
		if !fi.IsDir() {
			return "", false, nil
		}
	}
	return filepath.Join(dir, parts[len(parts)-1]), true, nil
}

// unpackNodeArchive unpacks the zip at path, the node archive of node id:
// only the regular files whose names restoreTarget accepts, and each only if
// nothing exists at its target. An entry is written to a temporary file in
// the target's directory and then linked to its target, which fails if the
// target was created meanwhile: no local file is ever replaced. An archive
// with more than archiveRestoreMaxEntries entries is refused (nothing
// unpacked); the bytes written are limited to [Runtime] max_unpack_bytes
// (none if 0): the entry that passes it is removed and the unpacking stops
// with an error. restored counts the files written; names lists the names
// of all entries (nil if the archive could not be read). With want not nil,
// only the entries whose name is in want are unpacked.
func unpackNodeArchive(id string, path string, want map[string]bool) (restored int, names map[string]bool, err error) {
	zr, err := zip.OpenReader(path)
	if errors.Is(err, zip.ErrInsecurePath) && zr != nil {
		// (GODEBUG zipinsecurepath=0) such names are skipped below
		err = nil
	}
	if err != nil {
		return 0, nil, err
	}
	defer zr.Close()
	if len(zr.File) > archiveRestoreMaxEntries {
		return 0, nil, fmt.Errorf("the archive has %d entries, more than %d, nothing unpacked", len(zr.File), archiveRestoreMaxEntries)
	}
	names = map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	var written int64
	for _, f := range zr.File {
		if !f.Mode().IsRegular() {
			continue
		}
		target, ok, terr := restoreTarget(id, f.Name)
		if terr != nil {
			return restored, names, fmt.Errorf("%s: %w", f.Name, terr)
		}
		if !ok || (want != nil && !want[f.Name]) {
			continue
		}
		budget := int64(-1)
		if conf.MAX_UNPACK_BYTES > 0 {
			budget = int64(conf.MAX_UNPACK_BYTES) - written
		}
		n, put, perr := restoreEntry(f, target, budget)
		written += n
		if perr != nil {
			return restored, names, fmt.Errorf("%s: %w", f.Name, perr)
		}
		if put {
			restored++
		}
	}
	return restored, names, nil
}

// restoreEntry writes the zip entry f to target if nothing exists there (see
// unpackNodeArchive), at most budget bytes (no limit if negative). n is the
// number of bytes written, put whether target was created.
func restoreEntry(f *zip.File, target string, budget int64) (n int64, put bool, err error) {
	if _, err = os.Lstat(target); err == nil {
		return 0, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, false, err
	}
	rc, err := f.Open()
	if err != nil {
		return 0, false, err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target), ".restore-*.tmp")
	if err != nil {
		return 0, false, err
	}
	defer os.Remove(tmp.Name())
	var src io.Reader = rc
	if budget >= 0 {
		src = io.LimitReader(rc, budget+1)
	}
	n, err = io.Copy(tmp, src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, false, err
	}
	if budget >= 0 && n > budget {
		return n, false, fmt.Errorf("the restore writes more than %d bytes (limit max_unpack_bytes), stopped", conf.MAX_UNPACK_BYTES)
	}
	if err = os.Link(tmp.Name(), target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return n, false, nil
		}
		return n, false, err
	}
	return n, true, nil
}

// hasIndexFile reports whether index name of the node has a file of its own
// at <idx>/<name>.idx: the node has the index, it is not virtual (size) and
// not bai (see EnsureBamIndex), and it is not being built.
func (node *Node) hasIndexFile(name string) bool {
	info, ok := node.Indexes[name]
	if !ok || info == nil || index.Has(name) || name == "bai" {
		return false
	}
	return locker.IndexLockMgr.Get(node.Id, name) == nil
}

// indexFilePaths returns the paths of the files of the node's indexes
// (hasIndexFile).
func (node *Node) indexFilePaths() (paths []string) {
	for name := range node.Indexes {
		if node.hasIndexFile(name) {
			paths = append(paths, node.IndexPath()+"/"+name+".idx")
		}
	}
	return paths
}

// archiveFiles returns the paths of the files that the node archive of the
// node holds for it as the node is now: the files of its indexes
// (hasIndexFile), the bai index next to its own data file, and the subset
// index of a subset node.
func (node *Node) archiveFiles() (paths []string) {
	paths = node.indexFilePaths()
	if _, ok := node.Indexes["bai"]; ok && locker.IndexLockMgr.Get(node.Id, "bai") == nil {
		if owner, external := dataOwner(node); !external && owner == node.Id {
			paths = append(paths, getIndexPath(node.Id)+"/"+node.Id+".data.bai")
		}
	}
	if node.Type == "subset" {
		paths = append(paths, subsetIndexPath(node.Id))
	}
	return paths
}

// IndexFile returns the path of the file of index name of the node,
// <idx>/<name>.idx. If the file is missing and the node has the index
// (hasIndexFile), it is restored from the node archive first
// (restoreArchiveFiles); the caller opens the path as before.
func (node *Node) IndexFile(name string) string {
	p := node.IndexPath() + "/" + name + ".idx"
	if node.hasIndexFile(name) {
		restoreArchiveFiles(node.Id, node.archiveFiles(), p)
	}
	return p
}

// SubsetIndexFile returns the path of <id>.subset.idx of the node; for a
// subset node a missing file is restored from the node archive first.
func (node *Node) SubsetIndexFile() string {
	p := subsetIndexPath(node.Id)
	if node.Type == "subset" {
		restoreArchiveFiles(node.Id, node.archiveFiles(), p)
	}
	return p
}

// EnsureIndexFiles restores the missing files of the node's indexes
// (hasIndexFile) from the node archive, in one restore.
func (node *Node) EnsureIndexFiles() {
	restoreArchiveFiles(node.Id, node.archiveFiles(), node.indexFilePaths()...)
}

// EnsureBamIndex restores a missing bai index of the node from the node
// archive of the node that owns its data file: samtools reads it as
// idx/<data file name>.bai next to the data file (index.LoadBamIndex).
// Nothing if the node has no bai index or its data file is a kept file.
func (node *Node) EnsureBamIndex() {
	if _, ok := node.Indexes["bai"]; !ok {
		return
	}
	owner, external := dataOwner(node)
	if external {
		return
	}
	p := getIndexPath(owner) + "/" + owner + ".data.bai"
	var allowed []string
	if owner == node.Id {
		allowed = node.archiveFiles()
	}
	restoreArchiveFiles(owner, allowed, p)
}

// restoreSourceFiles restores, without holding any node lock, the missing
// files of node id that creating a copy (isCopy, with copyIndexes) or subset
// node (parentIndex) from it reads: the subset index of a subset node to
// copy, the files of all its indexes with copyIndexes, and the file of its
// index parentIndex if not "". The creation checks the files again under
// the lock as before. Nothing if the node cannot be loaded (the creation
// reports that).
func restoreSourceFiles(id string, isCopy bool, copyIndexes bool, parentIndex string) {
	src, err := Load(id)
	if err != nil {
		return
	}
	var paths []string
	if isCopy && src.Type == "subset" {
		paths = append(paths, subsetIndexPath(src.Id))
	}
	if copyIndexes {
		paths = append(paths, src.indexFilePaths()...)
	}
	if parentIndex != "" && src.hasIndexFile(parentIndex) {
		paths = append(paths, src.IndexPath()+"/"+parentIndex+".idx")
	}
	restoreArchiveFiles(src.Id, src.archiveFiles(), paths...)
}
