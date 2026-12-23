package node

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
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

// Remote deletes ([Cache] delete_remote). When a node that owns its data is
// deleted (Delete, also by the node reaper), a record per S3 location where
// the node is stored is written to the collection RemoteDeletes before the
// node record is removed (queueRemoteDeletes). A background worker
// (startRemoteDeletes) deletes the objects named in the record there (the
// data file <node id>.data, the node archive <node id>.node.zip, see
// nodearchive.go) and then the record. Before it deletes an object it
// checks, holding the node lock of the id, that no node with that id exists
// and (for the data file) that no node's file.path names that id's data
// file, and that the location still has the bucket and
// URL stored in the record and is not kept (remoteDeleteKeep); otherwise it
// drops the record and keeps the object. So a node delete that failed after
// its records were written, or a record left by a crash, never removes data
// that is still in use. A failed
// delete keeps the record (tries, last_error) and is tried again after a
// backoff; the records survive a restart.
//
// With [Cache] delete_remote_delay a record is due that long after it was
// written (remoteDeleteDue), so the objects of a deleted node stay at the
// location meanwhile. If a node record with that id exists when the record
// is due, the worker keeps the objects. The delay is the one configured
// when the record was written; add starts it again.

// remoteDelete is a record of the collection RemoteDeletes. Bucket and URL
// are the location's bucket and endpoint when the record was written (see
// s3Address); nil if the record has no such field. Objects are the names of
// the objects to delete; a record without them (written before they were
// recorded) stands for <node id>.data.
type remoteDelete struct {
	NodeId   string   `bson:"node_id"`
	Location string   `bson:"location"`
	Bucket   *string  `bson:"bucket"`
	URL      *string  `bson:"url"`
	Objects  []string `bson:"objects,omitempty"`
	// ArchiveSha256 and ArchiveSize describe the node archive among Objects
	// as it was last uploaded before the node was deleted ("" and 0 if that
	// is not known): Undelete takes the archive only if it is that one.
	ArchiveSha256 string    `bson:"archive_sha256,omitempty"`
	ArchiveSize   int64     `bson:"archive_size,omitempty"`
	Queued        time.Time `bson:"queued"`
	Tries         int       `bson:"tries"`
	LastError     string    `bson:"last_error,omitempty"`
	NextTry       time.Time `bson:"next_try"`
}

// remoteDeleteTarget is an object to delete: at location, addressed by
// bucket and url (see s3Address). Object is its name; "" is the node's data
// file <node id>.data.
type remoteDeleteTarget struct {
	Location string
	Bucket   string
	URL      string
	Object   string
	// ArchiveSha256 and ArchiveSize of a node archive object, see
	// remoteDelete ("" if not known).
	ArchiveSha256 string
	ArchiveSize   int64
}

// dataObject is the name of the data file object of node id.
func dataObject(id string) string { return id + ".data" }

// objectName returns the name of the object of target t of node id.
func (t remoteDeleteTarget) objectName(id string) string {
	if t.Object == "" {
		return dataObject(id)
	}
	return t.Object
}

// objectNames returns the names of the objects of record r.
func (r remoteDelete) objectNames() []string {
	if len(r.Objects) == 0 {
		return []string{dataObject(r.NodeId)}
	}
	return r.Objects
}

// remoteDeleteStore keeps the records; replaced in tests.
type remoteDeleteStore interface {
	// ensureIndexes creates the indexes of the collection (nothing if they
	// exist).
	ensureIndexes() error
	// add queues the object of nodeId at target at now, due at
	// remoteDeleteDue(now) (a record that exists keeps its queued time and
	// tries and gets the object added).
	add(nodeId string, target remoteDeleteTarget, now time.Time) error
	// due returns at most limit records due at now, the longest due first.
	due(now time.Time, limit int) ([]remoteDelete, error)
	// forNode returns the records of nodeId (one per location).
	forNode(nodeId string) ([]remoteDelete, error)
	// remove removes a record.
	remove(nodeId string, location string) error
	// failed counts a failed try of a record, with its error and the time
	// of the next try.
	failed(nodeId string, location string, msg string, next time.Time) error
}

var rdStore remoteDeleteStore = mongoRemoteDeletes{}

// rdInfof and rdErrorf log the remote deletes; replaced in tests.
var (
	rdInfof  = logger.Infof
	rdErrorf = logger.Errorf
)

