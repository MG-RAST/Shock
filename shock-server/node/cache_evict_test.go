package node

import (
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// guardStore is a memStore whose Load reports missing nodes like the MongoDB
// store does (and fails for loadErr), and whose Find answers the reference
// query of the eviction guard.
type guardStore struct {
	*memStore
	loadErr string
	queries int
}

func (s *guardStore) Load(id string) (*Node, error) {
	if id == s.loadErr {
		return nil, errors.New("connection refused")
	}
	s.mu.Lock()
	_, ok := s.nodes[id]
	s.mu.Unlock()
	if !ok {
		return nil, db.ErrNotFound
	}
	return s.memStore.Load(id)
}

func (s *guardStore) Find(q db.M, results *Nodes, order string, page *Page) (int, error) {
	// the filter of the upload sweep: upload_pending in [$gte, $lt)
	if up, ok := q["upload_pending"].(db.M); ok {
		from, cutoff := up["$gte"].(time.Time), up["$lt"].(time.Time)
		s.mu.Lock()
		defer s.mu.Unlock()
		*results = Nodes{}
		for _, n := range s.nodes {
			if p := n.UploadPending; p != nil && !p.Before(from) && p.Before(cutoff) {
				*results = append(*results, copyNode(n))
			}
		}
		return len(*results), nil
	}
	// the filters of the copies query, the reference snapshot and the fresh
	// check: file.path $regex (with $gt "") or $in, and id $ne
	fp := q["file.path"].(db.M)
	var re *regexp.Regexp
	if r, ok := fp["$regex"].(string); ok {
		re = regexp.MustCompile(r)
	}
	in, isIn := fp["$in"].([]string)
	not := ""
	if ne, ok := q["id"].(db.M); ok {
		not = ne["$ne"].(string)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries++
	*results = Nodes{}
	for id, n := range s.nodes {
		if id == not || (re != nil && !re.MatchString(n.File.Path)) || (isIn && !contains(in, n.File.Path)) {
			continue
		}
		*results = append(*results, copyNode(n))
	}
	return len(*results), nil
}

// uid returns a node uuid derived from name (the reference snapshot only
// knows data files named <uuid>.data).
func uid(name string) string {
	h := fmt.Sprintf("%x", md5.Sum([]byte(name)))
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// inPass runs the rest of the test inside a cache reaper pass whose reference
// snapshot (read from the store) covers ids.
func inPass(t *testing.T, ids ...string) {
	t.Helper()
	end, err := beginRefPass(ids)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(end)
}

// storeIDs returns the ids of the nodes in s.
func storeIDs(s *memStore) (ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.nodes {
		ids = append(ids, id)
	}
	return
}

// useLogger sets up console logging for code that logs.
func useLogger() {
	if logger.Log == nil {
		conf.LOG_OUTPUT = "console"
		logger.Initialize()
	}
}

func useEvictionConf(t *testing.T) {
	t.Helper()
	useLogger()
	prevLoc, prevTransit, prevCache := conf.LocationsMap, conf.TransitMap, conf.PATH_CACHE
	t.Cleanup(func() { conf.LocationsMap, conf.TransitMap, conf.PATH_CACHE = prevLoc, prevTransit, prevCache })
	conf.LocationsMap = map[string]*conf.LocationConfig{
		"s3":      {ID: "s3", Type: "S3", Persistent: true},
		"azure":   {ID: "azure", Type: "Azure", Persistent: true},
		"local":   {ID: "local", Type: "S3", Persistent: false},
		"tsm":     {ID: "tsm", Type: "tsm_archive", Persistent: true},
		"shocklc": {ID: "shocklc", Type: "shock", Persistent: true},
		"daos":    {ID: "daos", Type: "Daos", Persistent: true},
	}
	conf.TransitMap = map[string]struct{}{}
	conf.PATH_CACHE = filepath.Join(t.TempDir(), "cache")
}

// lockFree reports whether the node lock of id can be taken right away.
func lockFree(id string) bool {
	if locker.NodeLockMgr.TryLockNode(id) {
		locker.NodeLockMgr.UnlockNode(id)
		return true
	}
	return false
}

// withCachedCopy gives node id a data file that is a symlink into its cache dir.
func withCachedCopy(t *testing.T, id string) (dataLink, cacheFile string) {
	t.Helper()
	cacheFile = filepath.Join(uuid2CachePath(id), id+".data")
	dataLink = filepath.Join(uuid2Path(id), id+".data")
	for _, d := range []string{filepath.Dir(cacheFile), filepath.Dir(dataLink)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.RemoveAll(uuid2Path(id)) })
	if err := os.WriteFile(cacheFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cacheFile, dataLink); err != nil {
		t.Fatal(err)
	}
	return
}

func TestCacheEvictionGuard(t *testing.T) {
	useEvictionConf(t)
	ms, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-0000000evict")
	gs := &guardStore{memStore: ms, loadErr: uid("a1b2c3-dberror")}
	store = gs
	md5 := map[string]string{"md5": "d41d8cd98f00b204e9800998ecf8427e"}
	stored := func(ids ...string) (l []Location) {
		for _, id := range ids {
			l = append(l, Location{ID: id, Stored: true})
		}
		return
	}
	add := func(id string, locs []Location, sum map[string]string) {
		ms.nodes[id] = &Node{Id: id, Locations: locs, File: fileWith(sum, "")}
		withCachedCopy(t, id)
	}

	add(uid("a1b2c3-evictable"), append([]Location{{ID: "local", Stored: true}}, stored("s3")...), md5)
	add(uid("a1b2c3-azure"), stored("azure"), md5)
	add(uid("a1b2c3-notstored"), []Location{{ID: "s3"}}, md5)
	add(uid("a1b2c3-volatile"), stored("local"), md5)
	add(uid("a1b2c3-tsm"), stored("tsm", "shocklc", "daos", "unknown"), md5)
	add(uid("a1b2c3-nomd5"), stored("s3"), nil)
	add(uid("a1b2c3-pinned"), stored("s3"), md5)
	if err := cache.Keep(uid("a1b2c3-pinned")); err != nil {
		t.Fatal(err)
	}
	ms.nodes[uid("a1b2c3-realfile")] = &Node{Id: uid("a1b2c3-realfile"), Locations: stored("s3"), File: fileWith(md5, "")}
	if err := os.MkdirAll(uuid2Path(uid("a1b2c3-realfile")), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(uuid2Path(uid("a1b2c3-realfile"))) })
	if err := os.WriteFile(filepath.Join(uuid2Path(uid("a1b2c3-realfile")), uid("a1b2c3-realfile")+".data"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	ms.nodes[uid("a1b2c3-nodata")] = &Node{Id: uid("a1b2c3-nodata"), Locations: stored("s3"), File: fileWith(md5, "")}
	// copied: a copy node references its data file, spelled with a double slash
	add(uid("a1b2c3-copied"), stored("s3"), md5)
	ms.nodes[uid("a1b2c3-copy")] = &Node{Id: uid("a1b2c3-copy"), File: fileWith(nil, conf.PATH_DATA+"/"+dataPath(uid("a1b2c3-copied"))[len(conf.PATH_DATA):])}
	// a path that merely ends in the id does not count as a reference
	add(uid("b2c3d4-src"), stored("s3"), md5)
	ms.nodes[uid("a1b2c3-decoy")] = &Node{Id: uid("a1b2c3-decoy"), File: fileWith(nil, "/x/x"+uid("b2c3d4-src")+".data")}
	withCachedCopy(t, uid("a1b2c3-orphan")) // a cache dir whose node is gone
	withCachedCopy(t, uid("a1b2c3-dberror"))
	inPass(t, append(storeIDs(ms), uid("a1b2c3-orphan"), uid("a1b2c3-dberror"))...)

	evict, release := cacheEvictionGuard(uid("a1b2c3-evictable"))
	if assert.Equal(t, cache.GuardEvict, evict) {
		_, inTransit := conf.TransitMap[uid("a1b2c3-evictable")]
		assert.True(t, inTransit, "node is in transit during the eviction")
		assert.False(t, lockFree(uid("a1b2c3-evictable")), "node lock held during the eviction")
		release()
		_, inTransit = conf.TransitMap[uid("a1b2c3-evictable")]
		assert.False(t, inTransit)
		assert.True(t, lockFree(uid("a1b2c3-evictable")))
	}
	for _, id := range []string{uid("a1b2c3-azure"), uid("b2c3d4-src")} {
		d, release := cacheEvictionGuard(id)
		if assert.Equal(t, cache.GuardEvict, d, id) {
			release()
		}
	}

	// lasting: dropped from the cache map
	for id, why := range map[string]string{
		uid("a1b2c3-pinned"): "cache dir pinned",
		uid("a1b2c3-orphan"): "orphans are never evicted, only dropped",
	} {
		d, release := cacheEvictionGuard(id)
		assert.Equal(t, cache.GuardDrop, d, why)
		assert.Nil(t, release, why)
		assert.True(t, lockFree(id), why)
	}
	// not evictable now, may change (a location stored, the copy node deleted,
	// the data file linked later): kept for the next pass
	for id, why := range map[string]string{
		uid("a1b2c3-notstored"): "location not stored",
		uid("a1b2c3-volatile"):  "location not persistent",
		uid("a1b2c3-tsm"):       "no location type FMOpen fetches from",
		uid("a1b2c3-nomd5"):     "no md5 to verify a download",
		uid("a1b2c3-realfile"):  "data file is not a cached copy",
		uid("a1b2c3-nodata"):    "data file missing",
		uid("a1b2c3-copied"):    "data file referenced by a copy node",
	} {
		d, release := cacheEvictionGuard(id)
		assert.Equal(t, cache.GuardSkip, d, why)
		assert.Nil(t, release, why)
		assert.True(t, lockFree(id), why)
	}
	assert.Empty(t, conf.TransitMap)

	// transient: database error, node in transit, node locked
	d, _ := cacheEvictionGuard(uid("a1b2c3-dberror"))
	assert.Equal(t, cache.GuardSkip, d, "load error")

	conf.TransitMap[uid("a1b2c3-evictable")] = struct{}{} // FMOpen is downloading it
	d, _ = cacheEvictionGuard(uid("a1b2c3-evictable"))
	assert.Equal(t, cache.GuardSkip, d, "in transit")
	assert.True(t, lockFree(uid("a1b2c3-evictable")))
	delete(conf.TransitMap, uid("a1b2c3-evictable"))

	if err := locker.NodeLockMgr.LockNode(uid("a1b2c3-evictable")); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	d, _ = cacheEvictionGuard(uid("a1b2c3-evictable"))
	assert.Equal(t, cache.GuardSkip, d, "locked")
	assert.Less(t, time.Since(begin), time.Second, "the guard does not wait for the node lock")
	locker.NodeLockMgr.UnlockNode(uid("a1b2c3-evictable"))
	assert.Empty(t, conf.TransitMap)
}

// A cached copy whose only stored persistent location is of type Shock (any
// spelling) is never evicted, by either reaper pass (both use the guard); with
// a stored persistent S3 location as well it is.
func TestEvictionIgnoresShockLocations(t *testing.T) {
	useEvictionConf(t)
	conf.LocationsMap["shockuc"] = &conf.LocationConfig{ID: "shockuc", Type: "Shock", Persistent: true}
	conf.LocationsMap["shockcaps"] = &conf.LocationConfig{ID: "shockcaps", Type: "SHOCK", Persistent: true}
	ms, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-0000000shock")
	store = &guardStore{memStore: ms}
	md5 := map[string]string{"md5": "d41d8cd98f00b204e9800998ecf8427e"}
	for _, locs := range [][]string{{"shockuc"}, {"shocklc"}, {"shockcaps"}, {"shockuc", "shocklc"}} {
		for _, withS3 := range []bool{false, true} {
			name, stored := "a1b2c3-shock-"+strings.Join(locs, "-"), append([]string(nil), locs...)
			if withS3 {
				name += "-s3"
				stored = append(stored, "s3")
			}
			id := uid(name)
			n := &Node{Id: id, File: fileWith(md5, "")}
			for _, l := range stored {
				n.Locations = append(n.Locations, Location{ID: l, Stored: true})
			}
			ms.nodes[id] = n
			withCachedCopy(t, id)
			inPass(t, id)

			d, release := cacheEvictionGuard(id)
			if withS3 {
				assert.True(t, n.refetchable(), id)
				if assert.Equal(t, cache.GuardEvict, d, id) {
					release()
				}
			} else {
				assert.False(t, n.refetchable(), id)
				assert.Equal(t, cache.GuardSkip, d, id)
				assert.Nil(t, release, id)
			}
			assert.True(t, lockFree(id), id)
		}
	}
	assert.Empty(t, conf.TransitMap)
	assert.False(t, evictionFetchable("Shock"))
	assert.False(t, evictionFetchable("shock"))
	assert.False(t, evictionFetchable("s3"), "FMOpen fetches only from type S3")
	assert.True(t, evictionFetchable("S3"))
	assert.True(t, evictionFetchable("Azure"))
}

// FMOpen gives up at the first location ID missing from the configuration:
// such a location before the S3 one makes a copy not evictable (kept for a
// later pass); after it, the S3 location is reached first.
func TestEvictionStopsAtUnknownLocation(t *testing.T) {
	useEvictionConf(t)
	ms, _ := useMemStore(t, "a1b2c3d4-0000-4000-8000-00000unknown")
	store = &guardStore{memStore: ms}
	md5 := map[string]string{"md5": "d41d8cd98f00b204e9800998ecf8427e"}
	for id, locs := range map[string][]string{
		uid("a1b2c3-unknownfirst"): {"old-archive", "s3"},
		uid("a1b2c3-s3first"):      {"s3", "old-archive"},
	} {
		n := &Node{Id: id, File: fileWith(md5, "")}
		for _, l := range locs {
			n.Locations = append(n.Locations, Location{ID: l, Stored: true})
		}
		ms.nodes[id] = n
		withCachedCopy(t, id)
	}

	inPass(t, storeIDs(ms)...)
	n := ms.nodes[uid("a1b2c3-unknownfirst")]
	assert.False(t, n.refetchable())
	d, release := cacheEvictionGuard(n.Id)
	assert.Equal(t, cache.GuardSkip, d)
	assert.Nil(t, release)

	n = ms.nodes[uid("a1b2c3-s3first")]
	assert.True(t, n.refetchable())
	d, release = cacheEvictionGuard(n.Id)
	if assert.Equal(t, cache.GuardEvict, d) {
		release()
	}
	assert.True(t, lockFree(uid("a1b2c3-unknownfirst")) && lockFree(uid("a1b2c3-s3first")))
	assert.Empty(t, conf.TransitMap)
}

func fileWith(checksum map[string]string, path string) file.File {
	return file.File{Checksum: checksum, Path: path}
}
