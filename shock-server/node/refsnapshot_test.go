package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"gopkg.in/mgo.v2"
	"gopkg.in/mgo.v2/bson"
)

// refID returns the i-th test node id
func refID(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i) }

// layout spells the data file of id under root: root/aa/bb/cc/id/id.data
func layout(root string, id string) string {
	return root + "/" + id[0:2] + "/" + id[2:4] + "/" + id[4:6] + "/" + id + "/" + id + ".data"
}

func TestRefSnapshotAdd(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	a, b := testUUID, otherUUID
	for _, c := range []struct {
		name  string
		path  string
		named string // the uuid whose data file the path names (counted), "" for none
		root  string // the data root recorded, "" for none
	}{
		{"copy under PATH_DATA", dataFile(a), a, conf.PATH_DATA},
		{"copy under /dpool", layout(dpoolRoot, a), a, dpoolRoot},
		{"copy under /boristore", layout(boristoreRoot, a), a, boristoreRoot},
		{"Load-cleaned copy, PATH_DATA unclean", filepath.Join(conf.PATH_DATA+"/", "60/90/b0", a, a+".data"), a, conf.PATH_DATA},
		// no id in the covered scan: b's own legacy path and a copy of b look the same, both count
		{"own legacy path of b, or a copy of b", layout(dpoolRoot, b), b, dpoolRoot},
		{"own path of b under PATH_DATA, or a copy", dataFile(b), b, conf.PATH_DATA},
		{"non-uuid base name", root + "/local/sample.data", "", ""},
		{"no aa/bb/cc layout", root + "/local/" + a + ".data", a, ""},
		{"dir and file differ", getPath(b) + "/" + a + ".data", a, ""},
		{"other aa/bb/cc", dpoolRoot + "/aa/bb/cc/" + a + "/" + a + ".data", a, ""},
		{"no slash", a + ".data", "", ""},
		{"suffix after .data", dataFile(a) + ".bak", "", ""},
		{"x before the uuid", getPath(a) + "/x" + a + ".data", "", ""},
	} {
		s := newRefSnapshot([]string{a, b})
		s.add(c.path)
		for _, u := range []string{a, b} {
			r := s.ids[u]
			want := idRefs{}
			if u == c.named {
				want = idRefs{n: 1, paths: []string{c.path}}
			}
			if !reflect.DeepEqual(*r, want) {
				t.Errorf("%s: %q gives %s %+v, want %+v", c.name, c.path, u, *r, want)
			}
			// for node uuids the snapshot counts exactly what the old per-node regex matched (the $ne on
			// id, which the snapshot cannot apply, is left to the fresh check)
			old := regexp.MustCompile(dataFileRefPattern(u)).MatchString(c.path)
			if (r.n == 1) != old {
				t.Errorf("%s: snapshot counts %d for %s, dataFileRefPattern matches %v", c.name, r.n, u, old)
			}
		}
		wantRoots := map[string]bool{}
		if c.root != "" {
			wantRoots[c.root] = true
		}
		if !reflect.DeepEqual(s.roots, wantRoots) {
			t.Errorf("%s: roots %v, want %v", c.name, s.roots, wantRoots)
		}
	}
}

// the snapshot counts every path naming the data file of an id of its set (one per node) and keeps
// the string while it is the only one (from 2 on the id is referenced without a lookup); ids outside
// the set are not recorded, their data roots are
func TestRefSnapshotCountsOnlyTheSet(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	a, b, out := testUUID, otherUUID, refID(3)
	s := newRefSnapshot([]string{a, b})
	s.add(layout(dpoolRoot, a))
	if r := s.ids[a]; r.n != 1 || !reflect.DeepEqual(r.paths, []string{layout(dpoolRoot, a)}) {
		t.Errorf("%s after one path: %+v", a, *r)
	}
	for _, p := range []string{dataFile(a), dataFile(a), layout(boristoreRoot, out), root + "/local/" + out + ".data"} {
		s.add(p)
	}
	if r := s.ids[a]; r.n != 3 || len(r.paths) != 0 {
		t.Errorf("%s: %+v, want 3 and no path", a, *r)
	}
	if r := s.ids[b]; r.n != 0 || len(r.paths) != 0 {
		t.Errorf("%s: %+v", b, *r)
	}
	if _, ok := s.ids[out]; ok || len(s.ids) != 2 {
		t.Errorf("%s (not in the set) recorded: %v", out, s.ids)
	}
	if want := map[string]bool{conf.PATH_DATA: true, dpoolRoot: true, boristoreRoot: true}; !reflect.DeepEqual(s.roots, want) {
		t.Errorf("roots %v, want %v", s.roots, want)
	}
}

// queryShape is the shape of an mgo query as it is sent (mgo keeps it unexported)
type queryShape struct {
	filter, selector, hint, sort interface{}
	maxTimeMS                    int
	limit                        int32
}

