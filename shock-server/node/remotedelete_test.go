package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// rdelMem is the RemoteDeletes collection in memory.
type rdelMem struct {
	mu      sync.Mutex
	recs    map[string]*remoteDelete
	ensures int
	addErr  map[string]error // fails add at a location
}

func rdelKey(id, loc string) string { return id + "|" + loc }

func (m *rdelMem) ensureIndexes() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensures++
	return nil
}

func (m *rdelMem) add(id string, t remoteDeleteTarget, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.addErr[t.Location]; err != nil {
		return err
	}
	bucket, url := t.Bucket, t.URL
	if r := m.recs[rdelKey(id, t.Location)]; r != nil {
		r.NextTry, r.Bucket, r.URL = remoteDeleteDue(now), &bucket, &url
		if t.ArchiveSha256 != "" {
			r.ArchiveSha256, r.ArchiveSize = t.ArchiveSha256, t.ArchiveSize
		}
		if !contains(r.Objects, t.objectName(id)) {
			r.Objects = append(r.Objects, t.objectName(id))
		}
		return nil
	}
	m.recs[rdelKey(id, t.Location)] = &remoteDelete{NodeId: id, Location: t.Location, Bucket: &bucket, URL: &url, Objects: []string{t.objectName(id)}, Queued: now, NextTry: remoteDeleteDue(now), ArchiveSha256: t.ArchiveSha256, ArchiveSize: t.ArchiveSize}
	return nil
}

// rdelTarget is the object at the configured location loc, addressed as now.
func rdelTarget(loc string) remoteDeleteTarget {
	bucket, url := s3Address(conf.LocationsMap[loc])
	return remoteDeleteTarget{Location: loc, Bucket: bucket, URL: url}
}

func (m *rdelMem) due(now time.Time, limit int) (batch []remoteDelete, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.recs {
		if !r.NextTry.After(now) {
			batch = append(batch, *r)
		}
	}
	sort.SliceStable(batch, func(i, j int) bool {
		if !batch[i].NextTry.Equal(batch[j].NextTry) {
			return batch[i].NextTry.Before(batch[j].NextTry)
		}
		return batch[i].NodeId+batch[i].Location < batch[j].NodeId+batch[j].Location
	})
	if len(batch) > limit {
		batch = batch[:limit]
	}
	return batch, nil
}

func (m *rdelMem) forNode(id string) (recs []remoteDelete, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.recs {
		if r.NodeId == id {
			recs = append(recs, *r)
		}
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Location < recs[j].Location })
	return recs, nil
}

func (m *rdelMem) remove(id, loc string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recs, rdelKey(id, loc))
	return nil
}

func (m *rdelMem) failed(id, loc, msg string, next time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.recs[rdelKey(id, loc)]; r != nil {
		r.Tries++
		r.LastError = msg
		r.NextTry = next
	}
	return nil
}

func (m *rdelMem) get(id, loc string) (remoteDelete, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[rdelKey(id, loc)]
	if r == nil {
		return remoteDelete{}, false
	}
	return *r, true
}

func (m *rdelMem) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.recs)
}

// rdelStore is a delStore that also answers the expired-node query of the
// node reaper (NodeReaper.getQuery).
type rdelStore struct{ *delStore }

func (s *rdelStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	if _, ok := q["$and"]; ok {
		now := time.Now()
		s.mu.Lock()
		defer s.mu.Unlock()
		*results = Nodes{}
		for _, n := range s.nodes {
			if !n.Expiration.IsZero() && n.Expiration.Before(now) {
				*results = append(*results, copyNode(n))
			}
		}
		return len(*results), nil
	}
	return s.delStore.Find(q, results, order, page)
}

// rdelT is the setup of a test: the auto_upload_release setup of s3pEnv
// (bucket b, default location "s3"), a node store that deletes nodes (ds),
// the records in memory (m), delete_remote on, a location "s3keep" with
// KeepOnNodeDelete (bucket "archive"), and s3Delete deleting from b unless delErr is set.
type rdelT struct {
	gs      *guardStore
	ds      *delStore
	b       *s3pBucket
	m       *rdelMem
	mu      sync.Mutex
	delErr  error
	deletes []string // "<id>@<location>" for every s3Delete
}

