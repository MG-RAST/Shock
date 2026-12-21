package node

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// rdelLogs records what the remote delete code logs (rdInfof, rdErrorf)
// until the test ends; the returned function lists it.
func rdelLogs(t *testing.T) func() (infos []string, errs []string) {
	t.Helper()
	var mu sync.Mutex
	var i, e []string
	prevInfo, prevErr := rdInfof, rdErrorf
	t.Cleanup(func() { rdInfof, rdErrorf = prevInfo, prevErr })
	rdInfof = func(format string, a ...interface{}) {
		mu.Lock()
		defer mu.Unlock()
		i = append(i, fmt.Sprintf(format, a...))
	}
	rdErrorf = func(format string, a ...interface{}) {
		mu.Lock()
		defer mu.Unlock()
		e = append(e, fmt.Sprintf(format, a...))
	}
	return func() ([]string, []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), i...), append([]string(nil), e...)
	}
}

// rdelMatching returns the lines that contain all of subs.
func rdelMatching(lines []string, subs ...string) (out []string) {
	for _, l := range lines {
		all := true
		for _, s := range subs {
			all = all && strings.Contains(l, s)
		}
		if all {
			out = append(out, l)
		}
	}
	return out
}

// rdelSetExpiration sets the expiration of node id in the store.
func (e *rdelT) rdelSetExpiration(t *testing.T, id string, at time.Time) {
	t.Helper()
	n := s3pLoad(t, e.gs, id)
	n.Expiration = at
	mustOK(t, e.gs.memStore.Upsert(n))
}

// rdelRacePass runs a pass of the node reaper while node id is locked, so
// that the pass has read the expired nodes and waits for that lock; then
// change runs and the lock is released.
func rdelRacePass(t *testing.T, id string, change func()) {
	t.Helper()
	unlock := holdLock(t, id)
	done := make(chan struct{})
	go func() { (&NodeReaper{}).pass(); close(done) }()
	assertWaiting(t, done, "reaper pass while the node is locked")
	change()
	unlock()
	waitFor(t, done, 5*time.Second, "reaper pass")
}

// Review 1 #1: the node reaper reads the expired nodes at the start of its
// pass. A node whose expiration was moved to the future (or removed) before
// the reaper takes its lock is not deleted and its object not queued, with
// delete_remote on and off; a node deleted meanwhile is left alone.
func TestRdelReaperSkipsNodeNoLongerExpired(t *testing.T) {
	e := rdelEnv(t)

	extended := uid("rdel-r-extended")
	e.rdelStored(t, extended)
	e.rdelSetExpiration(t, extended, time.Now().Add(-time.Hour))
	future := time.Now().Add(time.Hour)
	rdelRacePass(t, extended, func() { e.rdelSetExpiration(t, extended, future) })
	assert.True(t, e.ds.has(extended), "extended node kept")
	assert.Zero(t, e.m.count(), "nothing queued")
	_, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.True(t, e.hasObject(extended), "object kept")
	assert.Empty(t, e.deleted())
	assert.Equal(t, s3pContent, rdelRead(t, extended))
	assert.True(t, s3pLoad(t, e.gs, extended).Expiration.Equal(future))

	// delete_remote off, expiration removed
	conf.DELETE_REMOTE = false
	cleared := uid("rdel-r-cleared")
	e.rdelStored(t, cleared)
	e.rdelSetExpiration(t, cleared, time.Now().Add(-time.Hour))
	rdelRacePass(t, cleared, func() { e.rdelSetExpiration(t, cleared, time.Time{}) })
	assert.True(t, e.ds.has(cleared), "node without expiration kept")
	assert.Equal(t, s3pContent, rdelRead(t, cleared))
	conf.DELETE_REMOTE = true

	// deleted by a request meanwhile
	gone := uid("rdel-r-gone")
	e.rdelStored(t, gone)
	e.rdelSetExpiration(t, gone, time.Now().Add(-time.Hour))
	rdelRacePass(t, gone, func() { mustOK(t, e.ds.Delete(db.M{"id": gone})) })
	assert.Zero(t, e.m.count(), "nothing queued")
	assert.True(t, e.hasObject(gone))

	// still expired: deleted as before
	expired := uid("rdel-r-still-expired")
	e.rdelStored(t, expired)
	e.rdelSetExpiration(t, expired, time.Now().Add(-time.Hour))
	rdelRacePass(t, expired, func() {})
	assert.False(t, e.ds.has(expired))
	_, ok := e.m.get(expired, "s3")
	assert.True(t, ok, "queued")
}

