package cache

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

const (
	idA = "6090b071-424a-465b-8443-fc1d881a8082"
	idB = "7e5d1c2a-0b1f-4c3d-9e8f-123456789abc"
)

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

type fakeNode struct {
	found      bool
	locations  []string // location entries with stored=true
	unstored   []string // location entries with stored=false
	noMD5      bool
	referenced bool
	err        error         // lookup error
	refErr     error         // reference check error
	cost       time.Duration // how long each lookup and reference check of the node takes (on env.clock)
}

// env is a temp tree with data/ and cache/ plus a fake node table
type env struct {
	t     *testing.T
	root  string
	nodes map[string]fakeNode
	clock time.Time // passClock: advanced by fakeNode.cost
	errs  []string  // what errorf logged
}

func setup(t *testing.T) *env {
	root, err := ioutil.TempDir("", "cache_test")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root, nodes: map[string]fakeNode{}}
	conf.PATH_DATA = filepath.Join(root, "data")
	conf.PATH_CACHE = filepath.Join(root, "cache")
	conf.CACHE_TTL = 1
	conf.LocationsMap = map[string]*conf.LocationConfig{
		"anls3_mgrast": {ID: "anls3_mgrast", Type: "S3", Persistent: true},
		"britain":      {ID: "britain", Type: "Shock", Persistent: false},
		"anlshock":     {ID: "anlshock", Type: "Shock", Persistent: true},
		"mgrast_shock": {ID: "mgrast_shock", Type: "shock", Persistent: true},
		"daos":         {ID: "daos", Type: "Daos", Persistent: true},
		"anltsm":       {ID: "anltsm", Type: "tsm_archive", Persistent: true},
	}
	CacheMap = make(map[string]*Item)
	LookupNode = func(id string) (NodeInfo, error) {
		n, ok := e.nodes[id]
		if !ok {
			return NodeInfo{}, nil
		}
		e.clock = e.clock.Add(n.cost)
		info := NodeInfo{Found: n.found, HasMD5: !n.noMD5}
		for _, l := range n.locations {
			info.Locations = append(info.Locations, NodeLocation{ID: l, Stored: true})
		}
		for _, l := range n.unstored {
			info.Locations = append(info.Locations, NodeLocation{ID: l})
		}
		return info, n.err
	}
	Referenced = func(id string) (bool, error) {
		n := e.nodes[id]
		e.clock = e.clock.Add(n.cost)
		return n.referenced, n.refErr
	}
	LockNode = nil
	LockTransit = nil
	e.clock = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	passClock = func() time.Time { return e.clock }
	errorf = func(format string, a ...interface{}) { e.errs = append(e.errs, fmt.Sprintf(format, a...)) }
	BeginPass() // every test starts a fresh reaper pass
	t.Cleanup(func() {
		passClock, errorf = time.Now, logger.Errorf
		os.RemoveAll(root)
	})
	return e
}

func (e *env) dataDir(id string) string  { d, _ := nodeDir(conf.PATH_DATA, id); return d }
func (e *env) cacheDir(id string) string { d, _ := nodeDir(conf.PATH_CACHE, id); return d }

