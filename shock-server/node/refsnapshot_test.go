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
		name       string
		node, path string
		referenced string // the uuid now referenced, "" for none
		root       string // the data root recorded, "" for none
	}{
		{"copy under PATH_DATA", b, dataFile(a), a, conf.PATH_DATA},
		{"copy under /dpool", b, layout(dpoolRoot, a), a, dpoolRoot},
		{"copy under /boristore", b, layout(boristoreRoot, a), a, boristoreRoot},
		{"Load-cleaned copy, PATH_DATA unclean", b, filepath.Join(conf.PATH_DATA+"/", "60/90/b0", a, a+".data"), a, conf.PATH_DATA},
		{"own legacy path", a, layout(dpoolRoot, a), "", dpoolRoot},
		{"own path under PATH_DATA", a, dataFile(a), "", conf.PATH_DATA},
		{"non-uuid base name", b, root + "/local/sample.data", "", ""},
		{"no aa/bb/cc layout", b, root + "/local/" + a + ".data", a, ""},
		{"dir and file differ", b, getPath(b) + "/" + a + ".data", a, ""},
		{"other aa/bb/cc", b, dpoolRoot + "/aa/bb/cc/" + a + "/" + a + ".data", a, ""},
		{"no slash", b, a + ".data", "", ""},
		{"suffix after .data", b, dataFile(a) + ".bak", "", ""},
		{"x before the uuid", b, getPath(a) + "/x" + a + ".data", "", ""},
	} {
		s := &refSnapshot{ids: map[string]bool{}, roots: map[string]bool{}}
		s.add(c.node, c.path)
		want := map[string]bool{}
		if c.referenced != "" {
			want[c.referenced] = true
		}
		if !reflect.DeepEqual(s.ids, want) {
			t.Errorf("%s: %q of %s references %v, want %v", c.name, c.path, c.node, s.ids, want)
		}
		wantRoots := map[string]bool{}
		if c.root != "" {
			wantRoots[c.root] = true
		}
		if !reflect.DeepEqual(s.roots, wantRoots) {
			t.Errorf("%s: roots %v, want %v", c.name, s.roots, wantRoots)
		}
		// for node uuids the snapshot means what the old per-node query matched
		for _, u := range []string{a, b} {
			old := regexp.MustCompile(dataFileRefQuery(u)["file.path"].(bson.RegEx).Pattern).MatchString(c.path) && c.node != u
			if s.ids[u] != old {
				t.Errorf("%s: snapshot says %s referenced %v, dataFileRefQuery %v", c.name, u, s.ids[u], old)
			}
		}
	}
}

// queryFields reads the query shape of q (mgo keeps it unexported)
func queryFields(q *mgo.Query) (filter, selector, hint interface{}, maxTimeMS int, limit int32) {
	get := func(f reflect.Value) interface{} {
		return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
	}
	op := reflect.ValueOf(q).Elem().FieldByName("query").FieldByName("op")
	opts := op.FieldByName("options")
	return get(op.FieldByName("query")), get(op.FieldByName("selector")), get(opts.FieldByName("Hint")),
		get(opts.FieldByName("MaxTimeMS")).(int), get(op.FieldByName("limit")).(int32)
}

