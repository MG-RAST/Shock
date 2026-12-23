package node

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Node archives ([Cache] auto_upload_node_dir, with auto_upload to a default
// location of type S3, see archiveEnabled). Besides its data file
// <id>.data, every node (also virtual, subset, copy, kept-file and empty
// nodes) gets one more object at the default location: <id>.node.zip, a zip
// of the rest of its node directory (buildNodeArchive): idx/** (regular
// files), <id>.subset.idx and <id>.bson. The state of the archives is kept in
// the collection NodeArchives, one record per node, not in the node
// document: a successful save of a node marks it (dbUpsert, markArchiveDirty:
// dirty_since is set if it is not set, and the count saves goes up). A
// background worker (startNodeArchives) takes the records marked more than
// archiveMinAge ago, oldest mark first, builds the archive under the node
// lock and uploads it unless its sha256 is the one uploaded last; the mark is
// cleared only if no save counted since the worker read the record. Index
// changes and new subset and virtual nodes wake the worker for the node at
// once (WakeNodeArchive). Deleting the node removes its record and, with
// [Cache] delete_remote, queues the object for deletion (queueArchiveDelete).

// nodeArchivesCollection holds the records (nodeArchive).
const nodeArchivesCollection = "NodeArchives"

// archiveObjectName is the name of the node archive object of node id.
func archiveObjectName(id string) string { return id + ".node.zip" }

// archiveModTime is the modification time of every entry of a node archive,
// so that the same content gives the same bytes.
var archiveModTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// nodeArchive is a record of the collection NodeArchives. Location, Bucket,
// URL, Sha256, Size, ETag and UploadedAt describe the archive uploaded last
// (Bucket and URL as s3Address gives them). DirtySince is the time of the
// first save since then (nil if none); Saves counts the saves marked. Tries,
// LastError and NextTry are the failed attempts since the last upload.
type nodeArchive struct {
	Id         string     `bson:"id"`
	Location   string     `bson:"location,omitempty"`
	Bucket     string     `bson:"bucket,omitempty"`
	URL        string     `bson:"url,omitempty"`
	Sha256     string     `bson:"sha256,omitempty"`
	Size       int64      `bson:"size,omitempty"`
	ETag       string     `bson:"etag,omitempty"`
	UploadedAt *time.Time `bson:"uploaded_at,omitempty"`
	DirtySince *time.Time `bson:"dirty_since,omitempty"`
	Saves      int64      `bson:"saves"`
	Tries      int        `bson:"tries"`
	LastError  string     `bson:"last_error,omitempty"`
	NextTry    *time.Time `bson:"next_try,omitempty"`
}

// nodeArchiveStore keeps the records; replaced in tests.
type nodeArchiveStore interface {
	// ensureIndexes creates the indexes of the collection (nothing if they
	// exist).
	ensureIndexes() error
	// markDirty marks the nodes ids at now: dirty_since is set where it is
	// not set, saves goes up by one; a missing record is created.
	markDirty(ids []string, now time.Time) error
	// due returns at most limit records marked at or before cutoff whose
	// next try (if any) is due at now, the oldest mark first, leaving out the
	// records of the ids in skip.
	due(cutoff time.Time, now time.Time, limit int, skip []string) ([]nodeArchive, error)
	// get returns the record of id, nil if there is none.
	get(id string) (*nodeArchive, error)
	// archived ends a successful attempt on the record of id read with
	// saves: the failures are cleared, up (if not nil) is recorded as the
	// archive uploaded, and dirty_since is cleared if saves is unchanged.
	// found is false if there is no record of id.
	archived(id string, saves int64, up *nodeArchive) (found bool, err error)
	// failed counts a failed attempt, with its error and the time of the
	// next try.
	failed(id string, msg string, next time.Time) error
	// remove removes the record of id.
	remove(id string) error
}

var arStore nodeArchiveStore = mongoNodeArchives{}

// naInfof and naErrorf log the node archive code; replaced in tests.
var (
	naInfof  = logger.Infof
	naErrorf = logger.Errorf
)

// Settings of the worker; replaced in tests.
var (
	// archiveInterval is the time between two passes.
	archiveInterval = 10 * time.Minute
	// archiveMinAge is how long a record stays marked before a pass takes
	// it (a node often has several saves in a row).
	archiveMinAge = time.Minute
	// archiveBatch is how many records a pass reads at a time.
	archiveBatch = 100
	// archivePassSkipMax is how many records a pass handles at most: the ids
	// handled are left out of its later reads (nodeArchiveStore.due).
	archivePassSkipMax = 50000
	// archiveScriptTimeout bounds one run of the upload script for a node
	// archive (S3UploadObject) and of the download script for a restore by
	// the worker (archiveWouldLose).
	archiveScriptTimeout = 10 * time.Minute
	// archiveBackoff is the wait after the first failed attempt; it doubles
	// with every further one, up to archiveMaxBackoff.
	archiveBackoff    = 5 * time.Minute
	archiveMaxBackoff = 24 * time.Hour
	// archiveWakeSize is how many node ids the wake queue holds.
	archiveWakeSize = 1000
	// markAllBatch is how many nodes MarkAllNodeArchives reads and marks
	// at a time.
	markAllBatch = 1000
)

// archiveMaxTime bounds a query of the worker and of MarkAllNodeArchives
// (maxTimeMS).
const archiveMaxTime = time.Minute

// archiveParallel is how many records a pass handles at the same time.
const archiveParallel = 4

// dirtySinceHint selects the index dirty_since_1 (and is the sort).
var dirtySinceHint = bson.D{{Key: "dirty_since", Value: 1}}

// s3UploadArchive uploads a node archive (S3UploadObject); replaced in tests.
var s3UploadArchive = S3UploadObject

// lockArchiveNode takes the node lock for the worker; replaced in tests.
var lockArchiveNode = func(id string) error { return locker.NodeLockMgr.LockNode(id) }

// archiveLocation returns the default location if node archives are
// uploaded: [Cache] auto_upload and auto_upload_node_dir are on and the
// default location is configured with type S3.
func archiveLocation() (*conf.LocationConfig, bool) {
	if !conf.AUTO_UPLOAD || !conf.AUTO_UPLOAD_NODE_DIR {
		return nil, false
	}
	lc, ok := conf.LocationsMap[conf.DEFAULT_LOCATION]
	if !ok || lc == nil || lc.Type != "S3" {
		return nil, false
	}
	return lc, true
}

// archiveEnabled reports whether node archives are uploaded (archiveLocation).
func archiveEnabled() bool {
	_, ok := archiveLocation()
	return ok
}

// markArchiveDirty marks node id after a successful save if node archives
// are uploaded. It never fails the save: an error is logged.
func markArchiveDirty(id string) {
	if !archiveEnabled() {
		return
	}
	if err := arStore.markDirty([]string{id}, time.Now()); err != nil {
		naErrorf("(NodeArchive) cannot mark node %s for the upload of its archive (PUT /node?archive_all marks it again): %s", id, err.Error())
	}
}

type mongoNodeArchives struct{}

func nodeArchivesColl() (*mongo.Collection, error) { return db.CollectionE(nodeArchivesCollection) }

func (mongoNodeArchives) ensureIndexes() error {
	c, err := nodeArchivesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: dirtySinceHint, Options: options.Index().SetSparse(true)},
	})
	return err
}