func rdelEnv(t *testing.T) *rdelT {
	t.Helper()
	gs, b := s3pEnv(t)
	ds := &delStore{guardStore: gs, failSave: map[string]error{}, saveScript: map[string][]error{}}
	store = &rdelStore{ds} // restored by s3pEnv
	e := &rdelT{gs: gs, ds: ds, b: b, m: &rdelMem{recs: map[string]*remoteDelete{}}}
	prevStore, prevDelete, prevOn, prevInterval, prevInit := rdStore, s3Delete, conf.DELETE_REMOTE, remoteDeleteInterval, cacheInitialized
	t.Cleanup(func() {
		rdStore, s3Delete, conf.DELETE_REMOTE, remoteDeleteInterval, cacheInitialized = prevStore, prevDelete, prevOn, prevInterval, prevInit
	})
	rdStore, conf.DELETE_REMOTE = e.m, true
	conf.LocationsMap["s3keep"] = &conf.LocationConfig{ID: "s3keep", Type: "S3", Persistent: true, KeepOnNodeDelete: true, Bucket: "archive"}
	s3Delete = func(uuid string, lc *conf.LocationConfig) error {
		e.mu.Lock()
		e.deletes = append(e.deletes, uuid+"@"+lc.ID)
		err := e.delErr
		e.mu.Unlock()
		if err != nil {
			return err
		}
		b.mu.Lock()
		delete(b.objects, uuid)
		b.mu.Unlock()
		return nil
	}
	return e
}

func (e *rdelT) deleted() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.deletes...)
}

func (e *rdelT) hasObject(id string) bool {
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	_, ok := e.b.objects[id]
	return ok
}

// rdelStored stores node id, uploads it to "s3" and releases its data file.
func (e *rdelT) rdelStored(t *testing.T, id string) {
	t.Helper()
	s3pNode(t, e.gs, id)
	s3pProcess(id)
	if !assert.True(t, s3pLoad(t, e.gs, id).storedAt("s3")) || !assert.True(t, e.hasObject(id)) {
		t.FailNow()
	}
}

// rdelSetLocations replaces the locations of the stored node id.
func (e *rdelT) rdelSetLocations(t *testing.T, id string, locs ...Location) {
	t.Helper()
	n := s3pLoad(t, e.gs, id)
	n.Locations = locs
	mustOK(t, e.gs.memStore.Upsert(n))
}

// rdelRead reads the data of node id as a client does (FileReader).
func rdelRead(t *testing.T, id string) string {
	t.Helper()
	n, err := Load(id)
	mustOK(t, err)
	r, err := n.FileReader()
	if err != nil {
		return "ERR: " + err.Error()
	}
	defer r.Close()
	body, _ := io.ReadAll(io.NewSectionReader(r, 0, n.File.Size))
	return string(body)
}

// Deleting a node stored at S3 queues its object before the node record is
// removed, deletes nothing in the request, and the next pass of the worker
// deletes the object and the record.
func TestRdelDeleteStoredNode(t *testing.T) {
	e := rdelEnv(t)
	id := uid("rdel-stored")
	e.rdelStored(t, id)

	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	assert.False(t, e.ds.has(id), "node gone")
	r, ok := e.m.get(id, "s3")
	if assert.True(t, ok, "queued") {
		assert.Zero(t, r.Tries)
	}
	assert.Equal(t, 1, e.m.count())
	assert.True(t, e.hasObject(id), "not deleted in the request")
	assert.Empty(t, e.deleted())

	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.False(t, e.hasObject(id), "object deleted")
	assert.Zero(t, e.m.count(), "record removed")
	assert.Equal(t, []string{id + "@s3"}, e.deleted())
	assert.True(t, lockFree(id))
}

// The node reaper deletes an expired node through Delete: its object is
// queued and deleted like that of a deleted node; a node not expired yet is
// left alone.
func TestRdelExpiry(t *testing.T) {
	e := rdelEnv(t)
	expired, alive := uid("rdel-expired"), uid("rdel-alive")
	for id, at := range map[string]time.Time{expired: time.Now().Add(-time.Hour), alive: time.Now().Add(time.Hour)} {
		e.rdelStored(t, id)
		n := s3pLoad(t, e.gs, id)
		n.Expiration = at
		mustOK(t, e.gs.memStore.Upsert(n))
	}

	(&NodeReaper{}).pass()

	assert.False(t, e.ds.has(expired), "expired node deleted")
	assert.True(t, e.ds.has(alive))
	_, ok := e.m.get(expired, "s3")
	assert.True(t, ok, "queued")
	assert.Equal(t, 1, e.m.count())

	_, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.False(t, e.hasObject(expired), "object of the expired node deleted")
	assert.True(t, e.hasObject(alive))
	assert.Zero(t, e.m.count())
}