func (e *env) write(p string, body string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		e.t.Fatal(err)
	}
	if err := ioutil.WriteFile(p, []byte(body), 0644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) link(target string, p string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mkdir(p string) {
	e.t.Helper()
	if err := os.MkdirAll(p, 0755); err != nil {
		e.t.Fatal(err)
	}
}

// s3Copy creates the layout of an S3 import: real files in the cache node dir, one absolute symlink per file in data
func (e *env) s3Copy(id string) {
	c, d := e.cacheDir(id), e.dataDir(id)
	e.write(filepath.Join(c, id+".data"), "data")
	e.write(filepath.Join(c, "idx", "record.idx"), "idx")
	e.mkdir(filepath.Join(d, "idx"))
	e.link(filepath.Join(c, id+".data"), filepath.Join(d, id+".data"))
	e.link(filepath.Join(c, "idx", "record.idx"), filepath.Join(d, "idx", "record.idx"))
	e.write(filepath.Join(d, id+".bson"), "bson")
}

func old(id string) {
	CacheMap[id] = &Item{UUID: id, Access: time.Now().Add(-2 * time.Hour)}
}

func (e *env) exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func (e *env) want(p string, present bool) {
	e.t.Helper()
	if e.exists(p) != present {
		if present {
			e.t.Errorf("%s was removed", p)
		} else {
			e.t.Errorf("%s still exists", p)
		}
	}
}

func inMap(id string) bool {
	_, ok := CacheMap[id]
	return ok
}

func TestRemoveSymlinkedCacheCopy(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"britain", "anls3_mgrast"}}
	e.s3Copy(idA)
	d := e.dataDir(idA)
	e.write(filepath.Join(d, "real.txt"), "real")
	e.write(filepath.Join(d, "idx", "real.idx"), "real")
	outside := filepath.Join(e.root, "outside")
	e.write(filepath.Join(outside, "keep.txt"), "keep")
	e.link(outside, filepath.Join(d, "other"))
	// relative link into the cache node dir
	rel, _ := filepath.Rel(d, filepath.Join(e.cacheDir(idA), "idx", "record.idx"))
	e.link(rel, filepath.Join(d, "rel.idx"))
	old(idA)

	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(e.cacheDir(idA), false)
	e.want(filepath.Join(d, idA+".data"), false)
	e.want(filepath.Join(d, "idx", "record.idx"), false)
	e.want(filepath.Join(d, "rel.idx"), false)
	e.want(filepath.Join(d, idA+".bson"), true)
	e.want(filepath.Join(d, "real.txt"), true)
	e.want(filepath.Join(d, "idx", "real.idx"), true)
	e.want(filepath.Join(d, "idx"), true)
	e.want(filepath.Join(d, "other"), true)
	e.want(filepath.Join(outside, "keep.txt"), true)
	if inMap(idA) {
		t.Error("entry still in CacheMap")
	}
}

func TestRemoveIdxDirSymlink(t *testing.T) {
	// handleIdxZipFile layout: data/<id>/idx is a symlink to cache/<id>/idx
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	c, d := e.cacheDir(idA), e.dataDir(idA)
	e.write(filepath.Join(c, idA+".data"), "data")
	e.write(filepath.Join(c, "idx", "record.idx"), "idx")
	e.link(filepath.Join(c, idA+".data"), filepath.Join(d, idA+".data"))
	e.link(filepath.Join(c, "idx"), filepath.Join(d, "idx"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(c, false)
	e.want(filepath.Join(d, "idx"), false)
	e.want(filepath.Join(d, idA+".data"), false)
	e.want(d, true)
}

func TestRemoveRealDataFile(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	d := e.dataDir(idA)
	e.write(filepath.Join(d, idA+".data"), "data")
	e.write(filepath.Join(d, idA+".bson"), "bson")
	e.write(filepath.Join(d, "idx", "record.idx"), "idx")
	e.mkdir(filepath.Join(e.cacheDir(idA), "idx")) // master-mode ShockImport leaves an empty cache idx dir
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(e.cacheDir(idA), false)
	e.want(filepath.Join(d, idA+".data"), true)
	e.want(filepath.Join(d, idA+".bson"), true)
	e.want(filepath.Join(d, "idx", "record.idx"), true)
	if inMap(idA) {
		t.Error("entry still in CacheMap")
	}

	// a non-empty cache dir next to a real data file is kept
	e.write(filepath.Join(e.cacheDir(idA), "idx", "x.idx"), "x")
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(e.cacheDir(idA), "idx", "x.idx"), true)
	e.want(filepath.Join(d, idA+".data"), true)
}

func TestRemoveNotRefetchableSkipped(t *testing.T) {
	for name, n := range map[string]fakeNode{
		"non-persistent":        {locations: []string{"britain"}},
		"unknown":               {locations: []string{"myhost"}},
		"lowercase shock type":  {locations: []string{"mgrast_shock"}},
		"daos not implemented":  {locations: []string{"daos"}},
		"tsm not fetchable":     {locations: []string{"anltsm"}},
		"none":                  {},
		"stored=false":          {unstored: []string{"anls3_mgrast"}},
		"no md5":                {locations: []string{"anls3_mgrast"}, noMD5: true},
		"no md5, two locations": {locations: []string{"anls3_mgrast", "anlshock"}, noMD5: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			n.found = true
			e.nodes[idA] = n
			e.s3Copy(idA)
			old(idA)
			if err := Remove(idA); err != nil {
				t.Fatal(err)
			}
			e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
			e.want(filepath.Join(e.cacheDir(idA), "idx", "record.idx"), true)
			e.want(filepath.Join(e.dataDir(idA), idA+".data"), true)
			e.want(filepath.Join(e.dataDir(idA), "idx", "record.idx"), true)
			if !inMap(idA) {
				t.Error("entry dropped from the CacheMap (it can become refetchable)")
			}
		})
	}
}