// EnsureNodeArchiveIndexes creates the indexes of the collection
// NodeArchives: id_1 (unique) and dirty_since_1 (sparse).
func EnsureNodeArchiveIndexes() error {
	return arStore.ensureIndexes()
}

// archiveMarkUpdate is the update of a mark at now.
func archiveMarkUpdate(now time.Time) db.M {
	return db.M{
		"$min":         db.M{"dirty_since": now},
		"$inc":         db.M{"saves": 1},
		"$setOnInsert": db.M{"tries": 0},
	}
}

func (mongoNodeArchives) markDirty(ids []string, now time.Time) error {
	c, err := nodeArchivesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	if len(ids) == 1 {
		_, err = c.UpdateOne(ctx, db.M{"id": ids[0]}, archiveMarkUpdate(now), options.UpdateOne().SetUpsert(true))
		return err
	}
	models := make([]mongo.WriteModel, 0, len(ids))
	for _, id := range ids {
		models = append(models, mongo.NewUpdateOneModel().SetFilter(db.M{"id": id}).SetUpdate(archiveMarkUpdate(now)).SetUpsert(true))
	}
	_, err = c.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	return err
}

// dueArchivesCmd reads the first limit records of nodeArchiveStore.due in
// dirty_since order from the sparse index dirty_since_1 (hinted; it holds
// only marked records). A record handled by the pass leaves that index
// unless it was saved meanwhile, so skip costs little more than the size of
// the command.
func dueArchivesCmd(cutoff time.Time, now time.Time, limit int, skip []string) bson.D {
	filter := db.M{
		"dirty_since": db.M{"$lte": cutoff},
		"$or":         []db.M{{"next_try": db.M{"$exists": false}}, {"next_try": db.M{"$lte": now}}},
	}
	if len(skip) > 0 {
		filter["id"] = db.M{"$nin": skip}
	}
	return bson.D{
		{Key: "find", Value: nodeArchivesCollection},
		{Key: "filter", Value: filter},
		{Key: "sort", Value: dirtySinceHint},
		{Key: "hint", Value: dirtySinceHint},
		{Key: "limit", Value: limit},
		{Key: "batchSize", Value: limit},
		{Key: "singleBatch", Value: true},
	}
}