// With delete_remote off nothing is queued and the worker is not started.
func TestRdelSettingOff(t *testing.T) {
	e := rdelEnv(t)
	conf.DELETE_REMOTE = false
	id := uid("rdel-off")
	e.rdelStored(t, id)

	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	assert.Zero(t, e.m.count(), "nothing queued")
	assert.True(t, e.hasObject(id))

	ready := make(chan struct{})
	close(ready)
	cacheInitialized = func() <-chan struct{} { return ready }
	InitRemoteDeletes()
	time.Sleep(100 * time.Millisecond)
	e.m.mu.Lock()
	assert.Zero(t, e.m.ensures, "worker not started")
	e.m.mu.Unlock()
	assert.Empty(t, e.deleted())
}

// Only stored S3 locations without KeepOnNodeDelete take part: an object at
// a KeepOnNodeDelete location, at a location of another type, at an
// unconfigured location or not stored stays.
func TestRdelKeepOnNodeDelete(t *testing.T) {
	e := rdelEnv(t)
	id := uid("rdel-keep-mixed")
	e.rdelStored(t, id)
	e.rdelSetLocations(t, id,
		Location{ID: "s3keep", Stored: true},
		Location{ID: "tsm", Stored: true},
		Location{ID: "azure", Stored: true},
		Location{ID: "gone", Stored: true},
		Location{ID: "local"}, // S3, not stored
		Location{ID: "s3", Stored: true})
	_, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.Equal(t, 1, e.m.count())
	_, ok := e.m.get(id, "s3")
	assert.True(t, ok)
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, []string{id + "@s3"}, e.deleted())

	// stored only at the KeepOnNodeDelete location
	only := uid("rdel-keep-only")
	s3pNode(t, e.gs, only)
	e.rdelSetLocations(t, only, Location{ID: "s3keep", Stored: true})
	e.b.objects[only] = s3pContent
	deleted, err := deleteNode(t, only)
	assert.NoError(t, err)
	assert.True(t, deleted)
	assert.Zero(t, e.m.count(), "nothing queued")
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.True(t, e.hasObject(only), "object kept")
	assert.Equal(t, []string{id + "@s3"}, e.deleted())

	// a record queued before the location got KeepOnNodeDelete is dropped
	late := uid("rdel-keep-late")
	mustOK(t, e.m.add(late, rdelTarget("s3keep"), time.Now()))
	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Zero(t, e.m.count())
	assert.Equal(t, []string{id + "@s3"}, e.deleted(), "no delete at s3keep")
}

// Copy nodes never queue the data file object. A node deleted while a copy
// node uses its data file stays as the data holder with its object; when the
// last copy node is deleted, the holder goes and its object is deleted.
func TestRdelCopyNodeKeepsObject(t *testing.T) {
	e := rdelEnv(t)
	src, cp, cp2 := uid("rdel-copied"), uid("rdel-copy"), uid("rdel-copy2")
	e.rdelStored(t, src)
	s3pAssertReleased(t, src)
	for _, id := range []string{cp, cp2} {
		c := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
		c.File.Size = int64(len(s3pContent))
		mustOK(t, c.Mkdir())
		p := c.Path()
		t.Cleanup(func() { os.RemoveAll(p) })
		if id == cp2 {
			c.Locations = []Location{{ID: "s3", Stored: true}} // e.g. set through the locations API
		}
		mustOK(t, e.gs.memStore.Upsert(c))
	}

	_, err := deleteNode(t, cp2)
	assert.NoError(t, err)
	assert.False(t, e.ds.has(cp2))
	assert.Zero(t, e.m.count(), "copy node: nothing queued")
	assert.False(t, isDataHolder(src), "another copy node uses the data file")

	deleted, err := deleteNode(t, src)
	assert.NoError(t, err)
	assert.True(t, deleted)
	assert.True(t, isDataHolder(src), "kept as data holder")
	_, err = Load(src)
	assert.True(t, db.IsNotFound(err), "not found for the API")
	assert.Equal(t, dataPath(src), e.ds.path(cp), "copy node unchanged")
	assert.Zero(t, e.m.count(), "data holder: nothing queued")
	assert.Equal(t, s3pContent, rdelRead(t, cp))

	// a cache reaper pass: the cached copy of the holder is kept, a node
	// uses it
	inPass(t, storeIDs(e.gs.memStore)...)
	d, release := cacheEvictionGuard(src)
	assert.NotEqual(t, cache.GuardEvict, d)
	assert.NotEqual(t, cache.GuardDrop, d)
	assert.Nil(t, release)
	assert.Equal(t, s3pContent, rdelRead(t, cp), "the copy still reads")
	assert.Empty(t, e.b.downloads)

	_, err = deleteNode(t, cp)
	assert.NoError(t, err)
	assert.False(t, e.ds.has(src), "holder removed with its last copy node")
	assert.NoDirExists(t, getPath(src))
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, []string{src + "@s3"}, e.deleted())
	assert.False(t, e.hasObject(src), "object of the holder deleted")
}