func TestRefetchable(t *testing.T) {
	setup(t)
	for _, c := range []struct {
		info NodeInfo
		want bool
	}{
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"anls3_mgrast", true}}}, true},
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"anlshock", true}}}, false},     // Shock type: never
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"mgrast_shock", true}}}, false}, // shock type: never
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"anlshock", true}, {"anls3_mgrast", true}}}, true},
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"britain", true}, {"anls3_mgrast", false}, {"anls3_mgrast", true}}}, true},
		{NodeInfo{HasMD5: true, Locations: []NodeLocation{{"britain", true}, {"anls3_mgrast", false}}}, false},
		{NodeInfo{HasMD5: false, Locations: []NodeLocation{{"anls3_mgrast", true}}}, false},
		{NodeInfo{HasMD5: true}, false},
	} {
		if got := refetchable(c.info); got != c.want {
			t.Errorf("refetchable(%+v) = %v, want %v", c.info, got, c.want)
		}
	}
}

// review 6, M1: eviction mirrors FMOpen's walk over the locations: an unknown location, a type FMOpen
// does not handle or Daos (which "succeeds" without data) before the S3 location makes the copy
// unevictable; the same location after the S3 one does not matter
func TestRefetchableMirrorsFMOpen(t *testing.T) {
	setup(t)
	s3 := NodeLocation{"anls3_mgrast", true}
	for _, c := range []struct {
		locs []NodeLocation
		want bool
	}{
		{[]NodeLocation{{"myhost", true}, s3}, false},       // unknown id first
		{[]NodeLocation{{"myhost", false}, s3}, false},      // FMOpen walks stored=false entries too
		{[]NodeLocation{{"anltsm", true}, s3}, false},       // type FMOpen does not handle
		{[]NodeLocation{{"daos", true}, s3}, false},         // Daos stops FMOpen without data
		{[]NodeLocation{s3, {"myhost", true}}, true},        // S3 first
		{[]NodeLocation{s3, {"daos", true}}, true},          // S3 first
		{[]NodeLocation{{"britain", true}, s3}, true},       // a failing Shock download goes on to S3
		{[]NodeLocation{{"anls3_mgrast", false}, s3}, true}, // a failing S3 download goes on
		{[]NodeLocation{{"anls3_mgrast", false}, {"myhost", true}}, false},
	} {
		if got := refetchable(NodeInfo{HasMD5: true, Locations: c.locs}); got != c.want {
			t.Errorf("refetchable(%+v) = %v, want %v", c.locs, got, c.want)
		}
	}
}

// review 6, M1: an unknown location before S3: never evicted (cache_ttl or space); S3 first: evicted
func TestUnknownLocationBeforeS3NeverEvicted(t *testing.T) {
	for _, s3First := range []bool{false, true} {
		locs := []string{"myhost", "anls3_mgrast"}
		if s3First {
			locs = []string{"anls3_mgrast", "myhost"}
		}
		t.Run(fmt.Sprintf("s3first=%v/ttl", s3First), func(t *testing.T) {
			e := setup(t)
			e.nodes[idA] = fakeNode{found: true, locations: locs}
			e.s3Copy(idA)
			old(idA)
			if err := Remove(idA); err != nil {
				t.Fatal(err)
			}
			e.want(filepath.Join(e.cacheDir(idA), idA+".data"), !s3First)
			e.want(filepath.Join(e.dataDir(idA), idA+".data"), !s3First)
		})
		t.Run(fmt.Sprintf("s3first=%v/space", s3First), func(t *testing.T) {
			e := setup(t)
			e.nodes[idA] = fakeNode{found: true, locations: locs}
			e.s3Copy(idA)
			CacheMap[idA] = &Item{UUID: idA, Access: time.Now().Add(-5 * time.Hour)}
			diskUsage = func(string) (int, error) { return 99, nil }
			defer func() { diskUsage = DiskUsage }()
			EvictForSpace(95, 90)
			e.want(filepath.Join(e.cacheDir(idA), idA+".data"), !s3First)
			e.want(filepath.Join(e.dataDir(idA), idA+".data"), !s3First)
		})
	}
}