// Settings of the worker; replaced in tests.
var (
	// remoteDeleteInterval is the time between two passes.
	remoteDeleteInterval = time.Minute
	// remoteDeleteBatch is how many records a pass reads, and so the
	// most deletes it tries.
	remoteDeleteBatch = 100
	// remoteDeleteBackoff is the wait after the first failed try of a
	// record; it doubles with every further one, up to remoteDeleteMaxBackoff.
	remoteDeleteBackoff    = 5 * time.Minute
	remoteDeleteMaxBackoff = 24 * time.Hour
)

// remoteDeleteDelay is the time the objects of a deleted node are kept
// ([Cache] delete_remote_delay); replaced in tests.
var remoteDeleteDelay = conf.DeleteRemoteDelay

// remoteDeleteDue is when a record written at now is first due.
func remoteDeleteDue(now time.Time) time.Time { return now.Add(remoteDeleteDelay()) }

// notBefore is the end of a log line about a queued delete: "" without a
// delay.
func notBefore(now time.Time) string {
	if remoteDeleteDelay() <= 0 {
		return ""
	}
	return ", not before " + remoteDeleteDue(now).Format(time.RFC3339)
}

// remoteDeleteMaxTime bounds the query for due records (maxTimeMS).
const remoteDeleteMaxTime = time.Minute

const remoteDeletesCollection = "RemoteDeletes"

// nextTryHint selects the index next_try_1 (and is the sort).
var nextTryHint = bson.D{{Key: "next_try", Value: 1}}

type mongoRemoteDeletes struct{}

func remoteDeletesColl() (*mongo.Collection, error) { return db.CollectionE(remoteDeletesCollection) }

func (mongoRemoteDeletes) ensureIndexes() error {
	c, err := remoteDeletesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "node_id", Value: 1}, {Key: "location", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: nextTryHint},
	})
	return err
}

func rdKey(nodeId string, location string) db.M {
	return db.M{"node_id": nodeId, "location": location}
}

func (mongoRemoteDeletes) add(nodeId string, target remoteDeleteTarget, now time.Time) error {
	c, err := remoteDeletesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.UpdateOne(ctx, rdKey(nodeId, target.Location), rdAddUpdate(nodeId, target, now), options.UpdateOne().SetUpsert(true))
	return err
}

// rdAddUpdate is the update of add: the record is queued at now (kept if it
// exists) and due at remoteDeleteDue(now).
func rdAddUpdate(nodeId string, target remoteDeleteTarget, now time.Time) db.M {
	set := db.M{"next_try": remoteDeleteDue(now), "bucket": target.Bucket, "url": target.URL}
	if target.ArchiveSha256 != "" {
		set["archive_sha256"], set["archive_size"] = target.ArchiveSha256, target.ArchiveSize
	}
	return db.M{
		"$set":         set,
		"$setOnInsert": db.M{"queued": now, "tries": 0},
		"$addToSet":    db.M{"objects": target.objectName(nodeId)},
	}
}

// dueRemoteDeletesCmd reads the first limit records due at now in next_try
// order from next_try_1 (hinted; the index gives the bounds and the order).
func dueRemoteDeletesCmd(now time.Time, limit int) bson.D {
	return bson.D{
		{Key: "find", Value: remoteDeletesCollection},
		{Key: "filter", Value: db.M{"next_try": db.M{"$lte": now}}},
		{Key: "sort", Value: nextTryHint},
		{Key: "hint", Value: nextTryHint},
		{Key: "limit", Value: limit},
		{Key: "singleBatch", Value: true},
	}
}

func (mongoRemoteDeletes) due(now time.Time, limit int) (batch []remoteDelete, err error) {
	err = queryNodes(remoteDeleteMaxTime, dueRemoteDeletesCmd(now, limit), func(ctx context.Context, cur *mongo.Cursor) error {
		return cur.All(ctx, &batch)
	})
	return batch, err
}