// A failed remote delete does not fail the node delete; the record stays
// with tries and the error, is not tried again before its backoff, and a
// later pass deletes the object. A refusal for one object (4xx) lets the
// pass go on; a failure without an answer stops it.
func TestRdelRemoteDeleteFails(t *testing.T) {
	e := rdelEnv(t)
	a, b := uid("rdel-fail-a"), uid("rdel-fail-b")
	for _, id := range []string{a, b} {
		e.rdelStored(t, id)
		deleted, err := deleteNode(t, id)
		assert.NoError(t, err)
		assert.True(t, deleted)
		assert.False(t, e.ds.has(id))
	}
	// both due at the same time: processed in id order
	first, second := a, b
	if b < a {
		first, second = b, a
	}
	now := time.Now().Add(time.Second)
	for _, id := range []string{a, b} {
		e.m.recs[rdelKey(id, "s3")].NextTry = now.Add(-time.Second)
	}

	// no answer: the pass stops at the first record
	e.delErr = errors.New("exit status 1: Could not connect to the endpoint URL")
	done, err := RunRemoteDeletes(now)
	assert.Error(t, err)
	assert.Zero(t, done)
	assert.Equal(t, []string{first + "@s3"}, e.deleted())
	r, _ := e.m.get(first, "s3")
	assert.Equal(t, 1, r.Tries)
	assert.Contains(t, r.LastError, "Could not connect")
	assert.Equal(t, now.Add(remoteDeleteBackoff), r.NextTry)
	r, _ = e.m.get(second, "s3")
	assert.Zero(t, r.Tries, "not tried")

	// a refusal for the object: the pass goes on
	e.delErr = fmt.Errorf("%w: exit status 4: AccessDenied", errS3ObjectError)
	e.deletes = nil
	done, err = RunRemoteDeletes(now)
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.Equal(t, []string{second + "@s3"}, e.deleted(), "the first is not due")
	r, _ = e.m.get(second, "s3")
	assert.Equal(t, 1, r.Tries)
	assert.Contains(t, r.LastError, "AccessDenied")
	assert.True(t, e.hasObject(a) && e.hasObject(b))

	// the second failure doubles the backoff
	e.deletes = nil
	later := now.Add(remoteDeleteBackoff)
	_, err = RunRemoteDeletes(later)
	assert.NoError(t, err)
	assert.Len(t, e.deleted(), 2)
	r, _ = e.m.get(first, "s3")
	assert.Equal(t, 2, r.Tries)
	assert.Equal(t, later.Add(2*remoteDeleteBackoff), r.NextTry)

	// the store answers again
	e.delErr = nil
	done, err = RunRemoteDeletes(later.Add(2 * remoteDeleteBackoff))
	assert.NoError(t, err)
	assert.Equal(t, 2, done)
	assert.Zero(t, e.m.count())
	assert.False(t, e.hasObject(a) || e.hasObject(b))

	assert.Equal(t, 5*time.Minute, remoteDeleteBackoffAfter(0))
	assert.Equal(t, 10*time.Minute, remoteDeleteBackoffAfter(1))
	assert.Equal(t, 24*time.Hour, remoteDeleteBackoffAfter(40))
}