// review 6, L2: a temporary reason (referenced by a copy, data file not a symlink) keeps the entry
// in the CacheMap; once the reason is gone a later pass evicts the copy
func TestRemoveTemporaryReasonsRetried(t *testing.T) {
	t.Run("referenced", func(t *testing.T) {
		e := setup(t)
		e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, referenced: true}
		e.s3Copy(idA)
		old(idA)
		if ok, reason, err := remove(idA, time.Hour); ok || reason != skipReferenced || err != nil || !inMap(idA) {
			t.Fatalf("referenced: %v %q %v, in map %v", ok, reason, err, inMap(idA))
		}
		e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}} // the copy was deleted
		if ok, reason, err := remove(idA, time.Hour); !ok || err != nil {
			t.Fatalf("after the reference is gone: %v %q %v", ok, reason, err)
		}
		e.want(e.cacheDir(idA), false)
	})
	t.Run("data file not a symlink", func(t *testing.T) {
		e := setup(t)
		e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
		e.s3Copy(idA)
		d := filepath.Join(e.dataDir(idA), idA+".data")
		os.Remove(d)
		e.write(d, "real")
		old(idA)
		if ok, reason, err := remove(idA, time.Hour); ok || reason != skipNotCached || err != nil || !inMap(idA) {
			t.Fatalf("not a symlink: %v %q %v, in map %v", ok, reason, err, inMap(idA))
		}
		e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
		os.Remove(d)
		e.link(filepath.Join(e.cacheDir(idA), idA+".data"), d)
		if ok, reason, err := remove(idA, time.Hour); !ok || err != nil {
			t.Fatalf("after the symlink is back: %v %q %v", ok, reason, err)
		}
		e.want(e.cacheDir(idA), false)
	})
}

// 2026-11-16: the Shock location "britain" cannot serve data. A stored persistent location of
// type Shock (any spelling) never makes a cache copy evictable, neither by cache_ttl nor for space;
// an additional stored persistent S3 location does, unless FMOpen does not handle the type before it.
func TestShockLocationNeverEvicts(t *testing.T) {
	for _, shock := range []string{"anlshock", "mgrast_shock"} { // Type "Shock", Type "shock"
		for _, withS3 := range []bool{false, true} {
			locs := []string{shock}
			if withS3 {
				locs = append(locs, "anls3_mgrast")
			}
			// FMOpen's switch does not handle type "shock": in front of S3 it keeps the copy too
			evict := withS3 && shock == "anlshock"
			t.Run(fmt.Sprintf("%s/s3=%v/ttl", shock, withS3), func(t *testing.T) {
				e := setup(t)
				e.nodes[idA] = fakeNode{found: true, locations: locs}
				e.s3Copy(idA)
				old(idA)
				if err := Remove(idA); err != nil {
					t.Fatal(err)
				}
				e.want(filepath.Join(e.cacheDir(idA), idA+".data"), !evict)
				e.want(filepath.Join(e.dataDir(idA), idA+".data"), !evict)
			})
			t.Run(fmt.Sprintf("%s/s3=%v/space", shock, withS3), func(t *testing.T) {
				e := setup(t)
				e.nodes[idA] = fakeNode{found: true, locations: locs}
				e.s3Copy(idA)
				CacheMap[idA] = &Item{UUID: idA, Access: time.Now().Add(-5 * time.Hour)}
				diskUsage = func(string) (int, error) { return 99, nil }
				defer func() { diskUsage = DiskUsage }()
				EvictForSpace(95, 90)
				e.want(filepath.Join(e.cacheDir(idA), idA+".data"), !evict)
				e.want(filepath.Join(e.dataDir(idA), idA+".data"), !evict)
			})
		}
	}
}

func TestRemoveOrphanKept(t *testing.T) {
	e := setup(t)
	// idA is not in the node table
	e.s3Copy(idA)
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	// orphans are left to the cleanup tool: nothing is deleted, the entry is dropped
	e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
	e.want(filepath.Join(e.cacheDir(idA), "idx", "record.idx"), true)
	e.want(filepath.Join(e.dataDir(idA), idA+".bson"), true)
	e.want(filepath.Join(e.dataDir(idA), idA+".data"), true)
	if inMap(idA) {
		t.Error("entry still in CacheMap")
	}
}