func (mongoRemoteDeletes) forNode(nodeId string) (recs []remoteDelete, err error) {
	c, err := remoteDeletesColl()
	if err != nil {
		return nil, err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	cur, err := c.Find(ctx, db.M{"node_id": nodeId})
	if err != nil {
		return nil, err
	}
	err = cur.All(ctx, &recs)
	return recs, err
}

func (mongoRemoteDeletes) remove(nodeId string, location string) error {
	c, err := remoteDeletesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.DeleteOne(ctx, rdKey(nodeId, location))
	return err
}

func (mongoRemoteDeletes) failed(nodeId string, location string, msg string, next time.Time) error {
	c, err := remoteDeletesColl()
	if err != nil {
		return err
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err = c.UpdateOne(ctx, rdKey(nodeId, location), db.M{
		"$inc": db.M{"tries": 1},
		"$set": db.M{"last_error": msg, "next_try": next},
	})
	return err
}

// EnsureRemoteDeleteIndexes creates the indexes of the collection
// RemoteDeletes: node_id_1_location_1 (unique) and next_try_1.
func EnsureRemoteDeleteIndexes() error {
	return rdStore.ensureIndexes()
}

// s3Address returns the bucket and the endpoint URL of an S3 location as
// S3Upload and S3Delete hand them to their script: as the values of
// --bucket= and --s3endpoint= after the argument string is split at white
// space.
func s3Address(lc *conf.LocationConfig) (bucket string, url string) {
	arg := func(name string, v string) string {
		return strings.TrimPrefix(strings.Fields("--" + name + "=" + v)[0], "--"+name+"=")
	}
	return arg("bucket", lc.Bucket), arg("s3endpoint", lc.URL)
}

// remoteDeleteKeep says why the objects at location lc are kept on node
// delete: lc has KeepOnNodeDelete, or a location with KeepOnNodeDelete has
// the same bucket and URL (see s3Address); "" if they are deleted.
func remoteDeleteKeep(lc *conf.LocationConfig) string {
	if lc.KeepOnNodeDelete {
		return "KeepOnNodeDelete"
	}
	bucket, url := s3Address(lc)
	ids := make([]string, 0, len(conf.LocationsMap))
	for id := range conf.LocationsMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if o := conf.LocationsMap[id]; o != nil && o.KeepOnNodeDelete {
			if b, u := s3Address(o); b == bucket && u == url {
				return fmt.Sprintf("location %s has the same bucket and URL and KeepOnNodeDelete", id)
			}
		}
	}
	return ""
}

// rdAddr formats a bucket or URL of a record, nil as (none).
func rdAddr(s *string) string {
	if s == nil {
		return "(none)"
	}
	return fmt.Sprintf("%q", *s)
}

// remoteDeleteTargets returns the objects <id>.data deleted with node n: at
// the locations where n's locations list says stored, configured with type
// S3 and not kept (see remoteDeleteKeep). None if n is a virtual node or its
// file.path names another node's data file (copy or subset node, see
// dataOwner); an object stored under such a node's own id is kept. why says
// why there are none, "" if there are some or n is stored nowhere.
func remoteDeleteTargets(n *Node) (targets []remoteDeleteTarget, why string) {
	if n.File.Virtual {
		return nil, "virtual node, it has no object of its own"
	}
	if owner, _ := dataOwner(n); owner != n.Id {
		return nil, fmt.Sprintf("its file.path names the data file of node %s (copy or subset node); an object under its own id is not deleted", owner)
	}
	seen := map[string]bool{}
	for _, loc := range n.Locations {
		if !loc.Stored || seen[loc.ID] {
			continue
		}
		seen[loc.ID] = true
		lc, ok := conf.LocationsMap[loc.ID]
		switch {
		case !ok || lc == nil:
			rdInfof("(Node->Delete) keeping the object of %s at %s: location not configured", n.Id, loc.ID)
		case lc.Type != "S3":
			rdInfof("(Node->Delete) keeping the object of %s at %s: type %s, only S3 objects are deleted", n.Id, loc.ID, lc.Type)
		default:
			if keep := remoteDeleteKeep(lc); keep != "" {
				rdInfof("(Node->Delete) keeping the object of %s at %s: %s", n.Id, loc.ID, keep)
				continue
			}
			bucket, url := s3Address(lc)
			targets = append(targets, remoteDeleteTarget{Location: loc.ID, Bucket: bucket, URL: url})
		}
	}
	return targets, ""
}

// queueRemoteDeletes writes the records for the objects of node (see
// remoteDeleteTargets) before Delete removes the node record; refs nodes
// still use its data file after the hand-over (newOwner took it over), then
// nothing is queued. The caller holds the node lock; the node is loaded
// again under it, since node may have been loaded before (by the request or
// the node reaper) and an upload may have recorded a location since.
// Nothing here fails the delete: an error is logged per location and that
// object is left behind.
func (node *Node) queueRemoteDeletes(refs int, newOwner string) {
	if refs != 0 {
		if newOwner != "" {
			rdInfof("(Node->Delete) keeping the remote objects of %s: its data file was handed over to node %s (%d node(s) use it)", node.Id, newOwner, refs)
		} else {
			rdInfof("(Node->Delete) keeping the remote objects of %s: %d other node(s) refer to its data file", node.Id, refs)
		}
		return
	}
	cur, err := loadAny(node.Id)
	if err != nil {
		if db.IsNotFound(err) {
			logger.Debug(2, "(Node->Delete) %s is gone already, no remote objects queued", node.Id)
			return
		}
		rdErrorf("(Node->Delete) cannot load %s again, queueing the remote deletes from the node as loaded before: %s", node.Id, err.Error())
		cur = node
	}
	targets, why := remoteDeleteTargets(cur)
	if why != "" {
		rdInfof("(Node->Delete) keeping the remote objects of %s: %s", node.Id, why)
		return
	}
	now := time.Now()
	queued := []string{}
	for _, t := range targets {
		if err = rdStore.add(node.Id, t, now); err != nil {
			rdErrorf("(Node->Delete) cannot queue the delete of the object of %s at %s, it is left behind: %s", node.Id, t.Location, err.Error())
			continue
		}
		queued = append(queued, t.Location)
	}
	if len(queued) != 0 {
		rdInfof("(Node->Delete) queued the delete of the objects of %s at %v%s", node.Id, queued, notBefore(now))
	}
}

// remoteDeleteRefCmd finds one node whose file.path names the data file of
// id: dataReferenceQuery hinted on file.path_1 (an index scan of the
// non-empty file.path keys, no document fetched but a match), id only.
func remoteDeleteRefCmd(id string) bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: dataReferenceQuery(id)},
		{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "_id", Value: 0}}},
		{Key: "hint", Value: fileIndexHint},
		{Key: "limit", Value: 1},
		{Key: "singleBatch", Value: true},
	}
}