// A record present when the worker starts (e.g. written before a restart)
// is processed once cache.Initialize has run, after the indexes are made.
func TestRdelRestart(t *testing.T) {
	e := rdelEnv(t)
	id := uid("rdel-restart")
	e.b.objects[id] = s3pContent
	mustOK(t, e.m.add(id, rdelTarget("s3"), time.Now().Add(-time.Hour)))
	ready := make(chan struct{})
	cacheInitialized = func() <-chan struct{} { return ready }
	remoteDeleteInterval = time.Hour

	stop := startRemoteDeletes()
	t.Cleanup(stop)
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, e.deleted(), "waits for cache.Initialize")
	close(ready)
	deadline := time.Now().Add(5 * time.Second)
	for e.m.count() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.Zero(t, e.m.count(), "record processed")
	assert.False(t, e.hasObject(id))
	e.m.mu.Lock()
	assert.Equal(t, 1, e.m.ensures)
	e.m.mu.Unlock()
}

// A record whose node still exists (its delete failed after the record was
// written) or whose data file another node refers to is dropped and the
// object kept. A record of a locked id is left for the next pass; a
// database error keeps the record and stops the pass.
func TestRdelRecordKeptWhileDataInUse(t *testing.T) {
	e := rdelEnv(t)

	failed := uid("rdel-failed-delete")
	e.rdelStored(t, failed)
	e.ds.deleteErr = errors.New("connection reset")
	deleted, err := deleteNode(t, failed)
	assert.Error(t, err)
	assert.False(t, deleted)
	e.ds.deleteErr = nil
	assert.True(t, e.ds.has(failed))
	_, ok := e.m.get(failed, "s3")
	assert.True(t, ok, "queued before the node delete failed")
	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done, "dropped")
	assert.Zero(t, e.m.count())
	assert.True(t, e.hasObject(failed), "object kept")
	assert.Equal(t, s3pContent, rdelRead(t, failed))

	// another node refers to the data file of the id
	gone, user := uid("rdel-referenced"), uid("rdel-referrer")
	e.b.objects[gone] = s3pContent
	e.gs.memStore.Upsert(&Node{Id: user, Indexes: Indexes{}, File: fileWith(nil, dataPath(gone))})
	mustOK(t, e.m.add(gone, rdelTarget("s3"), time.Now()))
	done, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.True(t, e.hasObject(gone), "object kept")

	// locked: next pass
	busy := uid("rdel-busy")
	e.b.objects[busy] = s3pContent
	mustOK(t, e.m.add(busy, rdelTarget("s3"), time.Now()))
	mustOK(t, locker.NodeLockMgr.LockNode(busy))
	done, err = RunRemoteDeletes(time.Now())
	locker.NodeLockMgr.UnlockNode(busy)
	assert.NoError(t, err)
	assert.Zero(t, done)
	r, ok := e.m.get(busy, "s3")
	assert.True(t, ok)
	assert.Zero(t, r.Tries)

	// the lookups fail: kept, pass stopped
	e.gs.loadErr = busy
	_, err = RunRemoteDeletes(time.Now())
	assert.Error(t, err)
	r, _ = e.m.get(busy, "s3")
	assert.Equal(t, 1, r.Tries)
	assert.Contains(t, r.LastError, "connection refused")
	e.gs.loadErr = ""
	e.ds.findErr = errors.New("operation exceeded time limit")
	_, err = RunRemoteDeletes(r.NextTry)
	assert.Error(t, err)
	r, _ = e.m.get(busy, "s3")
	assert.Equal(t, 2, r.Tries)
	assert.Contains(t, r.LastError, "time limit")
	e.ds.findErr = nil
	assert.Empty(t, e.deleted())
	assert.True(t, e.hasObject(busy))

	done, err = RunRemoteDeletes(r.NextTry)
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.False(t, e.hasObject(busy))
}

