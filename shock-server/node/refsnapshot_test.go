package node

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// the legacy data roots found in production file.path values
const (
	dpoolRoot     = "/dpool/mgrast/shock/data"
	boristoreRoot = "/boristore/shock/data"
)

// layout spells the data file of id under root: root/aa/bb/cc/id/id.data
func layout(root string, id string) string {
	return root + "/" + id[0:2] + "/" + id[2:4] + "/" + id[4:6] + "/" + id + "/" + id + ".data"
}

func TestRefSnapshotAdd(t *testing.T) {
	a, b := uid("snap-a"), uid("snap-b")
	for _, c := range []struct {
		name  string
		path  string
		named string // the uuid whose data file the path names (counted), "" for none
		root  string // the data root recorded, "" for none
	}{
		{"copy under PATH_DATA", getPath(a) + "/" + a + ".data", a, conf.PATH_DATA},
		{"copy under /dpool", layout(dpoolRoot, a), a, dpoolRoot},
		{"copy under /boristore", layout(boristoreRoot, a), a, boristoreRoot},
		{"PATH_DATA spelled with a double slash", conf.PATH_DATA + "/" + layout("", a), a, conf.PATH_DATA + "/"},
		// no id in the covered scan: b's own legacy path and a copy of b look the same, both count
		{"own legacy path of b, or a copy of b", layout(dpoolRoot, b), b, dpoolRoot},
		{"non-uuid base name", "/x/local/sample.data", "", ""},
		{"non-uuid node dir layout", layout(dpoolRoot, "a1b2c3-not-a-uuid"), "", ""},
		{"no aa/bb/cc layout", "/x/local/" + a + ".data", a, ""},
		{"dir and file differ", getPath(b) + "/" + a + ".data", a, ""},
		{"other aa/bb/cc", dpoolRoot + "/aa/bb/cc/" + a + "/" + a + ".data", a, ""},
		{"no slash", a + ".data", "", ""},
		{"suffix after .data", layout(dpoolRoot, a) + ".bak", "", ""},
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
			// for node uuids the snapshot counts exactly what the copies
			// query's regex matches (its $ne on id is left to the fresh check)
			old := regexp.MustCompile(dataReferenceQuery(u)["file.path"].(db.M)["$regex"].(string)).MatchString(c.path)
			if (r.n == 1) != old {
				t.Errorf("%s: snapshot counts %d for %s, the copies regex matches %v", c.name, r.n, u, old)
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

// the snapshot counts every path naming the data file of an id of its set and
// keeps the string while it is the only one; ids outside the set are not
// recorded, their data roots are
func TestRefSnapshotCountsOnlyTheSet(t *testing.T) {
	a, b, out := uid("set-a"), uid("set-b"), uid("set-out")
	s := newRefSnapshot([]string{a, b})
	s.add(layout(dpoolRoot, a))
	if r := s.ids[a]; r.n != 1 || !reflect.DeepEqual(r.paths, []string{layout(dpoolRoot, a)}) {
		t.Errorf("%s after one path: %+v", a, *r)
	}
	for _, p := range []string{layout(conf.PATH_DATA, a), layout(conf.PATH_DATA, a), layout(boristoreRoot, out), "/x/local/" + out + ".data"} {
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

func TestRefCandidates(t *testing.T) {
	id := uid("cand")
	got := refCandidates(id, "", map[string]bool{dpoolRoot: true, boristoreRoot: true})
	want := []string{layout(boristoreRoot, id), layout(dpoolRoot, id), getPath(id) + "/" + id + ".data"}
	assert.ElementsMatch(t, want, got)

	// the node's own file.path if it names its own data file (a copy gets it verbatim)
	own := "/x/legacy/" + id + "/" + id + ".data"
	assert.Contains(t, refCandidates(id, own, nil), own)
	for _, other := range []string{layout(dpoolRoot, uid("cand-other")), "/x/local/sample.fastq"} {
		assert.NotContains(t, refCandidates(id, other, nil), other)
	}
	// checkPaths adds the paths the snapshot saw
	seen := "/x/odd/" + id + ".data"
	assert.Contains(t, checkPaths(id, "", nil, []string{seen}), seen)
}

func TestRootsSummary(t *testing.T) {
	var roots []string
	for i := 0; i < 12; i++ {
		roots = append(roots, fmt.Sprintf("/r%02d", i))
	}
	assert.Equal(t, "2 data root(s) [/r00 /r01]", rootsSummary(roots[:2]))
	assert.Equal(t, "10 data root(s) [/r00 /r01 /r02 /r03 /r04 /r05 /r06 /r07 /r08 /r09]", rootsSummary(roots[:10]))
	assert.Equal(t, "12 data root(s) [/r00 /r01 /r02 /r03 /r04 /r05 /r06 /r07 /r08 /r09] ...", rootsSummary(roots))
	assert.Equal(t, "0 data root(s) []", rootsSummary(nil))
}

// refEnv runs the eviction guard over a guardStore, with the two reference
// queries counted (and failing on demand) and the charges to the time budget
// of the pass recorded.
type refEnv struct {
	t        *testing.T
	ms       *memStore
	gs       *guardStore
	scans    int
	scanErr  error
	checks   map[string][][]string
	checkErr error
	charged  []string
}

func newRefEnv(t *testing.T) *refEnv {
	t.Helper()
	useEvictionConf(t)
	ms, _ := useMemStore(t, uid("refenv"))
	e := &refEnv{t: t, ms: ms, gs: &guardStore{memStore: ms}, checks: map[string][][]string{}}
	store = e.gs
	prevScan, prevCheck, prevFailed := scanDataFileRefs, findDataFileRef, refFailed
	t.Cleanup(func() {
		scanDataFileRefs, findDataFileRef, refFailed = prevScan, prevCheck, prevFailed
		setPassRefs(nil)
	})
	scanDataFileRefs = func(add func(string)) error {
		e.scans++
		if e.scanErr != nil {
			return e.scanErr
		}
		return dbScanDataFileRefs(add)
	}
	findDataFileRef = func(id string, paths []string) (bool, error) {
		e.checks[id] = append(e.checks[id], paths)
		if e.checkErr != nil {
			return false, e.checkErr
		}
		return dbFindDataFileRef(id, paths)
	}
	refFailed = func(took time.Duration, err error) { e.charged = append(e.charged, err.Error()) }
	return e
}

// cached stores node id (file.path own) with a cached copy that may be evicted
// as far as its locations go.
func (e *refEnv) cached(id string, own string) {
	e.t.Helper()
	e.put(&Node{Id: id, Locations: []Location{{ID: "s3", Stored: true}}, File: fileWith(map[string]string{"md5": "d41d8cd98f00b204e9800998ecf8427e"}, own)})
	withCachedCopy(e.t, id)
}

// put stores n (e.g. a copy node whose file.path names another data file).
func (e *refEnv) put(n *Node) {
	e.ms.mu.Lock()
	defer e.ms.mu.Unlock()
	e.ms.nodes[n.Id] = n
}

// copyOf stores node id whose file.path is p.
func (e *refEnv) copyOf(id string, p string) { e.put(&Node{Id: id, File: fileWith(nil, p)}) }

func (e *refEnv) nchecks() (n int) {
	for _, c := range e.checks {
		n += len(c)
	}
	return
}

// guard runs the eviction guard on id, releases an eviction reservation
// and checks that nothing stays locked.
func (e *refEnv) guard(id string) cache.Decision {
	e.t.Helper()
	d, release := cacheEvictionGuard(id)
	if release != nil {
		release()
	}
	assert.True(e.t, lockFree(id), "lock of %s released", id)
	return d
}

// a failed snapshot gives no snapshot; outside a pass every reference check
// fails without a query, is charged to the pass and keeps the copy
func TestRefSnapshotErrorNoSnapshot(t *testing.T) {
	e := newRefEnv(t)
	a := uid("snaperr-a")
	e.cached(a, "")
	prevGuard, prevRefs := cache.EvictionGuard, cache.References
	t.Cleanup(func() { cache.EvictionGuard, cache.References = prevGuard, prevRefs })
	InitReaper()
	e.scanErr = errors.New("operation exceeded time limit")
	end, err := cache.References([]string{a})
	assert.Nil(t, end)
	assert.ErrorContains(t, err, "operation exceeded time limit")
	assert.Nil(t, passRefs())
	assert.Equal(t, cache.GuardSkip, e.guard(a))
	assert.Equal(t, 0, e.nchecks())
	if assert.Len(t, e.charged, 1) {
		assert.Contains(t, e.charged[0], "no reference snapshot")
	}
	// the next pass reads it again
	e.scanErr = nil
	end, err = cache.References([]string{a})
	if assert.NoError(t, err) {
		assert.Equal(t, cache.GuardEvict, e.guard(a))
		end()
	}
	assert.Nil(t, passRefs())
	assert.Equal(t, 2, e.scans)
}

// the fresh check under the node lock finds a copy made after the snapshot,
// in each spelling this server writes for one; an unreferenced copy is evicted
func TestFreshCheckFindsCopyMadeAfterSnapshot(t *testing.T) {
	for name, c := range map[string]struct {
		own  func(a string) string // file.path of a
		copy func(a string) string // file.path written for the copy
	}{
		"copy of the owner (Update, getPath)": {func(string) string { return "" },
			func(a string) string { return getPath(a) + "/" + a + ".data" }},
		"copy of a node with an own legacy path (copied verbatim)": {func(a string) string { return "/x/legacy/" + a + "/" + a + ".data" },
			func(a string) string { return "/x/legacy/" + a + "/" + a + ".data" }},
		"copy spelled under a legacy root another node uses": {func(string) string { return "" },
			func(a string) string { return layout(dpoolRoot, a) }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRefEnv(t)
			a, b, cp := uid(name+"a"), uid(name+"b"), uid(name+"copy")
			e.cached(a, c.own(a))
			e.cached(b, "")
			e.copyOf(uid(name+"elsewhere"), layout(dpoolRoot, uid(name+"other"))) // gives the snapshot the /dpool root
			inPass(t, a, b)
			e.copyOf(cp, c.copy(a)) // after the snapshot
			assert.Equal(t, cache.GuardSkip, e.guard(a), "%s evicted although %s refers to it", a, cp)
			assert.Equal(t, cache.GuardEvict, e.guard(b))
			if assert.Len(t, e.checks[a], 1) {
				assert.Contains(t, e.checks[a][0], c.copy(a))
			}
			assert.Equal(t, 1, e.scans)
		})
	}
}

// a single path naming U's data file may be U's own legacy file.path: the
// fresh check ($ne U) finds no other node and U is evicted
func TestOwnLegacyPathNotReferenced(t *testing.T) {
	e := newRefEnv(t)
	u1, u2 := uid("own1"), uid("own2")
	own1, own2 := layout(dpoolRoot, u1), "/x/legacy/"+u2+".data"
	e.cached(u1, own1)
	e.cached(u2, own2)
	inPass(t, u1, u2)
	assert.Equal(t, cache.GuardEvict, e.guard(u1))
	assert.Equal(t, cache.GuardEvict, e.guard(u2))
	if assert.Len(t, e.checks[u1], 1) && assert.Len(t, e.checks[u2], 1) {
		assert.Contains(t, e.checks[u1][0], own1)
		assert.Contains(t, e.checks[u2][0], own2)
	}
}

// references to the data file under any root (PATH_DATA, /dpool, /boristore,
// a spelling with no candidate form) made before the snapshot keep the copy
func TestReferenceUnderEveryRootKept(t *testing.T) {
	e := newRefEnv(t)
	var ids []string
	for name, spell := range map[string]func(u string) string{
		"data":      func(u string) string { return getPath(u) + "/" + u + ".data" },
		"dpool":     func(u string) string { return layout(dpoolRoot, u) },
		"boristore": func(u string) string { return layout(boristoreRoot, u) },
		"odd":       func(u string) string { return "/x/local/" + u + ".data" },
	} {
		u := uid("root-" + name)
		e.cached(u, "")
		e.copyOf(uid("root-copy-"+name), spell(u))
		ids = append(ids, u)
	}
	inPass(t, ids...)
	for _, u := range ids {
		assert.Equal(t, cache.GuardSkip, e.guard(u), u)
		assert.Len(t, e.checks[u], 1, u)
	}
}

// two paths naming U's data file: one belongs to another node, U is
// referenced without a fresh check (also when one is U's own legacy path)
func TestTwoPathsReferencedWithoutCheck(t *testing.T) {
	e := newRefEnv(t)
	u, v := uid("two-u"), uid("two-v")
	e.cached(u, "")
	e.copyOf(uid("two-c1"), getPath(u)+"/"+u+".data")
	e.copyOf(uid("two-c2"), layout(dpoolRoot, u))
	e.cached(v, layout(dpoolRoot, v))
	e.copyOf(uid("two-c3"), layout(boristoreRoot, v))
	inPass(t, u, v)
	assert.Equal(t, cache.GuardSkip, e.guard(u))
	assert.Equal(t, cache.GuardSkip, e.guard(v))
	assert.Equal(t, 0, e.nchecks())
}

// an id added to the cache map after the snapshot was read is kept, without
// a query and without a charge to the pass; any id outside a pass is kept
// too, as a failed check
func TestIDAddedAfterSnapshotKept(t *testing.T) {
	e := newRefEnv(t)
	u, late := uid("late-u"), uid("late")
	e.cached(u, "")
	e.cached(late, "")
	assert.Equal(t, cache.GuardSkip, e.guard(u), "outside a pass")
	inPass(t, u)
	assert.Equal(t, cache.GuardSkip, e.guard(late))
	assert.Empty(t, e.checks[late])
	if assert.Len(t, e.charged, 1, "an id outside the snapshot is not a failed check") {
		assert.Contains(t, e.charged[0], "no reference snapshot")
	}
	_, err := cacheReferenced(late, "")
	assert.Equal(t, errNotInSnapshot, err)
	assert.Equal(t, cache.GuardEvict, e.guard(u))
}

// failed lookups and checks keep the copy and are charged to the pass;
// a missing node (orphan) is not a failure
func TestGuardChargesFailures(t *testing.T) {
	e := newRefEnv(t)
	u, broken := uid("charge-u"), uid("charge-broken")
	e.cached(u, "")
	e.cached(broken, "")
	e.gs.loadErr = broken
	withCachedCopy(t, uid("charge-orphan"))
	inPass(t, u, broken, uid("charge-orphan"))
	e.checkErr = errors.New("operation exceeded time limit")
	assert.Equal(t, cache.GuardSkip, e.guard(u))
	assert.Equal(t, cache.GuardSkip, e.guard(broken))
	assert.Equal(t, cache.GuardDrop, e.guard(uid("charge-orphan")))
	assert.Equal(t, []string{"operation exceeded time limit", "connection refused"}, e.charged)
	assert.Empty(t, conf.TransitMap)
	assert.False(t, strings.Contains(strings.Join(e.charged, ","), "not found"))
}