func TestRemoveOrphanTakenOverKept(t *testing.T) {
	// before hotfix3 node.Delete moved the data symlink of deleted node A to copy node B without a pin:
	// data/B/B.data -> cache/A/A.data, data/A is gone, A is not in MongoDB, no pin marker
	e := setup(t)
	e.nodes[idB] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	c := e.cacheDir(idA)
	e.write(filepath.Join(c, idA+".data"), "data")
	e.write(filepath.Join(c, "idx", "record.idx"), "idx")
	e.link(filepath.Join(c, idA+".data"), filepath.Join(e.dataDir(idB), idB+".data"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(c, idA+".data"), true)
	e.want(filepath.Join(c, "idx", "record.idx"), true)
	e.want(filepath.Join(e.dataDir(idB), idB+".data"), true)
	if b, err := ioutil.ReadFile(filepath.Join(e.dataDir(idB), idB+".data")); err != nil || string(b) != "data" {
		t.Errorf("copy node B cannot read its data: %q %v", b, err)
	}
	if inMap(idA) {
		t.Error("entry still in CacheMap")
	}
}

func TestRemoveDataFileMissingKept(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.s3Copy(idA)
	d := e.dataDir(idA)
	os.Remove(filepath.Join(d, idA+".data"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
	e.want(filepath.Join(e.cacheDir(idA), "idx", "record.idx"), true)
	e.want(filepath.Join(d, "idx", "record.idx"), true)
	e.want(filepath.Join(d, idA+".bson"), true)
	if !inMap(idA) {
		t.Error("entry dropped from the CacheMap (a temporary reason)")
	}

	// no data node dir at all
	e2 := setup(t)
	e2.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e2.write(filepath.Join(e2.cacheDir(idA), idA+".data"), "data")
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e2.want(filepath.Join(e2.cacheDir(idA), idA+".data"), true)
	if !inMap(idA) {
		t.Error("entry dropped from the CacheMap (a temporary reason)")
	}
}

func TestRemoveBsonSymlinkKept(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.s3Copy(idA)
	c, d := e.cacheDir(idA), e.dataDir(idA)
	os.Remove(filepath.Join(d, idA+".bson"))
	e.write(filepath.Join(c, idA+".bson"), "bson")
	e.link(filepath.Join(c, idA+".bson"), filepath.Join(d, idA+".bson"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	// removing the cache dir would leave the .bson link dangling: nothing is evicted
	e.want(filepath.Join(d, idA+".bson"), true)
	e.want(filepath.Join(c, idA+".bson"), true)
	e.want(filepath.Join(c, idA+".data"), true)
	e.want(filepath.Join(d, idA+".data"), true)
	e.want(filepath.Join(d, "idx", "record.idx"), true)
	if !inMap(idA) {
		t.Error("entry dropped from the CacheMap (a temporary reason)")
	}
}

func TestRemoveLinksIntoSkipsBson(t *testing.T) {
	e := setup(t)
	e.s3Copy(idA)
	c, d := e.cacheDir(idA), e.dataDir(idA)
	os.Remove(filepath.Join(d, idA+".bson"))
	e.link(filepath.Join(c, idA+".data"), filepath.Join(d, idA+".bson"))
	if err := removeLinksInto(d, c, idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(d, idA+".bson"), true)
	e.want(filepath.Join(d, idA+".data"), false)
	e.want(filepath.Join(d, "idx", "record.idx"), false)
}

func TestRemoveSymlinkElsewhereKept(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.s3Copy(idB) // another node's cache copy
	d := e.dataDir(idA)
	// data file of A points into B's cache dir (e.g. taken over), plus an escaping relative link
	e.link(filepath.Join(e.cacheDir(idB), idB+".data"), filepath.Join(d, idA+".data"))
	e.write(filepath.Join(e.cacheDir(idA), "idx", "y.idx"), "y")
	esc := filepath.Join("..", "..", "..", "..", "..", "cache", idA[0:2], idA[2:4], idA[4:6], idA, "..", idB, idB+".data")
	e.link(esc, filepath.Join(d, "esc"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(d, idA+".data"), true)
	e.want(filepath.Join(d, "esc"), true)
	e.want(filepath.Join(e.cacheDir(idB), idB+".data"), true)
	e.want(filepath.Join(e.cacheDir(idA), "idx", "y.idx"), true) // not a cache item, non-empty: kept
}

func TestRemoveNeverFollowsLinks(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.s3Copy(idA)
	c, d := e.cacheDir(idA), e.dataDir(idA)
	outside := filepath.Join(e.root, "outside")
	e.write(filepath.Join(outside, "keep.txt"), "keep")
	e.write(filepath.Join(outside, "sub", "keep2.txt"), "keep")
	// loops
	e.link("loop", filepath.Join(d, "loop"))
	e.link("a", filepath.Join(d, "idx", "b"))
	e.link("b", filepath.Join(d, "idx", "a"))
	e.link("cloop", filepath.Join(c, "cloop"))
	// links to the outside from the cache node dir and from the data node dir
	e.link(outside, filepath.Join(c, "escape"))
	e.link(filepath.Join(outside, "sub"), filepath.Join(c, "idx", "escape2"))
	e.link(outside, filepath.Join(d, "outside"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(c, false)
	e.want(filepath.Join(outside, "keep.txt"), true)
	e.want(filepath.Join(outside, "sub", "keep2.txt"), true)
	e.want(filepath.Join(d, "loop"), true)
	e.want(filepath.Join(d, "idx", "a"), true)
	e.want(filepath.Join(d, "outside"), true)
	e.want(filepath.Join(d, idA+".data"), false)
}

func TestRemoveDataNodeDirSymlinkNotEntered(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	c := e.cacheDir(idA)
	e.write(filepath.Join(c, idA+".data"), "data")
	// the data node dir is a symlink to a directory elsewhere that holds a link into the cache dir
	elsewhere := filepath.Join(e.root, "elsewhere")
	e.link(filepath.Join(c, idA+".data"), filepath.Join(elsewhere, "in.data"))
	e.link(elsewhere, e.dataDir(idA))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(elsewhere, "in.data"), true)
	e.want(e.dataDir(idA), true)
}

func TestRemoveCacheNodeDirSymlink(t *testing.T) {
	// a cache node dir that is itself a symlink: only the link goes, the target is not entered
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	outside := filepath.Join(e.root, "outside")
	e.write(filepath.Join(outside, idA+".data"), "keep")
	e.link(outside, e.cacheDir(idA))
	e.link(filepath.Join(e.cacheDir(idA), idA+".data"), filepath.Join(e.dataDir(idA), idA+".data"))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e.want(e.cacheDir(idA), false)
	e.want(filepath.Join(e.dataDir(idA), idA+".data"), false)
	e.want(filepath.Join(outside, idA+".data"), true)

	// without a data file the node is not a cache item: nothing is deleted
	e2 := setup(t)
	e2.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	outside = filepath.Join(e2.root, "outside")
	e2.write(filepath.Join(outside, idA+".data"), "keep")
	e2.link(outside, e2.cacheDir(idA))
	old(idA)
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	e2.want(e2.cacheDir(idA), true)
	e2.want(filepath.Join(outside, idA+".data"), true)
}

func TestRemoveKeepsBusyRecentReferencedPinned(t *testing.T) {
	cases := map[string]func(e *env){
		"node locked":   func(e *env) { LockNode = func(string) (func(), bool) { return nil, false } },
		"in transit":    func(e *env) { LockTransit = func(string) (func(), bool) { return nil, false } },
		"recent access": func(e *env) { CacheMap[idA].Access = time.Now().Add(-30 * time.Minute) },
		"referenced": func(e *env) {
			e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, referenced: true}
		},
		"lookup error": func(e *env) {
			e.nodes[idA] = fakeNode{err: errors.New("no reachable servers")}
		},
		"reference check error": func(e *env) {
			e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}, refErr: errors.New("no reachable servers")}
		},
		"pinned": func(e *env) {
			if _, err := Pin(idA, "/somewhere/else.data"); err != nil {
				e.t.Fatal(err)
			}
		},
		"orphan pinned": func(e *env) {
			delete(e.nodes, idA)
			if _, err := Pin(idA, "/somewhere/else.data"); err != nil {
				e.t.Fatal(err)
			}
		},
	}
	for name, prep := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
			e.s3Copy(idA)
			old(idA)
			prep(e)
			err := Remove(idA)
			if (name == "lookup error" || name == "reference check error") != (err != nil) {
				t.Errorf("unexpected error result: %v", err)
			}
			e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
			e.want(filepath.Join(e.dataDir(idA), idA+".data"), true)
			e.want(filepath.Join(e.dataDir(idA), "idx", "record.idx"), true)
		})
	}
}

func TestRemoveLocksHeldDuringDelete(t *testing.T) {
	e := setup(t)
	e.nodes[idA] = fakeNode{found: true, locations: []string{"anls3_mgrast"}}
	e.s3Copy(idA)
	old(idA)
	var events []string
	LockNode = func(id string) (func(), bool) {
		events = append(events, "node+")
		return func() { events = append(events, "node-") }, true
	}
	LockTransit = func(id string) (func(), bool) {
		events = append(events, "transit+")
		return func() {
			if e.exists(e.cacheDir(idA)) {
				t.Error("transit lock released before the cache dir was removed")
			}
			events = append(events, "transit-")
		}, true
	}
	if err := Remove(idA); err != nil {
		t.Fatal(err)
	}
	want := "node+,transit+,transit-,node-"
	got := ""
	for i, ev := range events {
		if i > 0 {
			got += ","
		}
		got += ev
	}
	if got != want {
		t.Errorf("lock order %s, want %s", got, want)
	}
}

func TestRemoveInvalidID(t *testing.T) {
	e := setup(t)
	e.write(filepath.Join(conf.PATH_CACHE, "x.data"), "x")
	for _, id := range []string{"..", "../x", "*", ""} {
		CacheMap[id] = &Item{UUID: id}
		if err := Remove(id); err != nil {
			t.Error(err)
		}
		if inMap(id) {
			t.Errorf("%q still in CacheMap", id)
		}
	}
	e.want(filepath.Join(conf.PATH_CACHE, "x.data"), true)
}

func TestRemoveNodeDir(t *testing.T) {
	e := setup(t)
	e.s3Copy(idA)
	e.s3Copy(idB)
	old(idA)
	if err := RemoveNodeDir(idA); err != nil {
		t.Fatal(err)
	}
	e.want(e.cacheDir(idA), false)
	e.want(filepath.Join(e.dataDir(idA), idA+".bson"), true)
	e.want(filepath.Join(e.cacheDir(idB), idB+".data"), true)
	if inMap(idA) {
		t.Error("entry still in CacheMap")
	}
	if _, err := Pin(idB, "/x"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveNodeDir(idB); err != nil {
		t.Fatal(err)
	}
	e.want(filepath.Join(e.cacheDir(idB), idB+".data"), true)
}

func TestLinksInto(t *testing.T) {
	e := setup(t)
	c := e.cacheDir(idA)
	e.write(filepath.Join(c, idA+".data"), "d")
	// cache_path configured through a symlink (alias), links written with the resolved path: only the
	// EvalSymlinks of the node dir's parent can match them (lexically and with Abs they differ)
	alias := filepath.Join(e.root, "alias")
	e.link(conf.PATH_CACHE, alias)
	realCache, err := filepath.EvalSymlinks(conf.PATH_CACHE)
	if err != nil {
		t.Fatal(err)
	}
	viaAlias := filepath.Join(alias, idA[0:2], idA[2:4], idA[4:6], idA)
	e.link(filepath.Join(realCache, idA[0:2], idA[2:4], idA[4:6], idA, idA+".data"), filepath.Join(e.root, "l1"))
	if within(filepath.Join(realCache, idA[0:2]), alias) {
		t.Fatal("test setup: alias and real path are lexically related")
	}
	if !LinksInto(filepath.Join(e.root, "l1"), viaAlias) {
		t.Error("link with the resolved path not recognised for the aliased node dir")
	}
	// a link into a sibling node dir through the same alias is not recognised
	e.link(filepath.Join(realCache, idB[0:2], idB[2:4], idB[4:6], idB, idB+".data"), filepath.Join(e.root, "l1b"))
	if LinksInto(filepath.Join(e.root, "l1b"), viaAlias) {
		t.Error("link into another node dir recognised")
	}
	e.link(filepath.Join(c, idA+".data"), filepath.Join(e.root, "l2"))
	if !LinksInto(filepath.Join(e.root, "l2"), c) {
		t.Error("absolute link not recognised")
	}
	e.link(c+"x/"+idA+".data", filepath.Join(e.root, "l3")) // prefix but different dir
	if LinksInto(filepath.Join(e.root, "l3"), c) {
		t.Error("sibling dir with common prefix recognised")
	}
	if LinksInto(filepath.Join(c, idA+".data"), c) {
		t.Error("regular file recognised as link")
	}
}

func TestInitializeSetsAccess(t *testing.T) {
	setup(t)
	CacheMap = nil
	mtime := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	fa := filepath.Join(conf.PATH_CACHE, idA[0:2], idA[2:4], idA[4:6], idA, idA+".data")
	fb := filepath.Join(conf.PATH_CACHE, idB[0:2], idB[2:4], idB[4:6], idB, idB+".data")
	for _, f := range []string{fa, fb} {
		os.MkdirAll(filepath.Dir(f), 0755)
		if err := ioutil.WriteFile(f, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(fa, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(); err != nil {
		t.Fatal(err)
	}
	if got := CacheMap[idA].Access; !got.Equal(mtime) {
		t.Errorf("Access = %v, want mtime %v", got, mtime)
	}
	if time.Since(CacheMap[idB].Access) > time.Minute {
		t.Errorf("Access of fresh file = %v", CacheMap[idB].Access)
	}
	exp := Expired(time.Hour)
	if len(exp) != 1 || exp[0] != idA {
		t.Errorf("Expired(1h) = %v, want [%s]", exp, idA)
	}
}

func TestAddAndTouchSetAccess(t *testing.T) {
	setup(t)
	Add(idA, 4)
	if time.Since(CacheMap[idA].Access) > time.Minute {
		t.Errorf("Add left Access at %v", CacheMap[idA].Access)
	}
	CacheMap[idA].Access = time.Time{}
	Touch(idA)
	if time.Since(CacheMap[idA].Access) > time.Minute {
		t.Errorf("Touch left Access at %v", CacheMap[idA].Access)
	}
	Touch(idB) // not in the map: no entry is created
	if inMap(idB) {
		t.Error("Touch created an entry")
	}
	CacheMap = nil
	Add(idB, 1) // no cache configured: no panic
}

func TestUnpin(t *testing.T) {
	e := setup(t)
	e.s3Copy(idA)
	marker := filepath.Join(e.cacheDir(idA), idA+pinSuffix)
	if err := Unpin(idA, "/x"); err != nil { // no marker: nothing to do
		t.Fatalf("Unpin without marker: %v", err)
	}
	if _, err := Pin(idA, "/x"); err != nil {
		t.Fatal(err)
	}
	// a marker written for another referrer is kept
	if err := Unpin(idA, "/y"); err == nil {
		t.Error("Unpin removed a marker written for another referrer")
	}
	e.want(marker, true)
	if err := Unpin(idA, "/x"); err != nil {
		t.Fatal(err)
	}
	e.want(marker, false)
	e.want(filepath.Join(e.cacheDir(idA), idA+".data"), true)
	if err := Unpin("not-a-uuid", "/x"); err != nil {
		t.Errorf("Unpin of a non-uuid: %v", err)
	}
}

func TestHoldsData(t *testing.T) {
	e := setup(t)
	if HoldsData(idA) {
		t.Error("missing cache dir holds data")
	}
	e.mkdir(filepath.Join(e.cacheDir(idA), "idx")) // what ShockImport in master mode leaves behind
	e.write(filepath.Join(e.cacheDir(idA), "idx", "record.idx"), "idx")
	if HoldsData(idA) {
		t.Error("cache dir without .data holds data")
	}
	e.write(filepath.Join(e.cacheDir(idA), idA+".data"), "data")
	if !HoldsData(idA) {
		t.Error(".data not seen")
	}
	os.Remove(filepath.Join(e.cacheDir(idA), idA+".data"))
	e.link("/nonexistent", filepath.Join(e.cacheDir(idA), "x.data")) // a dangling .data entry counts too
	if !HoldsData(idA) {
		t.Error("dangling .data symlink not seen")
	}
	if os.Geteuid() != 0 {
		os.Chmod(e.cacheDir(idA), 0300) // unreadable: counts as holding data
		defer os.Chmod(e.cacheDir(idA), 0755)
		if !HoldsData(idA) {
			t.Error("unreadable cache dir does not count as holding data")
		}
	}
	if HoldsData("not-a-uuid") {
		t.Error("non-uuid holds data")
	}
}

// review 3, finding 1: a second Pin keeps the first one's marker; undoing the second never unpins
func TestPinExclusive(t *testing.T) {
	e := setup(t)
	e.s3Copy(idA)
	marker := filepath.Join(e.cacheDir(idA), idA+pinSuffix)
	if IsPinned(idA) {
		t.Fatal("pinned before Pin")
	}
	newly, err := Pin(idA, "/first")
	if err != nil || !newly {
		t.Fatalf("first Pin = %v, %v", newly, err)
	}
	newly, err = Pin(idA, "/second")
	if err != nil || newly {
		t.Fatalf("second Pin = %v, %v; want not newly pinned", newly, err)
	}
	if b, _ := ioutil.ReadFile(marker); string(b) != "/first\n/second\n" {
		t.Errorf("marker %q", b)
	}
	// even if someone tried to undo either hand-over, the marker no longer matches a single referrer
	if err := Unpin(idA, "/second"); err == nil {
		t.Error("Unpin removed a marker shared by two referrers")
	}
	if err := Unpin(idA, "/first"); err == nil {
		t.Error("Unpin removed a marker shared by two referrers")
	}
	e.want(marker, true)
	if !IsPinned(idA) {
		t.Error("IsPinned false with a marker")
	}
	if IsPinned("not-a-uuid") || IsPinned(idB) {
		t.Error("IsPinned true without a marker")
	}
	// a pin into a missing cache dir fails and leaves nothing behind
	if newly, err := Pin(idB, "/x"); err == nil || newly {
		t.Errorf("Pin into a missing dir = %v, %v", newly, err)
	}
	if IsPinned(idB) {
		t.Error("failed Pin left a marker")
	}
}