// A node deleted while its upload runs: Delete waits for the node lock that
// the upload holds, and queues the object the upload recorded, although the
// node was loaded (by the request) before the upload saved its location. A
// node deleted while its upload is queued is not uploaded at all.
func TestRdelDeleteDuringHeldUpload(t *testing.T) {
	e := rdelEnv(t)
	id := uid("rdel-held")
	s3pNode(t, e.gs, id)
	stale, err := Load(id) // as the request loaded it
	mustOK(t, err)

	started, hold := make(chan struct{}), make(chan struct{})
	upload := s3Upload
	s3Upload = func(uuid string, n *Node, loc *conf.LocationConfig) (error, bool) {
		close(started)
		<-hold
		return upload(uuid, n, loc)
	}
	uploaded := make(chan struct{})
	go func() { s3pProcess(id); close(uploaded) }()
	<-started
	deleteErr := make(chan error, 1)
	go func() { _, err := stale.Delete(); deleteErr <- err }()
	select {
	case <-deleteErr:
		t.Fatal("Delete did not wait for the upload")
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	<-uploaded
	assert.NoError(t, <-deleteErr)
	assert.False(t, e.ds.has(id))
	assert.True(t, e.hasObject(id), "written by the upload")
	_, ok := e.m.get(id, "s3")
	assert.True(t, ok, "the object the upload recorded is queued")
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.False(t, e.hasObject(id), "no object afterwards")

	// queued, deleted before the worker takes it
	queued := uid("rdel-queued")
	s3pNode(t, e.gs, queued)
	_, err = deleteNode(t, queued)
	assert.NoError(t, err)
	s3pProcess(queued)
	assert.False(t, e.hasObject(queued), "not uploaded")
	assert.NotContains(t, e.b.uploads, queued)
	assert.Zero(t, e.m.count())
}

// rdelFakeBoto writes stand-ins for the boto3 and botocore modules that
// boto-s3-delete.py imports and returns their directory. delete_object
// answers as $RDEL_DELETE says ({"status": 403, "code": "AccessDenied"}: a
// ClientError, {"raise": "..."}: another exception, {}: deleted) and appends
// its arguments, those of boto3.client and whether the credentials are in
// the environment to $RDEL_CALLS.
func rdelFakeBoto(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range map[string]string{
		"botocore/__init__.py": "from . import exceptions\n",
		"botocore/exceptions.py": `class ClientError(Exception):
    def __init__(self, error_response, operation_name):
        self.response = error_response
        super().__init__('An error occurred (%s) when calling the %s operation' % (error_response.get('Error', {}).get('Code'), operation_name))
`,
		"boto3/__init__.py": `import json, os
import botocore.exceptions

def _log(entry):
    with open(os.environ['RDEL_CALLS'], 'a') as f:
        f.write(json.dumps(entry) + '\n')

class _Client:
    def delete_object(self, **kw):
        _log({'delete_object': kw})
        spec = json.loads(os.environ['RDEL_DELETE'])
        if 'raise' in spec:
            raise Exception(spec['raise'])
        if 'status' in spec:
            raise botocore.exceptions.ClientError({'Error': {'Code': spec['code'], 'Message': 'm'}, 'ResponseMetadata': {'HTTPStatusCode': spec['status']}}, 'DeleteObject')
        return {'ResponseMetadata': {'HTTPStatusCode': 204}}

def client(*a, **k):
    _log({'client': sorted(k.keys()), 'env': os.environ.get('AWS_ACCESS_KEY_ID') == 'AKIAEXAMPLE' and os.environ.get('AWS_SECRET_ACCESS_KEY') == 's3cr3t'})
    return _Client()
`,
	} {
		p := filepath.Join(dir, name)
		mustOK(t, os.MkdirAll(filepath.Dir(p), 0700))
		mustOK(t, os.WriteFile(p, []byte(src), 0600))
	}
	return dir
}

// boto-s3-delete.py exits with 0 for a deleted or absent object, 4 for
// another client error of the store for this request (403, 400, also
// NoSuchBucket) and 1 for no answer; S3Delete maps them to nil,
// errS3ObjectError and an error. The script gets the credentials from the
// environment only and prints nothing to stdout. Runs the real script with
// python3 and stand-in boto3/botocore modules.
func TestRdelScriptExitCodes(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	useLogger()
	script, err := filepath.Abs(filepath.Join("..", "plug-ins", "boto-s3-delete.py"))
	mustOK(t, err)
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("PYTHONPATH", rdelFakeBoto(t))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("RDEL_CALLS", calls)
	t.Setenv("RDEL_PY", py)
	t.Setenv("RDEL_SCRIPT", script)
	fakeTool(t, "boto-s3-delete.py", `exec "$RDEL_PY" "$RDEL_SCRIPT" "$@"`+"\n")
	for _, c := range []struct {
		spec      string
		exit      int
		objectErr bool
	}{
		{`{}`, 0, false},
		{`{"status": 404, "code": "NoSuchKey"}`, 0, false},
		{`{"status": 404, "code": "404"}`, 0, false},
		{`{"status": 404, "code": "NoSuchBucket"}`, 4, true},
		{`{"status": 403, "code": "AccessDenied"}`, 4, true},
		{`{"status": 400, "code": "400"}`, 4, true},
		{`{"status": 500, "code": "InternalError"}`, 1, false},
		{`{"status": 503, "code": "SlowDown"}`, 1, false},
		{`{"status": 429, "code": "TooManyRequests"}`, 1, false},
		{`{"status": 408, "code": "RequestTimeout"}`, 1, false},
		{`{"raise": "Could not connect to the endpoint URL"}`, 1, false},
	} {
		t.Setenv("RDEL_DELETE", c.spec)
		os.Remove(calls)
		cmd := exec.Command(py, script, "--bucket=b", "--objectname=x.data")
		cmd.Env = s3Env(s3pLocation)
		out, rerr := cmd.Output()
		code := 0
		var exit *exec.ExitError
		if errors.As(rerr, &exit) {
			code = exit.ExitCode()
			assert.NotContains(t, string(exit.Stderr), "s3cr3t")
		} else {
			mustOK(t, rerr)
		}
		assert.Equal(t, c.exit, code, "%s: %s", c.spec, scriptErr(rerr))
		assert.Empty(t, string(out), "nothing on stdout")

		os.Remove(calls)
		derr := S3Delete("x", s3pLocation)
		assert.Equal(t, c.exit == 0, derr == nil, "%s: %v", c.spec, derr)
		assert.Equal(t, c.objectErr, errors.Is(derr, errS3ObjectError), "%s: %v", c.spec, derr)
		if derr != nil {
			assert.NotContains(t, derr.Error(), "s3cr3t")
		}
		b, err := os.ReadFile(calls)
		mustOK(t, err)
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if assert.Len(t, lines, 2, c.spec) {
			var client struct {
				Client []string `json:"client"`
				Env    bool     `json:"env"`
			}
			mustOK(t, json.Unmarshal([]byte(lines[0]), &client))
			assert.Equal(t, []string{"endpoint_url", "region_name"}, client.Client, "no credentials as arguments")
			assert.True(t, client.Env, "credentials in the environment")
			assert.JSONEq(t, `{"delete_object": {"Bucket": "b", "Key": "x.data"}}`, lines[1])
		}
	}
}

// S3Delete hands the script the location's bucket, region, endpoint and
// the object <id>.data as arguments and the credentials only in the
// environment; a script that does not answer within s3DeleteTimeout is
// killed and reported as no answer. The script prints no credential.
func TestRdelS3DeleteArgsAndTimeout(t *testing.T) {
	useLogger()
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("RDEL_ARGS", args)
	fakeTool(t, "boto-s3-delete.py", `[ "$AWS_ACCESS_KEY_ID" = AKIAEXAMPLE ] && [ "$AWS_SECRET_ACCESS_KEY" = s3cr3t ] || exit 9
echo "$@" > "$RDEL_ARGS"
`)
	mustOK(t, S3Delete("abc", s3pLocation))
	b, err := os.ReadFile(args)
	mustOK(t, err)
	assert.Equal(t, "--bucket=b --region=r --objectname=abc.data --s3endpoint=http://127.0.0.1:1\n", string(b))

	prev := s3DeleteTimeout
	t.Cleanup(func() { s3DeleteTimeout = prev })
	s3DeleteTimeout = 200 * time.Millisecond
	fakeTool(t, "boto-s3-delete.py", "sleep 10\n")
	start := time.Now()
	err = S3Delete("abc", s3pLocation)
	assert.ErrorContains(t, err, "no answer within")
	assert.False(t, errors.Is(err, errS3ObjectError))
	assert.Less(t, time.Since(start), 5*time.Second)

	src, err := os.ReadFile(filepath.Join("..", "plug-ins", "boto-s3-delete.py"))
	mustOK(t, err)
	printsKey := regexp.MustCompile(`print.*(environ|AWS_|accesskey|keyid)`)
	for i, line := range strings.Split(string(src), "\n") {
		assert.False(t, printsKey.MatchString(line), "line %d prints a credential: %s", i+1, line)
	}
	assert.NotContains(t, string(src), "aws_secret_access_key", "credentials only from the environment")
}