func (mongoNodeArchives) due(cutoff time.Time, now time.Time, limit int, skip []string) (batch []nodeArchive, err error) {
	err = queryNodes(archiveMaxTime, dueArchivesCmd(cutoff, now, limit, skip), func(ctx context.Context, cur *mongo.Cursor) error {
		return cur.All(ctx, &batch)
	})
	return batch, err
}

func (mongoNodeArchives) get(id string) (*nodeArchive, error) {
	c, err := nodeArchivesColl()
	if err != nil {
		return nil, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	r := new(nodeArchive)
	if err = c.FindOne(ctx, db.M{"id": id}).Decode(r); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	return r, nil
}

func (mongoNodeArchives) archived(id string, saves int64, up *nodeArchive) (bool, error) {
	c, err := nodeArchivesColl()
	if err != nil {
		return false, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	set := db.M{"tries": 0}
	if up != nil {
		set["location"], set["bucket"], set["url"] = up.Location, up.Bucket, up.URL
		set["sha256"], set["size"], set["etag"], set["uploaded_at"] = up.Sha256, up.Size, up.ETag, up.UploadedAt
	}
	res, err := c.UpdateOne(ctx, db.M{"id": id, "saves": saves}, db.M{
		"$set":   set,
		"$unset": db.M{"last_error": "", "next_try": "", "dirty_since": ""},
	})
	if err != nil {
		return false, err
	}
	if res.MatchedCount > 0 {
		return true, nil
	}
	// saved meanwhile: stays marked
	res, err = c.UpdateOne(ctx, db.M{"id": id}, db.M{
		"$set":   set,
		"$unset": db.M{"last_error": "", "next_try": ""},
	})
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

func (mongoNodeArchives) failed(id string, msg string, next time.Time) error {
	c, err := nodeArchivesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.UpdateOne(ctx, db.M{"id": id}, db.M{
		"$inc": db.M{"tries": 1},
		"$set": db.M{"last_error": msg, "next_try": next},
	})
	return err
}

func (mongoNodeArchives) remove(id string) error {
	c, err := nodeArchivesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.DeleteOne(ctx, db.M{"id": id})
	return err
}

// archiveEntry is a file of a node archive: its name in the zip, its path,
// and what Lstat gave for it.
type archiveEntry struct {
	name string
	path string
	info os.FileInfo
}

// archiveIdxDir returns the index directory of node id to archive: idx in
// the node directory if it is a directory, or, if it is a symlink to the
// directory idx in the node's cache directory (as handleIdxZipFile makes
// it), that directory. "" if there is none or idx is anything else.
func archiveIdxDir(id string) (string, error) {
	p := filepath.Join(getPath(id), "idx")
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if fi.IsDir() {
		return p, nil
	}
	if fi.Mode()&fs.ModeSymlink == 0 || conf.PATH_CACHE == "" {
		return "", nil
	}
	target, err := os.Readlink(p)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(getPath(id), target)
	}
	cacheIdx := filepath.Join(uuid2CachePath(id), "idx")
	if filepath.Clean(target) != cacheIdx {
		return "", nil
	}
	if fi, err = os.Lstat(cacheIdx); err != nil || !fi.IsDir() {
		return "", nil
	}
	return cacheIdx, nil
}

// nodeArchiveEntries lists the files of the node archive of node id, sorted
// by name: <id>.bson and <id>.subset.idx in the node directory, and every
// regular file below the index directory (archiveIdxDir) as idx/<path>,
// except temporary files (*.tmp, see IndexTempPath). Only regular files are
// listed and no other symlink is followed, so nothing outside the node
// directory and the node's cache directory is listed.
func nodeArchiveEntries(id string) ([]archiveEntry, error) {
	dir := getPath(id)
	entries := []archiveEntry{}
	for _, name := range []string{id + ".bson", id + ".subset.idx"} {
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if fi.Mode().IsRegular() {
			entries = append(entries, archiveEntry{name, p, fi})
		}
	}
	idx, err := archiveIdxDir(id)
	if err != nil {
		return nil, err
	}
	if idx != "" {
		err = filepath.WalkDir(idx, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// WalkDir does not follow symlinks
			if !d.Type().IsRegular() || strings.HasSuffix(d.Name(), ".tmp") {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(idx, p)
			if err != nil {
				return err
			}
			entries = append(entries, archiveEntry{"idx/" + filepath.ToSlash(rel), p, fi})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries, nil
}

// writeNodeArchive writes the zip of entries to w: in that order, each
// deflated, with mode 0600 and the modification time archiveModTime. A file
// that is not the one listed when it is opened (replaced meanwhile, e.g. by
// a symlink) is an error.
func writeNodeArchive(w io.Writer, entries []archiveEntry) error {
	zw := zip.NewWriter(w)
	for _, e := range entries {
		f, err := os.Open(e.path)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err == nil && (!fi.Mode().IsRegular() || !os.SameFile(fi, e.info)) {
			err = fmt.Errorf("%s changed while the archive was built", e.path)
		}
		if err == nil {
			hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: archiveModTime}
			hdr.SetMode(0600)
			var zf io.Writer
			if zf, err = zw.CreateHeader(hdr); err == nil {
				_, err = io.Copy(zf, f)
			}
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	return zw.Close()
}

// countWriter counts the bytes written to it.
type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// buildNodeArchive writes the node archive of node id (nodeArchiveEntries,
// writeNodeArchive) to a new temporary file under PATH_DATA/temp and returns
// its path, the sha256 (hex) and the size of the archive; the caller removes
// the file. A node directory without any of the files is an error.
func buildNodeArchive(id string) (path string, sum string, size int64, err error) {
	entries, err := nodeArchiveEntries(id)
	if err != nil {
		return "", "", 0, err
	}
	if len(entries) == 0 {
		return "", "", 0, fmt.Errorf("no file to archive in %s (no %s.bson)", getPath(id), id)
	}
	tempDir := filepath.Join(conf.PATH_DATA, "temp")
	if err = os.MkdirAll(tempDir, 0700); err != nil {
		return "", "", 0, err
	}
	f, err := os.CreateTemp(tempDir, "node-archive-*.zip")
	if err != nil {
		return "", "", 0, err
	}
	h := sha256.New()
	n := &countWriter{}
	err = writeNodeArchive(io.MultiWriter(f, h, n), entries)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", 0, err
	}
	return f.Name(), fmt.Sprintf("%x", h.Sum(nil)), n.n, nil
}

// archiveWouldLose returns the files that node has by its record
// (archiveFiles), that are missing locally and that an archive built now
// would lose: the uploaded archive with the sha256 sum holds them, or may
// hold them (it could not be downloaded). They are restored from it first.
// A file is not returned if that archive is known not to hold it, or if the
// archive is not at its location any more (errArchiveNotThere: nothing to
// lose).
func archiveWouldLose(node *Node, sum string) (lost []string) {
	expected := node.archiveFiles()
	missing := missingFiles(expected)
	if len(missing) == 0 {
		return nil
	}
	holds := func(p string) (held bool, known bool) {
		restoreMu.Lock()
		defer restoreMu.Unlock()
		a, seen := restoredArchives[node.Id]
		if !seen || a.sha256 != sum {
			return false, false
		}
		return a.names[archiveEntryName(node.Id, p)], true
	}
	need := false
	for _, p := range missing {
		if held, known := holds(p); held || !known {
			need = true
		}
	}
	if !need {
		return nil
	}
	if err := restoreFiles(node.Id, expected, missing, true); errors.Is(err, errArchiveNotThere) {
		return nil
	}
	for _, p := range missingFiles(missing) {
		if held, known := holds(p); held || !known {
			lost = append(lost, p)
		}
	}
	return lost
}

// rememberArchiveNames records the entry names of the archive at path with
// the sha256 sum, uploaded for node id: what it does not hold needs no
// download to find out (restoreNodeArchive, archiveWouldLose).
func rememberArchiveNames(id string, path string, sum string) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return
	}
	defer zr.Close()
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	restoreMu.Lock()
	if len(restoredArchives) >= restoredMax {
		restoredArchives = map[string]restoredArchive{}
	}
	restoredArchives[id] = restoredArchive{sha256: sum, names: names}
	restoreMu.Unlock()
}

// processNodeArchive handles record r at now with the default location lc
// (see above). stop reports a failure that may also hit the next records
// (database error, upload failed): the pass ends there. done reports that
// the record was handled for good (uploaded, unchanged, or removed with its
// node gone).
func processNodeArchive(r nodeArchive, lc *conf.LocationConfig, now time.Time) (done bool, stop bool) {
	id := r.Id
	fail := func(err error, stop bool) (bool, bool) {
		next := now.Add(backoffAfter(r.Tries, archiveBackoff, archiveMaxBackoff))
		naErrorf("(NodeArchive) the archive of node %s was not uploaded (try %d, next at %s): %s", id, r.Tries+1, next.Format(time.RFC3339), err.Error())
		if ferr := arStore.failed(id, err.Error(), next); ferr != nil {
			naErrorf("(NodeArchive) cannot record the failure for node %s: %s", id, ferr.Error())
			return false, true
		}
		return false, stop
	}

	// Files of the node that are missing locally are restored from the
	// uploaded archive first (no node lock held); an archive built without
	// them must not replace the one that still holds them.
	bucket, url := s3Address(lc)
	if r.UploadedAt != nil && r.Location == lc.ID && r.Bucket == bucket && r.URL == url {
		if n, lerr := loadAny(id); lerr == nil {
			if lost := archiveWouldLose(n, r.Sha256); len(lost) > 0 {
				return fail(fmt.Errorf("%s missing locally and not restored from the uploaded archive, which is not replaced by one without them", strings.Join(lost, ", ")), false)
			}
		}
	}

	if err := lockArchiveNode(id); err != nil {
		return fail(fmt.Errorf("node lock: %w", err), false)
	}
	if _, err := loadAny(id); err != nil {
		locker.NodeLockMgr.UnlockNode(id)
		if !db.IsNotFound(err) {
			return fail(fmt.Errorf("cannot load the node: %w", err), true)
		}
		// a record whose removal by Delete failed, or marked after it
		if rerr := arStore.remove(id); rerr != nil {
			naErrorf("(NodeArchive) cannot remove the record of node %s, which is gone: %s", id, rerr.Error())
			return false, true
		}
		naInfof("(NodeArchive) node %s is gone, its record was removed", id)
		return true, false
	}
	path, sum, size, err := buildNodeArchive(id)
	locker.NodeLockMgr.UnlockNode(id)
	if err != nil {
		return fail(fmt.Errorf("cannot build the archive: %w", err), false)
	}
	defer os.Remove(path)

	if r.UploadedAt != nil && r.Sha256 == sum && r.Location == lc.ID && r.Bucket == bucket && r.URL == url {
		if _, err = arStore.archived(id, r.Saves, nil); err != nil {
			naErrorf("(NodeArchive) cannot clear the mark of node %s: %s", id, err.Error())
			return false, true
		}
		logger.Debug(2, "(NodeArchive) the archive of node %s is unchanged (sha256 %s)", id, sum)
		return true, false
	}
	etag, err := s3UploadArchive(archiveObjectName(id), path, lc)
	if err != nil {
		// An upload that did not finish in time is a failure of this
		// object alone and does not end the pass for the other nodes; any
		// other one does (the store may be unreachable or not confirm).
		return fail(err, !errors.Is(err, errArchiveScriptTimeout))
	}
	rememberArchiveNames(id, path, sum)
	uploaded := time.Now()
	return recordNodeArchive(id, r.Saves, &nodeArchive{Id: id, Location: lc.ID, Bucket: bucket, URL: url,
		Sha256: sum, Size: size, ETag: etag, UploadedAt: &uploaded})
}

// recordNodeArchive records the archive up of node id uploaded for the
// record read with saves (nodeArchiveStore.archived). It holds the node lock
// meanwhile, as Delete does while it reads the record for its remote deletes
// and removes it: if the record is gone, the node was deleted during the
// upload, and with delete_remote the object is queued for deletion here.
func recordNodeArchive(id string, saves int64, up *nodeArchive) (done bool, stop bool) {
	if err := lockArchiveNode(id); err != nil {
		naErrorf("(NodeArchive) recording the archive of node %s without the node lock: %s", id, err.Error())
	} else {
		defer locker.NodeLockMgr.UnlockNode(id)
	}
	found, err := arStore.archived(id, saves, up)
	if err != nil {
		naErrorf("(NodeArchive) the archive of node %s was uploaded but not recorded (uploaded again by a later pass): %s", id, err.Error())
		return false, true
	}
	if found {
		naInfof("(NodeArchive) uploaded the archive %s to %s (%d bytes, sha256 %s)", archiveObjectName(id), up.Location, up.Size, up.Sha256)
		return true, false
	}
	if _, err = loadAny(id); !db.IsNotFound(err) {
		naErrorf("(NodeArchive) the archive of node %s was uploaded but its record is gone (node lookup: %v)", id, err)
		return false, false
	}
	if conf.DELETE_REMOTE {
		queueArchiveDelete(id, up)
	} else {
		naInfof("(NodeArchive) node %s was deleted while its archive was uploaded; the object %s at %s is left behind (delete_remote is off)", id, archiveObjectName(id), up.Location)
	}
	return true, false
}

// archivePass is held while a pass of RunNodeArchives runs.
var archivePass sync.Mutex

// RunNodeArchives is one pass of the worker: it reads the records marked
// before now minus archiveMinAge whose next try is due, archiveBatch at a
// time (oldest mark first, leaving out the records it has handled already)
// and handles them archiveParallel at a time (runArchiveBatch), until none
// is due, a failure ends the pass, or the time budget archiveInterval
// (counted from the start of the pass) is used up: no record is started
// after that, the running ones are finished. A pass handles a record at
// most once and at most archivePassSkipMax records. done counts the records
// handled for good. Nothing is done if node archives are not uploaded
// (archiveLocation), nor while another pass runs (err says so).
func RunNodeArchives(now time.Time) (done int, err error) {
	lc, ok := archiveLocation()
	if !ok {
		return 0, nil
	}
	if !archivePass.TryLock() {
		return 0, errors.New("another pass is still running, this pass is skipped")
	}
	defer archivePass.Unlock()
	deadline := time.Now().Add(archiveInterval)
	handled := []string{}
	for {
		batch, err := arStore.due(now.Add(-archiveMinAge), now, archiveBatch, handled)
		if err != nil {
			return done, fmt.Errorf("cannot read the due node archives: %w", err)
		}
		if len(batch) == 0 {
			return done, nil
		}
		n, started, stopAt := runArchiveBatch(batch, lc, now, deadline)
		done += n
		if stopAt != "" {
			return done, fmt.Errorf("pass stopped at node %s, the rest waits for the next pass", stopAt)
		}
		for _, r := range batch {
			handled = append(handled, r.Id)
		}
		if started < len(batch) || !time.Now().Before(deadline) {
			naInfof("(NodeArchive) the pass used its time budget of %s, the rest waits for the next pass", archiveInterval)
			return done, nil
		}
		if len(handled) >= archivePassSkipMax {
			naInfof("(NodeArchive) the pass handled %d nodes, the rest waits for the next pass", len(handled))
			return done, nil
		}
	}
}

// runArchiveBatch handles the records of batch in their order,
// archiveParallel at a time (processNodeArchive). No record is started once
// one has reported stop or once deadline has passed; the running ones are
// finished. done counts the records handled for good, started the records
// started; stopAt is the id of the first record that reported stop ("" if
// none).
func runArchiveBatch(batch []nodeArchive, lc *conf.LocationConfig, now time.Time, deadline time.Time) (done int, started int, stopAt string) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, archiveParallel)
	for _, r := range batch {
		slots <- struct{}{}
		mu.Lock()
		halt := stopAt != ""
		mu.Unlock()
		if halt || !time.Now().Before(deadline) {
			<-slots
			break
		}
		started++
		wg.Add(1)
		go func(r nodeArchive) {
			defer wg.Done()
			ok, stop := processNodeArchive(r, lc, now)
			mu.Lock()
			if ok {
				done++
			}
			if stop && stopAt == "" {
				stopAt = r.Id
			}
			mu.Unlock()
			<-slots
		}(r)
	}
	wg.Wait()
	return done, started, stopAt
}

// processArchiveWake handles node id at once, whatever the age of its mark
// and its next try; a node without a mark is marked first.
func processArchiveWake(id string, now time.Time) {
	lc, ok := archiveLocation()
	if !ok {
		return
	}
	r, err := arStore.get(id)
	if err == nil && (r == nil || r.DirtySince == nil) {
		if err = arStore.markDirty([]string{id}, now); err == nil {
			r, err = arStore.get(id)
		}
	}
	if err != nil {
		naErrorf("(NodeArchive) cannot read the record of node %s (the next pass takes it if it is marked): %s", id, err.Error())
		return
	}
	if r != nil {
		processNodeArchive(*r, lc, now)
	}
}

// archiveWake is the wake queue of the worker (WakeNodeArchive); nil while
// the worker is not started.
var archiveWake chan string

// WakeNodeArchive asks the worker to handle node id at once: after an index
// is built, uploaded, replaced or deleted, and after a subset or virtual node
// is created. It does not wait; if the queue is full the request is dropped
// (the node is marked by its save and taken by a later pass).
func WakeNodeArchive(id string) {
	ch := archiveWake
	if ch == nil {
		return
	}
	select {
	case ch <- id:
	default:
		logger.Debug(2, "(NodeArchive) wake queue full, node %s waits for the next pass", id)
	}
}

// startNodeArchives runs the worker in the background: once cache.Initialize
// has run, a pass, then a pass every archiveInterval and the nodes of the
// wake queue as they come, until stop is called; stop returns once the
// worker has ended. The indexes are created first, and again before every
// pass or wake until that worked.
func startNodeArchives() (stop func()) {
	quit, exited := make(chan struct{}), make(chan struct{})
	wake := archiveWake
	var once sync.Once
	go func() {
		defer close(exited)
		select {
		case <-cacheInitialized():
		case <-quit:
			return
		}
		indexed := false
		ensure := func() bool {
			if !indexed {
				if err := arStore.ensureIndexes(); err != nil {
					naErrorf("(NodeArchive) cannot create the indexes of %s, skipped: %s", nodeArchivesCollection, err.Error())
					return false
				}
				indexed = true
			}
			return true
		}
		pass := func() {
			if !ensure() {
				return
			}
			if done, err := RunNodeArchives(time.Now()); err != nil {
				naErrorf("(NodeArchive) %d node(s) done; %s", done, err.Error())
			} else if done > 0 {
				naInfof("(NodeArchive) %d node(s) done", done)
			}
		}
		pass()
		ticker := time.NewTicker(archiveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pass()
			case id := <-wake:
				if ensure() {
					processArchiveWake(id, time.Now())
				}
			case <-quit:
				return
			}
		}
	}()
	return func() {
		once.Do(func() { close(quit) })
		<-exited
	}
}

