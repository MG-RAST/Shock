package integration_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// These tests run the cache reaper's reference queries and the copies query
// of Delete in this process, against the MongoDB of the integration setup
// (TestMain connects to it), with the node package's real MongoDB store. The
// server's own reaper cannot be driven from here: the test configuration has
// no cache_ttl and no reachable S3 location. Data and cache directories are
// temporary directories of this process; the nodes are written to the
// database directly, with fresh uuids, and removed afterwards.

// csnEnv is the in-process cache setup of a test.
type csnEnv struct {
	t   *testing.T
	ids []string
}

// csnSetup points this process's data and cache paths at temporary
// directories, configures a persistent S3 location and installs the node
// package's eviction guard and reference snapshot (node.InitReaper).
func csnSetup(t *testing.T) *csnEnv {
	t.Helper()
	if logger.Log == nil {
		logger.Initialize()
	}
	root := t.TempDir()
	prevData, prevCache, prevLoc, prevTransit := conf.PATH_DATA, conf.PATH_CACHE, conf.LocationsMap, conf.TransitMap
	prevGuard, prevRefs := cache.EvictionGuard, cache.References
	cache.CacheMapLock.Lock()
	prevMap := cache.CacheMap
	cache.CacheMap = map[string]*cache.Item{}
	cache.CacheMapLock.Unlock()
	e := &csnEnv{t: t}
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		if _, err := db.Collection("Nodes").DeleteMany(ctx, bson.M{"id": bson.M{"$in": e.ids}}); err != nil {
			t.Errorf("removing the test nodes: %s", err.Error())
		}
		conf.PATH_DATA, conf.PATH_CACHE, conf.LocationsMap, conf.TransitMap = prevData, prevCache, prevLoc, prevTransit
		cache.EvictionGuard, cache.References = prevGuard, prevRefs
		cache.CacheMapLock.Lock()
		cache.CacheMap = prevMap
		cache.CacheMapLock.Unlock()
	})
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")
	conf.LocationsMap = map[string]*conf.LocationConfig{"csn-s3": {ID: "csn-s3", Type: "S3", Persistent: true}}
	conf.TransitMap = map[string]struct{}{}
	node.InitReaper()
	return e
}

// csnNoError stops the test on err.
func csnNoError(t *testing.T, err error) {
	t.Helper()
	if !assert.NoError(t, err) {
		t.FailNow()
	}
}