func shapeOf(q *mgo.Query) queryShape {
	get := func(f reflect.Value) interface{} {
		return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
	}
	op := reflect.ValueOf(q).Elem().FieldByName("query").FieldByName("op")
	opts := op.FieldByName("options")
	return queryShape{get(op.FieldByName("query")), get(op.FieldByName("selector")), get(opts.FieldByName("Hint")),
		get(opts.FieldByName("OrderBy")), get(opts.FieldByName("MaxTimeMS")).(int), get(op.FieldByName("limit")).(int32)}
}

// the queries as sent: filter, projection, hint, sort (only the md5 match's top-1), maxTimeMS (below
// the client's real socket timeout) and limit, for the snapshot, the fresh check, findCopies and the
// other queries of the reaper, Delete and copy creation
func TestRefQueries(t *testing.T) {
	c := &mgo.Collection{Database: &mgo.Database{Session: &mgo.Session{}, Name: "ShockDB"}, Name: "Nodes", FullName: "ShockDB.Nodes"}
	ms := func(d time.Duration) int { return int(d / time.Millisecond) }
	paths := []string{"/a/" + testUUID + ".data", "/b/" + testUUID + ".data"}
	expired := (&NodeReaper{}).getQuery()
	for name, q := range map[string]struct {
		got  *mgo.Query
		want queryShape
	}{
		// covered: only file.path is read, _id excluded, hinted on file.path_1
		"snapshot": {refSnapshotQuery(c), queryShape{bson.M{"file.path": bson.M{"$gt": "", "$regex": `\.data$`}},
			bson.M{"file.path": 1, "_id": 0}, bson.D{{Name: "file.path", Value: 1}}, nil, ms(refSnapshotMaxTime), 0}},
		// mgo's Limit(1) is -1: a single batch of one document
		"fresh check": {refCheckQuery(c, testUUID, paths), queryShape{bson.M{"file.path": bson.M{"$in": paths}, "id": bson.M{"$ne": testUUID}},
			bson.M{"id": 1, "_id": 0}, bson.D{{Name: "file.path", Value: 1}}, nil, ms(refCheckMaxTime), -1}},
		// whole nodes (the hand-over uses them), sorted by findCopies, not by the server
		"findCopies": {findCopiesQuery(c, testUUID), queryShape{bson.M{"file.path": bson.M{"$gt": "", "$regex": "/" + regexp.QuoteMeta(testUUID) + `\.data$`}, "id": bson.M{"$ne": testUUID}},
			nil, bson.D{{Name: "file.path", Value: 1}}, nil, ms(findCopiesMaxTime), 0}},
		"Delete: virtual parts": {virtualRefsQuery(c, testUUID), queryShape{bson.M{"file.virtual_parts": testUUID},
			bson.M{"id": 1, "_id": 0}, nil, nil, ms(nodeQueryMaxTime), -1}}, // not hinted: one equality, no $ne, no sort
		"reaper: expired nodes": {expiredNodesQuery(c, expired), queryShape{expired,
			nil, bson.D{{Name: "expiration", Value: 1}}, nil, ms(nodeQueryMaxTime), 0}},
		// the oldest match only: hinted, so the server sorts the md5 matches (top-1) instead of walking created_on_1
		"upload: md5 match": {md5MatchQuery(c, "0123456789abcdef0123456789abcdef"), queryShape{bson.M{"file.checksum.md5": "0123456789abcdef0123456789abcdef", "type": "basic"},
			nil, bson.D{{Name: "file.checksum.md5", Value: 1}}, bson.D{{Name: "created_on", Value: 1}}, ms(nodeQueryMaxTime), -1}},
	} {
		got := shapeOf(q.got)
		if !reflect.DeepEqual(got, q.want) {
			t.Errorf("%s:\n got %#v\nwant %#v", name, got, q.want)
		}
		// the server must give up before the client: DbTimeout on a clock running twice as fast
		if got.maxTimeMS == 0 || time.Duration(got.maxTimeMS)*time.Millisecond >= db.DbTimeout/2 {
			t.Errorf("%s: maxTimeMS %d not below the client's real socket timeout %s", name, got.maxTimeMS, db.DbTimeout/2)
		}
	}
	rx := regexp.MustCompile(refSnapshotFilter()["file.path"].(bson.M)["$regex"].(string))
	for p, want := range map[string]bool{dataFile(testUUID): true, "/x/sample.data": true, "/x/a.data.bak": false, "/x/adata": false} {
		if rx.MatchString(p) != want {
			t.Errorf("snapshot regex on %q: %v", p, !want)
		}
	}
	// the copies regex: a suffix "/<id>.data"; every path it matches is > "" (the $gt bound loses none)
	rx = regexp.MustCompile(dataFileRefPattern(testUUID))
	for p, want := range map[string]bool{dataFile(testUUID): true, "/x/" + testUUID + ".data": true, "/" + testUUID + ".data": true,
		testUUID + ".data": false, "/x/x" + testUUID + ".data": false, dataFile(testUUID) + ".bak": false, dataFile(otherUUID): false} {
		if rx.MatchString(p) != want {
			t.Errorf("copies regex on %q: %v", p, !want)
		}
	}
}