// findRemoteDeleteRef returns the id of a node whose file.path names the
// data file of id, "" if there is none; bounded by findCopiesMaxTime, as
// the same query of Delete.
func findRemoteDeleteRef(id string) (ref string, err error) {
	if !onMongo() {
		nodes := Nodes{}
		if _, err = dbFind(dataReferenceQuery(id), &nodes, "", nil); err != nil || len(nodes) == 0 {
			return "", err
		}
		return nodes[0].Id, nil
	}
	err = queryNodes(findCopiesMaxTime, remoteDeleteRefCmd(id), func(ctx context.Context, cur *mongo.Cursor) error {
		if cur.Next(ctx) {
			var d dataFileRef
			if err := cur.Decode(&d); err != nil {
				return err
			}
			ref = d.Id
		}
		return cur.Err()
	})
	return ref, err
}

// remoteDeleteBackoffAfter is the wait after the try that failed with tries
// earlier failures.
func remoteDeleteBackoffAfter(tries int) time.Duration {
	return backoffAfter(tries, remoteDeleteBackoff, remoteDeleteMaxBackoff)
}

// backoffAfter is the wait after a try that failed with tries earlier
// failures: first, doubled with every earlier failure, at most max.
func backoffAfter(tries int, first time.Duration, max time.Duration) time.Duration {
	d := first
	for i := 0; i < tries && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// processRemoteDelete handles record r (see above) at now. stop reports a
// failure without an answer (database error, store unreachable or timed
// out, script failed): the pass ends there. done reports that the record
// was removed (object deleted or kept for good).
func processRemoteDelete(r remoteDelete, now time.Time) (done bool, stop bool) {
	// Delete holds the lock while it writes the record and removes the
	// node; an upload of the id holds it too. Tried again next pass.
	if !locker.NodeLockMgr.TryLockNode(r.NodeId) {
		logger.Debug(2, "(RemoteDelete) %s is locked, trying its object at %s next pass", r.NodeId, r.Location)
		return false, false
	}
	defer locker.NodeLockMgr.UnlockNode(r.NodeId)

	drop := func(why string) (bool, bool) {
		rdInfof("(RemoteDelete) keeping the object of %s at %s, record dropped: %s", r.NodeId, r.Location, why)
		if err := rdStore.remove(r.NodeId, r.Location); err != nil {
			rdErrorf("(RemoteDelete) cannot remove the record of %s at %s: %s", r.NodeId, r.Location, err.Error())
			return false, true
		}
		return true, false
	}
	fail := func(err error, stop bool) (bool, bool) {
		next := now.Add(remoteDeleteBackoffAfter(r.Tries))
		rdErrorf("(RemoteDelete) the object of %s at %s was not deleted (try %d, next at %s): %s", r.NodeId, r.Location, r.Tries+1, next.Format(time.RFC3339), err.Error())
		if ferr := rdStore.failed(r.NodeId, r.Location, err.Error(), next); ferr != nil {
			rdErrorf("(RemoteDelete) cannot record the failure for %s at %s: %s", r.NodeId, r.Location, ferr.Error())
			return false, true
		}
		return false, stop
	}

	if _, err := loadAny(r.NodeId); err == nil {
		return drop("the node exists (its delete failed)")
	} else if !db.IsNotFound(err) {
		return fail(fmt.Errorf("cannot look up the node: %w", err), true)
	}
	// the data file object only: the other objects belong to the id alone
	objects := r.objectNames()
	if contains(objects, dataObject(r.NodeId)) {
		ref, err := findRemoteDeleteRef(r.NodeId)
		if err != nil {
			return fail(fmt.Errorf("cannot look up the nodes that refer to its data file: %w", err), true)
		}
		if ref == "" {
			// a virtual node made while the node was deleted still reads it
			if ref, err = virtualReference(r.NodeId); err != nil {
				return fail(fmt.Errorf("cannot look up the virtual nodes that use it: %w", err), true)
			}
		}
		if ref != "" {
			if len(objects) == 1 {
				return drop(fmt.Sprintf("node %s refers to its data file", ref))
			}
			rdInfof("(RemoteDelete) keeping the object %s at %s: node %s refers to its data file", dataObject(r.NodeId), r.Location, ref)
			rest := []string{}
			for _, o := range objects {
				if o != dataObject(r.NodeId) {
					rest = append(rest, o)
				}
			}
			objects = rest
		}
	}
	lc, ok := conf.LocationsMap[r.Location]
	switch {
	case !ok || lc == nil:
		return drop("location not configured")
	case lc.Type != "S3":
		return drop("location type " + lc.Type + ", only S3 objects are deleted")
	}
	if keep := remoteDeleteKeep(lc); keep != "" {
		return drop(keep)
	}
	// the location may point elsewhere now than when the record was written
	if bucket, url := s3Address(lc); r.Bucket == nil || r.URL == nil || *r.Bucket != bucket || *r.URL != url {
		return drop(fmt.Sprintf("the location now has bucket %q and URL %q, the record was written for bucket %s and URL %s", bucket, url, rdAddr(r.Bucket), rdAddr(r.URL)))
	}
	// a failure keeps the record with all its objects: deleting an object
	// that is gone already succeeds
	for _, o := range objects {
		var err error
		if o == dataObject(r.NodeId) {
			err = s3Delete(r.NodeId, lc)
		} else {
			err = s3DeleteObject(o, lc)
		}
		if err != nil {
			// a refusal for this object: the pass goes on
			return fail(fmt.Errorf("%s: %w", o, err), !errors.Is(err, errS3ObjectError))
		}
	}
	if len(objects) == 1 && objects[0] == dataObject(r.NodeId) {
		rdInfof("(RemoteDelete) deleted the object of %s at %s", r.NodeId, r.Location)
	} else {
		rdInfof("(RemoteDelete) deleted the objects %v of %s at %s", objects, r.NodeId, r.Location)
	}
	if err := rdStore.remove(r.NodeId, r.Location); err != nil {
		// deleted again (already absent) next time
		rdErrorf("(RemoteDelete) cannot remove the record of %s at %s: %s", r.NodeId, r.Location, err.Error())
		return false, true
	}
	return true, false
}

// RunRemoteDeletes is one pass of the worker: it reads the records due at
// now (at most remoteDeleteBatch, longest due first) and handles them in
// turn, until the first failure without an answer. done counts the records
// removed.
func RunRemoteDeletes(now time.Time) (done int, err error) {
	batch, err := rdStore.due(now, remoteDeleteBatch)
	if err != nil {
		return 0, fmt.Errorf("cannot read the due remote deletes: %w", err)
	}
	for _, r := range batch {
		ok, stop := processRemoteDelete(r, now)
		if ok {
			done++
		}
		if stop {
			return done, fmt.Errorf("pass stopped at the object of %s at %s, the rest waits for the next pass", r.NodeId, r.Location)
		}
	}
	return done, nil
}

// startRemoteDeletes runs the passes in the background, the first once
// cache.Initialize has run, then every remoteDeleteInterval, until stop is
// called; stop returns once the worker has ended. The indexes are created
// before the first pass, and again before every pass until that worked.
func startRemoteDeletes() (stop func()) {
	quit, exited := make(chan struct{}), make(chan struct{})
	var once sync.Once
	go func() {
		defer close(exited)
		select {
		case <-cacheInitialized():
		case <-quit:
			return
		}
		indexed := false
		for {
			if !indexed {
				if err := rdStore.ensureIndexes(); err != nil {
					rdErrorf("(RemoteDelete) cannot create the indexes of %s, pass skipped: %s", remoteDeletesCollection, err.Error())
				} else {
					indexed = true
				}
			}
			if indexed {
				if done, err := RunRemoteDeletes(time.Now()); err != nil {
					rdErrorf("(RemoteDelete) %d record(s) done; %s", done, err.Error())
				} else if done > 0 {
					rdInfof("(RemoteDelete) %d record(s) done", done)
				}
			}
			select {
			case <-time.After(remoteDeleteInterval):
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

// logRemoteDeleteLocations logs one line per configured location of type
// S3: whether the objects there are deleted or kept on node delete (see
// remoteDeleteKeep).
func logRemoteDeleteLocations() {
	ids := make([]string, 0, len(conf.LocationsMap))
	for id := range conf.LocationsMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		lc := conf.LocationsMap[id]
		if lc == nil || lc.Type != "S3" {
			continue
		}
		bucket, url := s3Address(lc)
		if keep := remoteDeleteKeep(lc); keep != "" {
			rdInfof("(InitRemoteDeletes) S3 location %s (bucket %q, URL %q): objects are kept on node delete (%s)", id, bucket, url, keep)
		} else {
			rdInfof("(InitRemoteDeletes) S3 location %s (bucket %q, URL %q): objects are deleted on node delete", id, bucket, url)
		}
	}
}

// InitRemoteDeletes starts the remote delete worker if [Cache] delete_remote
// is on, after logging what happens at each S3 location; stop ends the
// worker (see startRemoteDeletes), nil if it was not started.
func InitRemoteDeletes() (stop func()) {
	if !conf.DELETE_REMOTE {
		return nil
	}
	if d := remoteDeleteDelay(); d > 0 {
		rdInfof("(InitRemoteDeletes) deleting the objects of deleted nodes at their S3 locations in the background, %s after the node was deleted", d)
	} else {
		rdInfof("(InitRemoteDeletes) deleting the objects of deleted nodes at their S3 locations in the background")
	}
	logRemoteDeleteLocations()
	return startRemoteDeletes()
}

// s3DeleteTimeout bounds one run of boto-s3-delete.py (S3Delete); replaced
// in tests.
var s3DeleteTimeout = time.Minute

// s3Delete deletes the object of a node at an S3 location (S3Delete);
// replaced in tests.
var s3Delete = S3Delete

// s3DeleteObject deletes an object by name at an S3 location
// (S3DeleteObject); replaced in tests.
var s3DeleteObject = S3DeleteObject

// S3Delete deletes the data file object <uuid>.data of node uuid at an S3
// location (S3DeleteObject).
func S3Delete(uuid string, location *conf.LocationConfig) (err error) {
	return S3DeleteObject(dataObject(uuid), location)
}

// S3DeleteObject deletes the object name at an S3 location with
// boto-s3-delete.py; nil if the store deleted it or has no such object.
// err wraps errS3ObjectError if the store refused the request with a client
// error (exit status 4: access denied, bad request). Otherwise err is set if
// there is no answer: the script could not run, failed otherwise (no
// connection, server error, ...) or did not finish within s3DeleteTimeout
// (it is killed then). With [Cache] s3_go_client the server sends the
// request itself (s3DeleteGo), with the same outcomes.
func S3DeleteObject(name string, location *conf.LocationConfig) (err error) {
	if conf.S3_GO_CLIENT {
		return s3DeleteGo(name, location)
	}
	ctx, cancel := context.WithTimeout(context.Background(), s3DeleteTimeout)
	defer cancel()
	argString := fmt.Sprintf("boto-s3-delete.py --bucket=%s --region=%s --objectname=%s --s3endpoint=%s",
		location.Bucket, location.Region, name, location.URL)
	args := strings.Fields(argString)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	// a child of the script may keep stdout open after the kill
	cmd.WaitDelay = time.Second

	// passing parameters to external program via ENV variables
	cmd.Env = s3Env(location)

	_, err = cmd.Output()
	if ctx.Err() != nil {
		return fmt.Errorf("no answer within %s", s3DeleteTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == s3ObjectErrorExit {
		return fmt.Errorf("%w: %w", errS3ObjectError, scriptErr(err))
	}
	if err != nil {
		return scriptErr(err)
	}
	return nil
}