// InitNodeArchives starts the worker if node archives are uploaded
// (archiveLocation); stop ends it (see startNodeArchives), nil if it was not
// started.
func InitNodeArchives() (stop func()) {
	if !archiveEnabled() {
		if conf.AUTO_UPLOAD && conf.AUTO_UPLOAD_NODE_DIR {
			logger.Infof("(InitNodeArchives) default location %q is not configured with type S3, node archives are not uploaded", conf.DEFAULT_LOCATION)
		}
		return nil
	}
	// temporary files of a run that was stopped while it built or restored
	// one, by their age
	for _, pattern := range []string{"node-archive-*.zip", "node-restore-*.zip"} {
		old, _ := filepath.Glob(filepath.Join(conf.PATH_DATA, "temp", pattern))
		for _, f := range old {
			// not one in use by another server on the same data directory
			if fi, err := os.Stat(f); err == nil && time.Since(fi.ModTime()) > time.Hour {
				os.Remove(f)
			}
		}
	}
	archiveWake = make(chan string, archiveWakeSize)
	naInfof("(InitNodeArchives) uploading the node archives <id>.node.zip to %s in the background", conf.DEFAULT_LOCATION)
	return startNodeArchives()
}

// listNodeIds returns the ids of at most limit nodes with an id greater than
// after, in id order: one query of the index id_1 (only ids, no document
// fetched), bounded by archiveMaxTime. Replaced in tests.
var listNodeIds = func(after string, limit int) (ids []string, err error) {
	cmd := bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: db.M{"id": db.M{"$gt": after}}},
		{Key: "sort", Value: bson.D{{Key: "id", Value: 1}}},
		{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "_id", Value: 0}}},
		{Key: "hint", Value: bson.D{{Key: "id", Value: 1}}},
		{Key: "limit", Value: limit},
		{Key: "batchSize", Value: limit},
		{Key: "singleBatch", Value: true},
	}
	err = queryNodes(archiveMaxTime, cmd, func(ctx context.Context, cur *mongo.Cursor) error {
		for cur.Next(ctx) {
			var d struct {
				Id string `bson:"id"`
			}
			if err := cur.Decode(&d); err != nil {
				return err
			}
			ids = append(ids, d.Id)
		}
		return cur.Err()
	})
	return ids, err
}