func TestRefCandidates(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	id := testUUID
	roots := map[string]bool{dpoolRoot: true, boristoreRoot: true}
	has := func(list []string, p string) bool { return contains(list, p) }

	got := refCandidates(id, "", roots)
	for _, p := range []string{
		fmt.Sprintf("%s/%s.data", getPath(id), id), // Update: copy of a node without file.path; handOverDataFile
		layout(dpoolRoot, id),
		layout(boristoreRoot, id),
	} {
		if !has(got, p) {
			t.Errorf("%q missing in %v", p, got)
		}
	}
	if len(got) != 3 { // the Load-cleaned spelling is the same string while PATH_DATA is clean
		t.Errorf("candidates %v", got)
	}

	// PATH_DATA unclean: getPath and Load's filepath.Join spell it differently, both are looked up
	conf.PATH_DATA += "/"
	got = refCandidates(id, "", nil)
	for _, p := range []string{getPath(id) + "/" + id + ".data", filepath.Join(conf.PATH_DATA, "60/90/b0", id, id+".data")} {
		if !has(got, p) {
			t.Errorf("%q missing in %v", p, got)
		}
	}
	conf.PATH_DATA = strings.TrimSuffix(conf.PATH_DATA, "/")

	// the node's own file.path if it names its own data file (a copy of the node gets it verbatim)
	own := root + "/legacy/" + id + "/" + id + ".data"
	if got = refCandidates(id, own, nil); !has(got, own) {
		t.Errorf("own path missing in %v", got)
	}
	for _, other := range []string{dataFile(otherUUID), root + "/local/sample.fastq"} {
		if got = refCandidates(id, other, nil); has(got, other) {
			t.Errorf("%q (not id's data file) in %v", other, got)
		}
	}
}

// refEnv runs cachePass with fake reference queries and node lookups over a fakeDB
type refEnv struct {
	t         *testing.T
	f         *fakeDB
	scans     int
	scanErr   error
	afterScan func()                // runs after the snapshot was read (e.g. a copy made during the pass)
	checkErr  func(n int) error     // error of the n-th fresh check
	checks    map[string][][]string // the paths of each fresh check, per node
	nchecks   int
	lookups   map[string]int
	logs      []string
	// lookups before the snapshot was read; cachePass reads it before any candidate is locked
	lookupsAtScan int
}