// the two queries as sent: filter, projection, maxTimeMS (both), hint and limit (fresh check)
func TestRefQueries(t *testing.T) {
	c := &mgo.Collection{Database: &mgo.Database{Session: &mgo.Session{}, Name: "ShockDB"}, Name: "Nodes", FullName: "ShockDB.Nodes"}

	filter, selector, hint, maxTime, limit := queryFields(refSnapshotQuery(c))
	if !reflect.DeepEqual(filter, bson.M{"file.path": bson.M{"$gt": "", "$regex": `\.data$`}}) {
		t.Errorf("snapshot filter %#v", filter)
	}
	if !reflect.DeepEqual(selector, bson.M{"id": 1, "file.path": 1, "_id": 0}) {
		t.Errorf("snapshot projection %#v", selector)
	}
	if hint != nil || limit != 0 {
		t.Errorf("snapshot hint %v, limit %d", hint, limit)
	}
	if maxTime != int(refSnapshotMaxTime/time.Millisecond) || maxTime == 0 {
		t.Errorf("snapshot maxTimeMS %d", maxTime)
	}
	// the server must give up before the client: DbTimeout on a clock running twice as fast
	if refSnapshotMaxTime >= db.DbTimeout/2 || refCheckMaxTime >= db.DbTimeout/2 {
		t.Errorf("maxTime %s / %s not below the client's real socket timeout %s", refSnapshotMaxTime, refCheckMaxTime, db.DbTimeout/2)
	}
	rx := regexp.MustCompile(refSnapshotFilter()["file.path"].(bson.M)["$regex"].(string))
	for p, want := range map[string]bool{dataFile(testUUID): true, "/x/sample.data": true, "/x/a.data.bak": false, "/x/adata": false} {
		if rx.MatchString(p) != want {
			t.Errorf("snapshot regex on %q: %v", p, !want)
		}
	}

	paths := []string{"/a/" + testUUID + ".data", "/b/" + testUUID + ".data"}
	filter, selector, hint, maxTime, limit = queryFields(refCheckQuery(c, testUUID, paths))
	if !reflect.DeepEqual(filter, bson.M{"file.path": bson.M{"$in": paths}, "id": bson.M{"$ne": testUUID}}) {
		t.Errorf("check filter %#v", filter)
	}
	if !reflect.DeepEqual(selector, bson.M{"id": 1, "_id": 0}) {
		t.Errorf("check projection %#v", selector)
	}
	if !reflect.DeepEqual(hint, bson.D{{Name: "file.path", Value: 1}}) {
		t.Errorf("check hint %#v", hint)
	}
	if limit != -1 { // mgo's Limit(1): a single batch of one document
		t.Errorf("check limit %d", limit)
	}
	if maxTime != int(refCheckMaxTime/time.Millisecond) || maxTime == 0 {
		t.Errorf("check maxTimeMS %d", maxTime)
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
		scanDataFileRefs = saved[0].(func(func(string, string)) error)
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
	scanDataFileRefs = func(add func(id string, path string)) error {
		e.scans++
		e.lookupsAtScan = e.totalLookups()
		f.mu.Lock()
		for _, id := range f.order {
			if n, ok := f.nodes[id]; ok && n.File.Path > "" && strings.HasSuffix(n.File.Path, ".data") {
				add(id, n.File.Path)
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

// the cache_ttl loop and EvictForSpace share one snapshot; its roots go into every fresh check
func TestCachePassSameSnapshotForSpace(t *testing.T) {
	e := newRefEnv(t)
	a, b, d := testUUID, copy2UUID, otherUUID
	e.cached(Node{Id: a}, 5) // expired, referenced by a legacy /dpool copy
	e.cached(Node{Id: b}, 5) // expired
	e.cached(Node{Id: d}, 2) // not expired (cache_ttl 3 h), evicted for space
	cp := Node{Id: copyUUID}
	cp.File.Path = layout(dpoolRoot, a)
	e.f.add(cp)
	bori := Node{Id: refID(9)}
	bori.File.Path = layout(boristoreRoot, refID(9)) // an own legacy path: a root, no reference
	e.f.add(bori)
	conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = 0, 0
	cachePass()
	if e.scans != 1 {
		t.Errorf("%d snapshots in one pass", e.scans)
	}
	if e.evicted(a) || !e.evicted(b) || !e.evicted(d) {
		t.Errorf("evicted: a %v b %v d %v", e.evicted(a), e.evicted(b), e.evicted(d))
	}
	if e.lookups[a] != 2 || len(e.checks[a]) != 0 {
		t.Errorf("%s: %d lookups, fresh checks %v; want 2 lookups answered by the snapshot", a, e.lookups[a], e.checks[a])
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