// Review 1 #1: with node_data_removal the reaper frees the data file of an
// expired node it did not delete (ExpireNodeFiles); not that of a node whose
// expiration was moved to the future meanwhile: its data file stays and is
// not handed over to its copy node.
func TestRdelReaperNoDataRemovalWhenNoLongerExpired(t *testing.T) {
	e := rdelEnv(t)
	prevRemoval, prevMin := conf.NODE_DATA_REMOVAL, conf.MIN_REPLICA_COUNT
	t.Cleanup(func() { conf.NODE_DATA_REMOVAL, conf.MIN_REPLICA_COUNT = prevRemoval, prevMin })
	conf.NODE_DATA_REMOVAL, conf.MIN_REPLICA_COUNT = true, 1

	src, cp := uid("rdel-r-removal-src"), uid("rdel-r-removal-cp")
	s3pNode(t, e.gs, src) // regular data file
	e.rdelSetLocations(t, src, Location{ID: "s3", Stored: true})
	e.b.objects[src] = s3pContent
	c := &Node{Id: cp, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
	c.File.Size = int64(len(s3pContent))
	mustOK(t, c.Mkdir())
	p := c.Path()
	t.Cleanup(func() { os.RemoveAll(p) })
	mustOK(t, e.gs.memStore.Upsert(c))
	e.rdelSetExpiration(t, src, time.Now().Add(-time.Hour))

	rdelRacePass(t, src, func() { e.rdelSetExpiration(t, src, time.Now().Add(time.Hour)) })
	assert.True(t, e.ds.has(src))
	assert.Equal(t, dataPath(src), e.ds.path(cp), "copy node still uses the data file of src")
	fi, err := os.Lstat(dataPath(src))
	if assert.NoError(t, err) {
		assert.True(t, fi.Mode().IsRegular(), "data file of src in place")
	}
	assert.NoFileExists(t, dataPath(cp))
	assert.Zero(t, e.m.count())
	assert.True(t, e.hasObject(src))
}

// Review 1 #2: the copy nodes found before the hand-over are loaded again
// under their locks. If none uses the data file any more (deleted, or
// pointed elsewhere meanwhile), the data file goes with the node and its
// object is queued and deleted.
func TestRdelHandOverToNobodyQueuesObject(t *testing.T) {
	e := rdelEnv(t)
	logs := rdelLogs(t)
	for _, how := range []string{"deleted", "repointed"} {
		src, cp := uid("rdel-r-nobody-src-"+how), uid("rdel-r-nobody-cp-"+how)
		e.rdelStored(t, src)
		c := &Node{Id: cp, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
		c.File.Size = int64(len(s3pContent))
		mustOK(t, c.Mkdir())
		p := c.Path()
		t.Cleanup(func() { os.RemoveAll(p) })
		mustOK(t, e.gs.memStore.Upsert(c))

		unlock := holdLock(t, cp)
		del := startHandOver(t, src)
		assertWaiting(t, del, "Delete while the copy node is locked")
		if how == "deleted" {
			mustOK(t, e.ds.Delete(db.M{"id": cp}))
		} else {
			n := s3pLoad(t, e.gs, cp)
			n.File.Path = ""
			mustOK(t, e.gs.memStore.Upsert(n))
		}
		unlock()
		mustDelete(t, del)
		assert.False(t, e.ds.has(src), how)
		assert.NoFileExists(t, dataPath(src), how)
		_, ok := e.m.get(src, "s3")
		assert.True(t, ok, "%s: queued", how)

		done, err := RunRemoteDeletes(time.Now())
		assert.NoError(t, err)
		assert.Equal(t, 1, done, how)
		assert.False(t, e.hasObject(src), "%s: object deleted", how)
		infos, _ := logs()
		assert.Empty(t, rdelMatching(infos, src, "refer to its data file"), how)
	}
}

// Review 1 #3: a record that cannot be written is logged for its location
// only; the other locations of the node are queued and logged as queued.
func TestRdelQueueFailureLoggedPerLocation(t *testing.T) {
	e := rdelEnv(t)
	conf.LocationsMap["s3b"] = &conf.LocationConfig{ID: "s3b", Type: "S3", Persistent: true, Bucket: "second"}
	id := uid("rdel-r-partial")
	e.rdelStored(t, id)
	e.rdelSetLocations(t, id, Location{ID: "s3", Stored: true}, Location{ID: "s3b", Stored: true})
	e.m.addErr = map[string]error{"s3": errors.New("connection refused")}
	logs := rdelLogs(t)

	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	_, ok := e.m.get(id, "s3")
	assert.False(t, ok)
	_, ok = e.m.get(id, "s3b")
	assert.True(t, ok, "the other location is queued")

	infos, errs := logs()
	failed := rdelMatching(errs, id, "left behind")
	if assert.Len(t, failed, 1, "%v", errs) {
		assert.Contains(t, failed[0], " at s3,")
		assert.Contains(t, failed[0], "connection refused")
		assert.NotContains(t, failed[0], "s3b")
	}
	assert.Equal(t, []string{"(Node->Delete) queued the delete of the objects of " + id + " at [s3b]"}, rdelMatching(infos, id, "queued"))
}

// Review 2 #1: with delete_remote on, the start (InitRemoteDeletes) logs one
// line per S3 location: objects deleted or kept on node delete, and why.
func TestRdelStartupLogsEachS3Location(t *testing.T) {
	rdelEnv(t)
	cacheInitialized = func() <-chan struct{} { return make(chan struct{}) } // the worker waits
	conf.LocationsMap = map[string]*conf.LocationConfig{
		"s3":      {ID: "s3", Type: "S3", Bucket: "data", URL: "http://s3a:9000"},
		"s3keep":  {ID: "s3keep", Type: "S3", Bucket: "archive", URL: "http://s3a:9000", KeepOnNodeDelete: true},
		"s3alias": {ID: "s3alias", Type: "S3", Bucket: "archive ", URL: "http://s3a:9000"},
		"s3other": {ID: "s3other", Type: "S3", Bucket: "archive", URL: "http://s3b:9000"},
		"azure":   {ID: "azure", Type: "Azure", Bucket: "data"},
		"unset":   nil,
	}
	logs := rdelLogs(t)
	stop := InitRemoteDeletes()
	if assert.NotNil(t, stop) {
		stop()
	}
	infos, errs := logs()
	assert.Empty(t, errs)
	assert.Equal(t, []string{
		`(InitRemoteDeletes) deleting the objects of deleted nodes at their S3 locations in the background`,
		`(InitRemoteDeletes) S3 location s3 (bucket "data", URL "http://s3a:9000"): objects are deleted on node delete`,
		`(InitRemoteDeletes) S3 location s3alias (bucket "archive", URL "http://s3a:9000"): objects are kept on node delete (location s3keep has the same bucket and URL and KeepOnNodeDelete)`,
		`(InitRemoteDeletes) S3 location s3keep (bucket "archive", URL "http://s3a:9000"): objects are kept on node delete (KeepOnNodeDelete)`,
		`(InitRemoteDeletes) S3 location s3other (bucket "archive", URL "http://s3b:9000"): objects are deleted on node delete`,
	}, infos)
}

// Review 2 #2: a location without KeepOnNodeDelete that has the bucket and
// URL of a location with it (as S3Upload addresses them: the value up to
// white space) is kept: nothing is queued for it, and the worker drops a
// record for it without deleting.
func TestRdelSameBucketAsKeepLocationKept(t *testing.T) {
	e := rdelEnv(t)
	conf.LocationsMap["s3alias"] = &conf.LocationConfig{ID: "s3alias", Type: "S3", Persistent: true, Bucket: "archive"}
	conf.LocationsMap["s3ws"] = &conf.LocationConfig{ID: "s3ws", Type: "S3", Persistent: true, Bucket: "archive \t"}
	id := uid("rdel-r-alias")
	e.rdelStored(t, id)
	e.rdelSetLocations(t, id, Location{ID: "s3alias", Stored: true}, Location{ID: "s3ws", Stored: true}, Location{ID: "s3", Stored: true})
	_, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.Equal(t, 1, e.m.count(), "only s3 queued")
	_, ok := e.m.get(id, "s3")
	assert.True(t, ok)
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, []string{id + "@s3"}, e.deleted())

	// a record for the alias, as if queued before s3keep was configured
	late := uid("rdel-r-alias-late")
	e.b.objects[late] = s3pContent
	mustOK(t, e.m.add(late, rdelTarget("s3alias"), time.Now()))
	logs := rdelLogs(t)
	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Zero(t, e.m.count())
	assert.True(t, e.hasObject(late), "object kept")
	assert.Equal(t, []string{id + "@s3"}, e.deleted(), "no delete at s3alias")
	infos, _ := logs()
	assert.Len(t, rdelMatching(infos, late, "record dropped", "location s3keep has the same bucket and URL"), 1, "%v", infos)
}

// Review 2 #3: the record keeps the bucket and URL of the location when it
// was written. If the location has another bucket or URL when the worker
// takes it, or the record has none, the record is dropped and the object
// kept.
func TestRdelRecordForOtherBucketDropped(t *testing.T) {
	e := rdelEnv(t)
	s3 := conf.LocationsMap["s3"]
	s3.Bucket, s3.URL = "data", "http://s3a:9000"
	ids := map[string]string{}
	for _, name := range []string{"bucket", "url", "same"} {
		id := uid("rdel-r-moved-" + name)
		ids[name] = id
		e.rdelStored(t, id)
		_, err := deleteNode(t, id)
		assert.NoError(t, err)
		r, ok := e.m.get(id, "s3")
		if assert.True(t, ok) && assert.NotNil(t, r.Bucket) && assert.NotNil(t, r.URL) {
			assert.Equal(t, "data", *r.Bucket)
			assert.Equal(t, "http://s3a:9000", *r.URL)
		}
	}
	logs := rdelLogs(t)
	now := time.Now()
	for name, change := range map[string]func(lc *conf.LocationConfig){
		"bucket": func(lc *conf.LocationConfig) { lc.Bucket = "data2" },
		"url":    func(lc *conf.LocationConfig) { lc.URL = "http://s3b:9000" },
	} {
		moved := *s3
		change(&moved)
		conf.LocationsMap["s3"] = &moved
		e.m.mu.Lock()
		for other, id := range ids {
			if r := e.m.recs[rdelKey(id, "s3")]; r != nil && other != name {
				r.NextTry = now.Add(time.Hour)
			} else if r != nil {
				r.NextTry = now
			}
		}
		e.m.mu.Unlock()
		done, err := RunRemoteDeletes(now)
		assert.NoError(t, err)
		assert.Equal(t, 1, done, name)
		_, ok := e.m.get(ids[name], "s3")
		assert.False(t, ok, "%s: record dropped", name)
		assert.True(t, e.hasObject(ids[name]), "%s: object kept", name)
		infos, _ := logs()
		assert.Len(t, rdelMatching(infos, ids[name], "record dropped", `the record was written for bucket "data" and URL "http://s3a:9000"`), 1, "%s: %v", name, infos)
	}
	assert.Empty(t, e.deleted())

	// unchanged: deleted
	conf.LocationsMap["s3"] = s3
	done, err := RunRemoteDeletes(now.Add(2 * time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{ids["same"] + "@s3"}, e.deleted())

	// a record without bucket and URL, also for a location with neither
	s3.Bucket, s3.URL = "", ""
	bare := uid("rdel-r-bare")
	e.b.objects[bare] = s3pContent
	e.m.mu.Lock()
	e.m.recs[rdelKey(bare, "s3")] = &remoteDelete{NodeId: bare, Location: "s3", Queued: now, NextTry: now}
	e.m.mu.Unlock()
	done, err = RunRemoteDeletes(now)
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Zero(t, e.m.count())
	assert.True(t, e.hasObject(bare), "object kept")
	assert.Equal(t, []string{ids["same"] + "@s3"}, e.deleted())
	infos, _ := logs()
	assert.Len(t, rdelMatching(infos, bare, "record dropped", "written for bucket (none) and URL (none)"), 1, "%v", infos)
}

// Review 2 #6: the worker drops a record whose location is no longer
// configured or no longer of type S3, without deleting.
func TestRdelRecordForUnconfiguredOrNonS3LocationDropped(t *testing.T) {
	e := rdelEnv(t)
	conf.LocationsMap["unset"] = nil
	logs := rdelLogs(t)
	ids := map[string]string{}
	for _, loc := range []string{"gone", "unset", "azure", "tsm"} {
		id := uid("rdel-r-loc-" + loc)
		ids[loc] = id
		e.b.objects[id] = s3pContent
		mustOK(t, e.m.add(id, remoteDeleteTarget{Location: loc}, time.Now()))
	}
	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 4, done)
	assert.Zero(t, e.m.count())
	assert.Empty(t, e.deleted())
	infos, _ := logs()
	for loc, why := range map[string]string{"gone": "location not configured", "unset": "location not configured",
		"azure": "location type Azure, only S3", "tsm": "location type tsm_archive, only S3"} {
		assert.True(t, e.hasObject(ids[loc]), loc)
		assert.Len(t, rdelMatching(infos, ids[loc], "record dropped", why), 1, "%s: %v", loc, infos)
	}
}