func newRefEnv(t *testing.T) *refEnv {
	root := tempPaths(t)
	f := newFakeDB(t)
	e := &refEnv{t: t, f: f, checks: map[string][][]string{}, lookups: map[string]int{}}
	saved := []interface{}{scanDataFileRefs, findDataFileRef, reaperErrorf, cache.LookupNode, conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK, conf.LocationsMap}
	t.Cleanup(func() {
		scanDataFileRefs = saved[0].(func(func(string)) error)
		findDataFileRef = saved[1].(func(string, []string) (bool, error))
		reaperErrorf = saved[2].(func(string, ...interface{}))
		cache.LookupNode = saved[3].(func(string) (cache.NodeInfo, error))
		conf.CACHE_TTL = saved[4].(int)
		conf.CACHE_HIGH_WATERMARK = saved[5].(int)
		conf.CACHE_LOW_WATERMARK = saved[6].(int)
		conf.LocationsMap = saved[7].(map[string]*conf.LocationConfig)
		cache.CacheMap = nil
		os.RemoveAll(root)
	})
	// the covered scan: file.path only, no id
	scanDataFileRefs = func(add func(path string)) error {
		e.scans++
		e.lookupsAtScan = e.totalLookups()
		f.mu.Lock()
		for _, id := range f.order {
			if n, ok := f.nodes[id]; ok && n.File.Path > "" && strings.HasSuffix(n.File.Path, ".data") {
				add(n.File.Path)
			}
		}
		f.mu.Unlock()
		if e.scanErr != nil {
			return e.scanErr
		}
		if e.afterScan != nil {
			e.afterScan()
		}
		return nil
	}
	findDataFileRef = func(id string, paths []string) (bool, error) {
		e.nchecks++
		e.checks[id] = append(e.checks[id], paths)
		if e.checkErr != nil {
			if err := e.checkErr(e.nchecks); err != nil {
				return false, err
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for nid, n := range f.nodes {
			if nid != id && contains(paths, n.File.Path) {
				return true, nil
			}
		}
		return false, nil
	}
	reaperErrorf = func(format string, a ...interface{}) { e.logs = append(e.logs, fmt.Sprintf(format, a...)) }
	cache.LookupNode = func(id string) (cache.NodeInfo, error) {
		e.lookups[id]++
		if _, ok := f.node(id); !ok {
			return cache.NodeInfo{}, nil
		}
		return cache.NodeInfo{Found: true, HasMD5: true, Locations: []cache.NodeLocation{{ID: "anls3_mgrast", Stored: true}}}, nil
	}
	conf.LocationsMap = map[string]*conf.LocationConfig{"anls3_mgrast": {ID: "anls3_mgrast", Type: "S3", Persistent: true}}
	cache.CacheMap = map[string]*cache.Item{}
	conf.CACHE_TTL = 3
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 101, 100 // no eviction for space unless a test sets it
	return e
}

// cached adds node n with an S3 cache copy last used hours ago
func (e *refEnv) cached(n Node, hours float64) {
	e.f.add(n)
	s3Layout(e.t, n.Id, "data")
	cache.CacheMap[n.Id] = &cache.Item{UUID: n.Id, Access: time.Now().Add(-time.Duration(hours * float64(time.Hour)))}
}

func (e *refEnv) evicted(id string) bool { return !present(cacheFile(id)) && !present(dataFile(id)) }

func (e *refEnv) totalLookups() (n int) {
	for _, c := range e.lookups {
		n += c
	}
	return
}

// passSnapshot reads the reference snapshot of the pass
func passSnapshot() *refSnapshot {
	refsMu.Lock()
	defer refsMu.Unlock()
	return refs
}

// a snapshot that fails (here in the middle of the iteration) evicts nothing in that pass, neither
// expired copies nor for space, and logs once; it is read before any candidate is looked up or locked
func TestCachePassSnapshotError(t *testing.T) {
	e := newRefEnv(t)
	for i := 1; i <= 4; i++ {
		e.cached(Node{Id: refID(i)}, 5)
	}
	cp := Node{Id: copyUUID}
	cp.File.Path = dataFile(refID(1)) // read before the iteration fails
	e.f.add(cp)
	e.scanErr = errors.New("read tcp: i/o timeout")
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0 // EvictForSpace would evict everything
	cachePass()
	for i := 1; i <= 4; i++ {
		if e.evicted(refID(i)) || cache.CacheMap[refID(i)] == nil {
			t.Errorf("%s evicted or dropped", refID(i))
		}
	}
	if e.scans != 1 || e.lookupsAtScan != 0 || e.totalLookups() != 0 || e.nchecks != 0 {
		t.Errorf("%d snapshots (after %d lookups), lookups %v, %d fresh checks; want 1, 0, none, 0", e.scans, e.lookupsAtScan, e.lookups, e.nchecks)
	}
	if len(e.logs) != 1 || !strings.Contains(e.logs[0], "i/o timeout") || !strings.Contains(e.logs[0], "no cache copy is evicted in this pass") {
		t.Errorf("logs %q, want one", e.logs)
	}
	if passSnapshot() != nil {
		t.Error("snapshot left behind")
	}
	// outside a pass every check fails (and keeps the copy), without a query
	if _, err := cacheReferenced(refID(1)); err == nil {
		t.Error("reference check without a pass succeeded")
	}
	if e.scans != 1 || e.nchecks != 0 {
		t.Errorf("%d snapshots, %d fresh checks", e.scans, e.nchecks)
	}
}

// after a failed snapshot the next pass reads it again and evicts
func TestCachePassSnapshotRetriedNextPass(t *testing.T) {
	e := newRefEnv(t)
	e.cached(Node{Id: refID(1)}, 5)
	e.scanErr = errors.New("operation exceeded time limit")
	cachePass()
	if e.evicted(refID(1)) || e.scans != 1 {
		t.Fatalf("failed snapshot: evicted %v, %d snapshots", e.evicted(refID(1)), e.scans)
	}
	e.scanErr = nil
	cachePass()
	if !e.evicted(refID(1)) || e.scans != 2 || e.lookupsAtScan != 0 || passSnapshot() != nil {
		t.Errorf("next pass: evicted %v, %d snapshots (after %d lookups), snapshot left %v", e.evicted(refID(1)), e.scans, e.lookupsAtScan, passSnapshot() != nil)
	}
}

// the snapshot is read only if the pass has work: an expired copy, or the cache filesystem at or
// above the high watermark (even if no copy is then old enough to be tried)
func TestCachePassSnapshotOnlyWithWork(t *testing.T) {
	e := newRefEnv(t)
	e.cached(Node{Id: refID(1)}, 0.5) // recent: neither expired nor old enough for space
	cachePass()                       // high watermark 101: never reached
	if e.scans != 0 || e.totalLookups() != 0 || len(e.logs) != 0 {
		t.Errorf("no work: %d snapshots, lookups %v, logs %q", e.scans, e.lookups, e.logs)
	}
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0
	cachePass()
	if e.scans != 1 || e.totalLookups() != 0 || cache.CacheMap[refID(1)] == nil {
		t.Errorf("at the high watermark: %d snapshots, lookups %v", e.scans, e.lookups)
	}
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 101, 100
	orphan := refID(2) // expired, not in MongoDB: dropped before the reference check
	cache.CacheMap[orphan] = &cache.Item{UUID: orphan, Access: time.Now().Add(-5 * time.Hour)}
	cachePass()
	if e.scans != 2 || e.lookupsAtScan != 0 || e.lookups[orphan] != 1 || cache.CacheMap[orphan] != nil || e.nchecks != 0 {
		t.Errorf("expired copy: %d snapshots, lookups %v, CacheMap %v, %d fresh checks", e.scans, e.lookups, cache.CacheMap, e.nchecks)
	}
}

func TestRootsSummary(t *testing.T) {
	var roots []string
	for i := 0; i < 12; i++ {
		roots = append(roots, fmt.Sprintf("/r%02d", i))
	}
	if got, want := rootsSummary(roots[:2]), "2 data root(s) [/r00 /r01]"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := rootsSummary(roots[:10]), "10 data root(s) [/r00 /r01 /r02 /r03 /r04 /r05 /r06 /r07 /r08 /r09]"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := rootsSummary(roots), "12 data root(s) [/r00 /r01 /r02 /r03 /r04 /r05 /r06 /r07 /r08 /r09] ..."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := rootsSummary(nil), "0 data root(s) []"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// the fresh check under the node lock finds a copy made after the snapshot, in each spelling this
// server writes for one
func TestCachePassFreshCheckFindsNewCopy(t *testing.T) {
	a := testUUID
	for name, c := range map[string]struct {
		own   func(root string) string // file.path of a
		copy  func(root string) string // file.path written for the copy
		clean bool
	}{
		"copy of the owner (Update, getPath)": {func(string) string { return "" }, func(string) string { return fmt.Sprintf("%s/%s.data", getPath(a), a) }, true},
		"copy of a copy (source path as Load rewrites it), PATH_DATA unclean": {func(string) string { return "" },
			func(string) string { p, _ := legacyPathRewrite(layout(dpoolRoot, a)); return p }, false},
		"copy of a node with an own legacy path Load leaves alone": {func(root string) string { return root + "/legacy/" + a + "/" + a + ".data" },
			func(root string) string { return root + "/legacy/" + a + "/" + a + ".data" }, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRefEnv(t)
			root := filepath.Dir(conf.PATH_DATA)
			if !c.clean {
				conf.PATH_DATA += "/"
			}
			n := Node{Id: a}
			n.File.Path = c.own(root)
			e.cached(n, 5)
			e.cached(Node{Id: copy2UUID}, 5) // not referenced: evicted
			e.afterScan = func() {
				cp := Node{Id: copyUUID}
				cp.File.Path = c.copy(root)
				e.f.add(cp)
			}
			cachePass()
			if e.evicted(a) || cache.CacheMap[a] == nil {
				t.Errorf("%s evicted although copy %s refers to it", a, copyUUID)
			}
			if !e.evicted(copy2UUID) {
				t.Errorf("%s not evicted", copy2UUID)
			}
			if len(e.checks[a]) != 1 {
				t.Errorf("fresh checks of %s: %v", a, e.checks[a])
			}
		})
	}
}

// the cache_ttl loop and EvictForSpace share one snapshot; its roots go into every fresh check, and
// a path the snapshot saw once is looked up exactly, in both
func TestCachePassSameSnapshotForSpace(t *testing.T) {
	e := newRefEnv(t)
	a, b, d := testUUID, copy2UUID, otherUUID
	e.cached(Node{Id: a}, 5) // expired, referenced by a legacy /dpool copy (one path: fresh check)
	e.cached(Node{Id: b}, 5) // expired
	e.cached(Node{Id: d}, 2) // not expired (cache_ttl 3 h), evicted for space
	cp := Node{Id: copyUUID}
	cp.File.Path = layout(dpoolRoot, a)
	e.f.add(cp)
	bori := Node{Id: refID(9)}
	bori.File.Path = layout(boristoreRoot, refID(9)) // not in the CacheMap: only its root is recorded
	e.f.add(bori)
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0
	cachePass()
	if e.scans != 1 {
		t.Errorf("%d snapshots in one pass", e.scans)
	}
	if e.evicted(a) || !e.evicted(b) || !e.evicted(d) {
		t.Errorf("evicted: a %v b %v d %v", e.evicted(a), e.evicted(b), e.evicted(d))
	}
	if e.lookups[a] != 2 || len(e.checks[a]) != 2 || !contains(e.checks[a][0], layout(dpoolRoot, a)) || !contains(e.checks[a][1], layout(dpoolRoot, a)) {
		t.Errorf("%s: %d lookups, fresh checks %v; want 2 of each, with the /dpool path", a, e.lookups[a], e.checks[a])
	}
	if passSnapshot() != nil {
		t.Error("snapshot left behind")
	}
	for _, id := range []string{b, d} {
		if len(e.checks[id]) != 1 {
			t.Fatalf("fresh checks of %s: %v", id, e.checks[id])
		}
		for _, p := range []string{dataFile(id), layout(dpoolRoot, id), layout(boristoreRoot, id)} {
			if !contains(e.checks[id][0], p) {
				t.Errorf("fresh check of %s without %q: %v", id, p, e.checks[id][0])
			}
		}
	}
}

// failed fresh checks that return at once (here every other one) do not stop the pass: the others
// are evicted, in the cache_ttl loop and for space (the time budget is tested in the cache package)
func TestCachePassFastFailuresDoNotStop(t *testing.T) {
	e := newRefEnv(t)
	for i := 1; i <= 6; i++ {
		e.cached(Node{Id: refID(i)}, 5)
	}
	e.checkErr = func(n int) error {
		if n%2 == 0 {
			return nil
		}
		return errors.New("operation exceeded time limit")
	}
	cachePass()
	if e.nchecks != 6 || cache.Stopped() {
		t.Errorf("%d fresh checks, stopped %v; want 6 and the pass not stopped", e.nchecks, cache.Stopped())
	}
	n := 0
	for i := 1; i <= 6; i++ {
		if e.evicted(refID(i)) {
			n++
		} else if cache.CacheMap[refID(i)] == nil {
			t.Errorf("%s kept but dropped from the CacheMap", refID(i))
		}
	}
	if n != 3 || len(e.logs) != 3 {
		t.Errorf("%d evicted, logs %q; want 3 and one per failed check", n, e.logs)
	}
	// the next pass, at the high watermark: the cache_ttl loop tries the 3 kept ones again (the first
	// fails, the others are evicted), then EvictForSpace tries the failed one again and evicts it
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0
	e.checkErr = func(n int) error {
		if n == 7 {
			return errors.New("i/o timeout")
		}
		return nil
	}
	cachePass()
	n = 0
	for i := 1; i <= 6; i++ {
		if e.evicted(refID(i)) {
			n++
		}
	}
	if e.nchecks != 10 || n != 6 || cache.Stopped() {
		t.Errorf("%d fresh checks, %d evicted, stopped %v; want 10, 6, false", e.nchecks, n, cache.Stopped())
	}
}

// L4: Load's rewrite of a copy's source path ".../aa/bb/cc/<id>/<id>.data", under any root, is
// always one of id's refCandidates (whatever own path id has), so the fresh check finds a copy made
// from a node whose file.path Load rewrote
func TestLoadRewriteIsCandidate(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	clean := conf.PATH_DATA
	defer func() { conf.PATH_DATA = clean }()
	for _, data := range []string{clean, clean + "/", filepath.Dir(clean) + "/./x/../" + filepath.Base(clean) + "//"} {
		conf.PATH_DATA = data
		for _, id := range []string{testUUID, otherUUID, refID(7)} {
			for _, r := range []string{dpoolRoot, dpoolRoot + "/", "/boristore//shock/./data/", data, clean, "/x/" + id[0:2] + "/" + id[2:4], ""} {
				p, ok := legacyPathRewrite(layout(r, id))
				if !ok {
					t.Errorf("PATH_DATA %q: %q not rewritten", data, layout(r, id))
					continue
				}
				for _, own := range []string{"", p, layout(r, id), dataFile(otherUUID)} {
					if got := refCandidates(id, own, nil); !contains(got, p) {
						t.Errorf("PATH_DATA %q, root %q, own %q: %q not in %v", data, r, own, p, got)
					}
				}
			}
		}
	}
	// Load's results, byte for byte (the function is what Load runs)
	conf.PATH_DATA = clean + "/"
	for in, want := range map[string]string{
		"/dpool/data/60/90/b0/" + testUUID + "/" + testUUID + ".data": clean + "/60/90/b0/" + testUUID + "/" + testUUID + ".data",
		"/r/zz/zz/zz/" + testUUID + "/" + otherUUID + ".data":         clean + "/zz/zz/zz/" + testUUID + "/" + otherUUID + ".data",
		"/r/local/" + testUUID + ".data":                              "",
		"/r/60/90/b0/" + testUUID + "/" + testUUID + ".data.bak":      "",
	} {
		p, ok := legacyPathRewrite(in)
		if ok != (want != "") || (ok && p != want) || (!ok && p != in) {
			t.Errorf("%q: %q %v, want %q", in, p, ok, want)
		}
	}
}

// the snapshot has no node ids: a single path naming U's data file may be U's own legacy file.path.
// The fresh check (id $ne U) looks it up and finds no other node: U is evicted.
func TestCachePassOwnLegacyPathNotReferenced(t *testing.T) {
	e := newRefEnv(t)
	root := filepath.Dir(conf.PATH_DATA)
	for i, own := range []string{layout(dpoolRoot, refID(1)), root + "/legacy/" + refID(2) + ".data"} {
		u := refID(1 + i)
		n := Node{Id: u}
		n.File.Path = own
		e.cached(n, 5)
		e.checks = map[string][][]string{}
		cachePass()
		if !e.evicted(u) || cache.CacheMap[u] != nil {
			t.Errorf("own path %q: %s kept", own, u)
		}
		if len(e.checks[u]) != 1 || !contains(e.checks[u][0], own) {
			t.Errorf("own path %q: fresh checks %v, want one with it", own, e.checks[u])
		}
	}
}

// one path of another node naming U's data file in a spelling that is not a refCandidate: the fresh
// check looks it up because the snapshot saw it, finds it and keeps U
func TestCachePassSinglePathOfOtherNodeReferenced(t *testing.T) {
	e := newRefEnv(t)
	root := filepath.Dir(conf.PATH_DATA)
	u := refID(1)
	odd := root + "/local/" + u + ".data" // no aa/bb/cc: no candidate spelling
	if contains(refCandidates(u, "", map[string]bool{dpoolRoot: true, boristoreRoot: true, conf.PATH_DATA: true}), odd) {
		t.Fatalf("%q is a candidate; the test needs one that is not", odd)
	}
	e.cached(Node{Id: u}, 5)
	cp := Node{Id: copyUUID}
	cp.File.Path = odd
	e.f.add(cp)
	cachePass()
	if e.evicted(u) || cache.CacheMap[u] == nil {
		t.Errorf("%s evicted although %s refers to it", u, copyUUID)
	}
	if len(e.checks[u]) != 1 || !contains(e.checks[u][0], odd) {
		t.Errorf("fresh checks %v, want one with %q", e.checks[u], odd)
	}
}

// a node seen once by the snapshot may save Load's rewrite of its file.path before U's check (a PUT
// holds only that node's lock); the rewrite is looked up too, so the reference is not lost
func TestCachePassSnapshotPathRewrittenAfterScan(t *testing.T) {
	e := newRefEnv(t)
	root := filepath.Dir(conf.PATH_DATA)
	u := refID(1)
	legacy := root + "/r/zz/zz/zz/" + u + "/" + u + ".data" // other aa/bb/cc: neither it nor its rewrite is a candidate
	rewritten, ok := legacyPathRewrite(legacy)
	if !ok || contains(refCandidates(u, "", map[string]bool{root + "/r": true}), rewritten) {
		t.Fatalf("rewrite %q %v: the test needs one that is not a candidate", rewritten, ok)
	}
	e.cached(Node{Id: u}, 5)
	cp := Node{Id: copyUUID}
	cp.File.Path = legacy
	e.f.add(cp)
	e.afterScan = func() { // a Save of the copy's Load result, after the scan
		cp.File.Path = rewritten
		e.f.mu.Lock()
		e.f.nodes[cp.Id] = cp
		e.f.mu.Unlock()
	}
	cachePass()
	if e.evicted(u) || cache.CacheMap[u] == nil {
		t.Errorf("%s evicted although %s refers to it as %q", u, copyUUID, rewritten)
	}
	if len(e.checks[u]) != 1 || !contains(e.checks[u][0], legacy) || !contains(e.checks[u][0], rewritten) {
		t.Errorf("fresh checks %v, want one with %q and %q", e.checks[u], legacy, rewritten)
	}
}

// two paths naming U's data file: one belongs to another node, U is referenced without a fresh
// check or a node load (also when one of them is U's own legacy file.path)
func TestCachePassTwoPathsReferencedWithoutCheck(t *testing.T) {
	e := newRefEnv(t)
	u, v := refID(1), refID(2)
	e.cached(Node{Id: u}, 5)
	for i, p := range []string{dataFile(u), layout(dpoolRoot, u)} {
		cp := Node{Id: refID(10 + i)}
		cp.File.Path = p
		e.f.add(cp)
	}
	own := Node{Id: v}
	own.File.Path = layout(dpoolRoot, v)
	e.cached(own, 5)
	cp := Node{Id: refID(12)}
	cp.File.Path = layout(boristoreRoot, v)
	e.f.add(cp)
	loads := 0
	saved := loadNode
	defer func() { loadNode = saved }()
	loadNode = func(id string) (*Node, error) { loads++; return saved(id) }
	cachePass()
	for _, id := range []string{u, v} {
		if e.evicted(id) || cache.CacheMap[id] == nil {
			t.Errorf("%s evicted", id)
		}
	}
	if e.nchecks != 0 || loads != 0 {
		t.Errorf("%d fresh checks %v, %d node loads; want none", e.nchecks, e.checks, loads)
	}
}

// an id added to the CacheMap after the pass took its ids is not in the snapshot: its check fails
// without a query and the copy is kept (here EvictForSpace tries it); the next pass has it
func TestCachePassIDAddedDuringPassKept(t *testing.T) {
	e := newRefEnv(t)
	u, late := refID(1), refID(2)
	loads := map[string]int{} // the reference check's node loads (cache.LookupNode is e.lookups)
	saved := loadNode
	defer func() { loadNode = saved }()
	loadNode = func(id string) (*Node, error) { loads[id]++; return saved(id) }
	e.cached(Node{Id: u}, 5)
	e.afterScan = func() { e.cached(Node{Id: late}, 5) }
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0
	cachePass()
	if !e.evicted(u) || loads[u] != 1 {
		t.Errorf("%s: evicted %v, %d reference-check loads; want evicted after 1", u, e.evicted(u), loads[u])
	}
	if e.evicted(late) || cache.CacheMap[late] == nil || e.lookups[late] != 1 || len(e.checks[late]) != 0 || loads[late] != 0 {
		t.Errorf("%s: evicted %v, in CacheMap %v, %d lookups, fresh checks %v, %d reference-check loads; want kept after one lookup, no check, no load", late, e.evicted(late), cache.CacheMap[late] != nil, e.lookups[late], e.checks[late], loads[late])
	}
	e.afterScan = nil
	cachePass()
	if !e.evicted(late) || len(e.checks[late]) != 1 || loads[late] != 1 {
		t.Errorf("next pass: %s evicted %v, fresh checks %v, %d reference-check loads", late, e.evicted(late), e.checks[late], loads[late])
	}
	// the check itself: an id outside the set fails, without a load or a query
	setPassRefs(newRefSnapshot([]string{u}))
	defer setPassRefs(nil)
	n, l := e.nchecks, loads[late]
	if _, err := cacheReferenced(late); err == nil || !strings.Contains(err.Error(), "added to the CacheMap after the reference snapshot") || e.nchecks != n || loads[late] != l {
		t.Errorf("check outside the set: %v, %d fresh checks, %d loads", err, e.nchecks-n, loads[late]-l)
	}
}

// reaperPassEnv runs NodeReaper.pass over a refEnv with a fake expired-node query; order records
// the snapshot (cachePass) and the expired-node query in the order they ran
func reaperPassEnv(t *testing.T, expired func() (Nodes, error)) (e *refEnv, order *[]string) {
	e = newRefEnv(t)
	order = &[]string{}
	saved := []interface{}{findExpiredNodes, conf.NODE_DATA_REMOVAL, conf.PATH_CACHE}
	t.Cleanup(func() {
		findExpiredNodes = saved[0].(func(bson.M) (Nodes, error))
		conf.NODE_DATA_REMOVAL = saved[1].(bool)
		conf.PATH_CACHE = saved[2].(string)
	})
	conf.NODE_DATA_REMOVAL = false
	scan := scanDataFileRefs
	scanDataFileRefs = func(add func(path string)) error { *order = append(*order, "snapshot"); return scan(add) }
	findExpiredNodes = func(filter bson.M) (Nodes, error) {
		if filter["$and"] == nil { // getQuery
			t.Errorf("expired-node filter %v", filter)
		}
		*order = append(*order, "expired nodes")
		return expired()
	}
	return
}

// M1: the cache pass runs before the expired nodes are read and deleted: eviction does not wait
// behind expired nodes (each with a copies query, every pass)
func TestReaperPassCacheBeforeExpiry(t *testing.T) {
	var e *refEnv
	e, order := reaperPassEnv(t, func() (Nodes, error) {
		n, _ := e.f.node(refID(2))
		return Nodes{&n}, nil
	})
	e.cached(Node{Id: refID(1)}, 5) // expired cache copy: evicted by the cache pass
	e.f.add(Node{Id: refID(2)})     // expired node: deleted
	copiesQueries := 0
	e.f.findHook = func() {
		if !e.evicted(refID(1)) {
			t.Error("copies query of an expired node before the cache eviction")
		}
		copiesQueries++
	}
	(&NodeReaper{}).pass()
	if got := strings.Join(*order, ","); got != "snapshot,expired nodes" {
		t.Errorf("order %s, want the snapshot first", got)
	}
	if !e.evicted(refID(1)) || strings.Join(e.f.deleted, ",") != refID(2) || copiesQueries != 1 || len(e.logs) != 0 {
		t.Errorf("evicted %v, deleted %v, %d copies queries, logs %q", e.evicted(refID(1)), e.f.deleted, copiesQueries, e.logs)
	}
}

// the expired-node query fails: logged once (naming the expiration_1 index), no node expires in
// that pass, and the cache pass (run before it) still evicts
func TestReaperPassExpiredNodesError(t *testing.T) {
	e, order := reaperPassEnv(t, func() (Nodes, error) {
		return nil, errors.New("error processing query: planner returned error: bad hint")
	})
	e.cached(Node{Id: refID(1)}, 5)
	(&NodeReaper{}).pass()
	if got := strings.Join(*order, ","); got != "snapshot,expired nodes" {
		t.Errorf("order %s, want the snapshot first", got)
	}
	if !e.evicted(refID(1)) || cache.CacheMap[refID(1)] != nil {
		t.Errorf("%s not evicted", refID(1))
	}
	if len(e.logs) != 1 || !strings.Contains(e.logs[0], "cannot read the expired nodes") || !strings.Contains(e.logs[0], "expiration_1") ||
		!strings.Contains(e.logs[0], "bad hint") || !strings.Contains(e.logs[0], "no node expires in this pass") {
		t.Errorf("logs %q, want one naming expiration_1", e.logs)
	}
	if len(e.f.deleted) != 0 {
		t.Errorf("deleted %v", e.f.deleted)
	}
	// without a cache path there is no cache pass; the expired-node query still runs
	conf.PATH_CACHE = ""
	*order = nil
	(&NodeReaper{}).pass()
	if got := strings.Join(*order, ","); got != "expired nodes" {
		t.Errorf("no cache path: order %s", got)
	}
}