// csnUUID returns a random node uuid.
func csnUUID(t *testing.T) string {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	csnNoError(t, err)
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// csnRel is aa/bb/cc/id/id.data.
func csnRel(id string) string {
	return filepath.Join(id[0:2], id[2:4], id[4:6], id, id+".data")
}

// insert writes a node with file.path p into the database; refetchable gives
// it an md5 and a stored persistent S3 location.
func (e *csnEnv) insert(p string, refetchable bool) string {
	e.t.Helper()
	id := csnUUID(e.t)
	doc := bson.M{"id": id, "created_on": time.Now(), "file": bson.M{"path": p, "checksum": bson.M{}}}
	if refetchable {
		doc["file"] = bson.M{"path": p, "checksum": bson.M{"md5": "d41d8cd98f00b204e9800998ecf8427e"}}
		doc["locations"] = []bson.M{{"id": "csn-s3", "stored": true}}
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := db.Collection("Nodes").InsertOne(ctx, doc)
	csnNoError(e.t, err)
	e.ids = append(e.ids, id)
	return id
}

// cached inserts a refetchable node whose data file is a cached copy (a
// symlink into its cache node directory) with a cache map entry.
func (e *csnEnv) cached() string {
	e.t.Helper()
	id := e.insert("", true)
	cacheFile := filepath.Join(conf.PATH_CACHE, csnRel(id))
	dataLink := filepath.Join(conf.PATH_DATA, csnRel(id))
	for _, d := range []string{filepath.Dir(cacheFile), filepath.Dir(dataLink)} {
		csnNoError(e.t, os.MkdirAll(d, 0700))
	}
	csnNoError(e.t, os.WriteFile(cacheFile, []byte("cached"), 0600))
	csnNoError(e.t, os.Symlink(cacheFile, dataLink))
	cache.Add(id, 6)
	return id
}

func csnCached(id string) bool {
	_, err := os.Lstat(filepath.Join(conf.PATH_CACHE, csnRel(id)))
	return err == nil
}

// A cached copy referenced by a copy node is not evicted, under PATH_DATA, a
// legacy root, or by a copy node created after the reference snapshot (the
// fresh check under the node lock); an unreferenced refetchable one is.
func TestCsnReferencedCachedCopyNotEvicted(t *testing.T) {
	e := csnSetup(t)
	ref, legacy, late, unref := e.cached(), e.cached(), e.cached(), e.cached()
	e.insert(filepath.Join(conf.PATH_DATA, csnRel(ref)), false)                // copy node of ref
	e.insert(filepath.Join("/dpool/mgrast/shock/data", csnRel(legacy)), false) // legacy-root reference to legacy
	end, err := cache.References(cache.IDs())
	csnNoError(t, err)
	e.insert(filepath.Join(conf.PATH_DATA, csnRel(late)), false) // a copy of late made after the snapshot
	for id, want := range map[string]cache.Decision{ref: cache.GuardSkip, legacy: cache.GuardSkip, late: cache.GuardSkip, unref: cache.GuardEvict} {
		d, release := cache.EvictionGuard(id)
		assert.Equal(t, want, d, id)
		if d == cache.GuardEvict {
			evicted, eerr := cache.Evict(id)
			release()
			assert.NoError(t, eerr)
			assert.True(t, evicted, id)
		}
	}
	end()
	assert.True(t, csnCached(ref) && csnCached(legacy) && csnCached(late), "referenced cached copies kept")
	assert.False(t, csnCached(unref), "unreferenced cached copy evicted")
	assert.Empty(t, conf.TransitMap)
}

// csnProfile turns on the database profiler for the test and returns a
// function that lists the find commands on Nodes recorded since.
func csnProfile(t *testing.T) func() []bson.M {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	var was bson.M
	csnNoError(t, db.Database().RunCommand(ctx, bson.D{{Key: "profile", Value: 2}}).Decode(&was))
	t.Cleanup(func() {
		ctx, cancel := db.Ctx()
		defer cancel()
		db.Database().RunCommand(ctx, bson.D{{Key: "profile", Value: was["was"]}})
	})
	since := time.Now().Add(-2 * time.Second)
	return func() []bson.M {
		ctx, cancel := db.Ctx()
		defer cancel()
		cur, err := db.Database().Collection("system.profile").Find(ctx, bson.M{
			"ns": db.Database().Name() + ".Nodes", "command.find": "Nodes", "ts": bson.M{"$gte": since}})
		csnNoError(t, err)
		var cmds []bson.M
		csnNoError(t, cur.All(ctx, &cmds))
		return cmds
	}
}

// csnDoc returns the embedded document v as a map, whatever type the decoder
// gave it (nil if v is no document).
func csnDoc(v any) map[string]any {
	switch d := v.(type) {
	case bson.M:
		return d
	case map[string]any:
		return d
	case bson.D:
		m := map[string]any{}
		for _, e := range d {
			m[e.Key] = e.Value
		}
		return m
	}
	return nil
}

// csnInt returns the number v as int64, -1 if v is no number.
func csnInt(v any) int64 {
	switch n := v.(type) {
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return -1
}

// csnCommand returns the profiled command whose filter satisfies match.
func csnCommand(t *testing.T, entries []bson.M, name string, match func(filter map[string]any) bool) map[string]any {
	t.Helper()
	for _, e := range entries {
		cmd := csnDoc(e["command"])
		if f := csnDoc(cmd["filter"]); f != nil && match(f) {
			return cmd
		}
	}
	t.Fatalf("%s: no such find command among %d profiled", name, len(entries))
	return nil
}

func csnPathOp(f map[string]any, op string) any { return csnDoc(f["file.path"])[op] }

func csnNe(f map[string]any) any { return csnDoc(f["id"])["$ne"] }

// The reference snapshot, the fresh check and the copies query of Delete reach
// mongod with maxTimeMS (their time limit, from the context deadline that
// RunCommandCursor sends) and their hint, as the database profiler records
// them. Collection.Find with a context deadline, by contrast, sends no
// maxTimeMS (driver v2.10): there the deadline only stops the client.
func TestCsnReferenceQueriesSendMaxTimeMS(t *testing.T) {
	e := csnSetup(t)
	profiled := csnProfile(t)
	a := e.cached()
	end, err := cache.References(cache.IDs()) // the snapshot
	csnNoError(t, err)
	d, release := cache.EvictionGuard(a) // one path at most: the fresh check
	if !assert.Equal(t, cache.GuardEvict, d) {
		t.FailNow()
	}
	release()
	end()
	z := e.insert("", false)
	n, err := node.Load(z)
	csnNoError(t, err)
	deleted, err := n.Delete() // the copies query
	csnNoError(t, err)
	if !assert.True(t, deleted) {
		t.FailNow()
	}
	marker := csnUUID(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cur, err := db.Collection("Nodes").Find(ctx, bson.M{"id": marker})
	csnNoError(t, err)
	cur.Close(ctx)

	entries := profiled()
	for _, c := range []struct {
		name     string
		match    func(map[string]any) bool
		min, max int64
	}{
		{"snapshot", func(f map[string]any) bool { return csnPathOp(f, "$regex") == `\.data$` }, 470000, 480000},
		{"fresh check", func(f map[string]any) bool { return csnNe(f) == a && csnPathOp(f, "$in") != nil }, 9000, 10000},
		{"copies", func(f map[string]any) bool {
			return csnNe(f) == z && csnPathOp(f, "$regex") != nil && csnPathOp(f, "$gt") == ""
		}, 290000, 300000},
	} {
		cmd := csnCommand(t, entries, c.name, c.match)
		ms := csnInt(cmd["maxTimeMS"])
		t.Logf("%s: maxTimeMS %v, hint %v", c.name, cmd["maxTimeMS"], cmd["hint"])
		assert.True(t, ms > c.min && ms <= c.max, "%s: maxTimeMS %d, want (%d, %d]", c.name, ms, c.min, c.max)
		hint := csnDoc(cmd["hint"])
		assert.Equal(t, 1, len(hint), "%s: hint %v", c.name, cmd["hint"])
		assert.Equal(t, int64(1), csnInt(hint["file.path"]), "%s: hint %v", c.name, cmd["hint"])
		assert.Nil(t, cmd["sort"], c.name)
	}
	plain := csnCommand(t, entries, "Collection.Find", func(f map[string]any) bool { return f["id"] == marker })
	assert.Equal(t, int64(-1), csnInt(plain["maxTimeMS"]), "Collection.Find sends no maxTimeMS")
}