// MarkAllNodeArchives marks every node at now (nodeArchiveStore.markDirty),
// markAllBatch nodes at a time in id order, reading only their ids, and
// returns how many it marked. It works also while node archives are not
// uploaded, so nodes stored before can be marked before the setting is
// turned on. A node created meanwhile is marked by its save if node archives
// are uploaded.
func MarkAllNodeArchives(now time.Time) (marked int, err error) {
	if err = arStore.ensureIndexes(); err != nil {
		return 0, fmt.Errorf("cannot create the indexes of %s: %w", nodeArchivesCollection, err)
	}
	after := ""
	for {
		ids, err := listNodeIds(after, markAllBatch)
		if err != nil {
			return marked, fmt.Errorf("cannot read the nodes after %q: %w", after, err)
		}
		if len(ids) == 0 {
			return marked, nil
		}
		if err = arStore.markDirty(ids, now); err != nil {
			return marked, fmt.Errorf("cannot mark the nodes after %q: %w", after, err)
		}
		marked += len(ids)
		if len(ids) < markAllBatch {
			return marked, nil
		}
		after = ids[len(ids)-1]
	}
}

// queueArchiveDeletes queues the delete of the node archive object of node
// (queueArchiveDelete): where its record shows an uploaded archive, or,
// without such a record, at the default location while node archives are on.
// The record may be missing although the object exists (a database reloaded
// from the sidecars, an upload whose record could not be written); deleting
// an object that does not exist is not an error. Delete calls it with
// delete_remote on, holding the node lock, before the node record is removed.
// Nothing here fails the delete.
func (node *Node) queueArchiveDeletes() {
	r, err := arStore.get(node.Id)
	if err != nil {
		naErrorf("(Node->Delete) cannot read the archive record of %s, its object %s (if any) is left behind: %s", node.Id, archiveObjectName(node.Id), err.Error())
		return
	}
	if r == nil || r.UploadedAt == nil {
		lc, on := archiveLocation()
		if !on {
			return
		}
		bucket, url := s3Address(lc)
		r = &nodeArchive{Id: node.Id, Location: lc.ID, Bucket: bucket, URL: url}
	}
	queueArchiveDelete(node.Id, r)
}

// queueArchiveDelete writes the remote delete record of the node archive
// object of node id uploaded as r says, unless the location is no longer
// configured with type S3, is kept (remoteDeleteKeep) or now has another
// bucket or URL. The archive belongs to the id alone: it is queued also when
// the node's data file is kept (handed over, copy or subset node).
func queueArchiveDelete(id string, r *nodeArchive) {
	obj := archiveObjectName(id)
	lc, ok := conf.LocationsMap[r.Location]
	switch {
	case !ok || lc == nil:
		rdInfof("(Node->Delete) keeping the object %s at %s: location not configured", obj, r.Location)
		return
	case lc.Type != "S3":
		rdInfof("(Node->Delete) keeping the object %s at %s: type %s, only S3 objects are deleted", obj, r.Location, lc.Type)
		return
	}
	if keep := remoteDeleteKeep(lc); keep != "" {
		rdInfof("(Node->Delete) keeping the object %s at %s: %s", obj, r.Location, keep)
		return
	}
	bucket, url := s3Address(lc)
	if bucket != r.Bucket || url != r.URL {
		rdInfof("(Node->Delete) keeping the object %s at %s: the location now has bucket %q and URL %q, the archive was uploaded to bucket %q and URL %q", obj, r.Location, bucket, url, r.Bucket, r.URL)
		return
	}
	now := time.Now()
	target := remoteDeleteTarget{Location: r.Location, Bucket: bucket, URL: url, Object: obj}
	if r.UploadedAt != nil {
		target.ArchiveSha256, target.ArchiveSize = r.Sha256, r.Size
	}
	if err := rdStore.add(id, target, now); err != nil {
		rdErrorf("(Node->Delete) cannot queue the delete of the object %s at %s, it is left behind: %s", obj, r.Location, err.Error())
		return
	}
	rdInfof("(Node->Delete) queued the delete of the object %s at %s%s", obj, r.Location, notBefore(now))
}

// forgetNodeArchive removes the record of node id once Delete removed the
// node record; an error is logged (the worker removes a record whose node is
// gone).
func forgetNodeArchive(id string) {
	if err := arStore.remove(id); err != nil {
		naErrorf("(Node->Delete) cannot remove the archive record of %s (the archive worker removes it later): %s", id, err.Error())
	}
}
