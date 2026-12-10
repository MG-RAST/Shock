package node

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/MG-RAST/Shock/shock-server/logger"
)

// dataFileName matches the base name <uuid>.data of a node's data file.
var dataFileName = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.data$`)

// refSnapshot is what the cache reaper knows, read once per pass, about the
// file.path values that name a data file (see buildRefSnapshot). It is read
// from the file.path index alone (a covered query, refSnapshotCmd), so it has
// no node ids: it cannot tell a node's own legacy file.path ".../<u>/<u>.data"
// from another node's reference to the data file of <u>. It counts.
type refSnapshot struct {
	ids   map[string]*idRefs // for every id of the set given to newRefSnapshot (the CacheMap at pass start), nothing else
	roots map[string]bool    // the prefix before "/<aa>/<bb>/<cc>/<u>/<u>.data" (aa/bb/cc of <u>) in any file.path
}

// idRefs are the file.path values of the snapshot whose base name is <u>.data,
// for one <u>.
type idRefs struct {
	n     int      // how many: one per node (file.path is one string, its index has one key per node)
	paths []string // the one string while n is 1; none from 2 on (cacheReferenced needs none then)
}

// newRefSnapshot returns an empty snapshot that records the references to the
// data files of ids.
func newRefSnapshot(ids []string) *refSnapshot {
	s := &refSnapshot{ids: make(map[string]*idRefs, len(ids)), roots: map[string]bool{}}
	for _, id := range ids {
		s.ids[id] = &idRefs{}
	}
	return s
}

// The snapshot of the running cache reaper pass, set by beginRefPass before
// the pass locks any node; nil outside a pass (every check fails then). The
// reaper is a single goroutine; the mutex only keeps the state consistent.
var (
	refsMu sync.Mutex
	refs   *refSnapshot
)

// setPassRefs sets the snapshot of the running pass (nil: none).
func setPassRefs(s *refSnapshot) {
	refsMu.Lock()
	defer refsMu.Unlock()
	refs = s
}

// passRefs returns the snapshot of the running pass, nil outside a pass.
func passRefs() *refSnapshot {
	refsMu.Lock()
	defer refsMu.Unlock()
	return refs
}

// add records the file.path p of some node. A base name <u>.data
// (dataFileName) after the last "/" is what dataReferenceQuery(u) matches,
// apart from its $ne: the node may be u itself (an own legacy file.path) or
// another node (a reference). For u in the snapshot's set the path is
// counted, and kept while it is the only one; other u are not recorded (the
// snapshot is bounded by the CacheMap, not by the Nodes collection). The data
// root is recorded from every path. Other base names are ignored.
func (s *refSnapshot) add(p string) {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return
	}
	base := p[i+1:]
	if !dataFileName.MatchString(base) {
		return
	}
	u := strings.TrimSuffix(base, ".data")
	if r := s.ids[u]; r != nil {
		r.n++
		if r.n == 1 {
			r.paths = append(r.paths, p)
		} else {
			r.paths = nil // 2 or more: referenced without a fresh check, no path needed
		}
	}
	if layout := "/" + u[0:2] + "/" + u[2:4] + "/" + u[4:6] + "/" + u + "/" + base; strings.HasSuffix(p, layout) {
		s.roots[strings.TrimSuffix(p, layout)] = true
	}
}

// buildRefSnapshot reads the file.path values that name data files with one
// query (scanDataFileRefs) and records those naming the data file of one of
// ids (see add). Any error, also one in the middle of the iteration, returns
// no snapshot.
func buildRefSnapshot(ids []string) (*refSnapshot, error) {
	s := newRefSnapshot(ids)
	n := 0
	if err := scanDataFileRefs(func(p string) { n++; s.add(p) }); err != nil {
		return nil, err
	}
	one, more := 0, 0
	for _, r := range s.ids {
		if r.n == 1 {
			one++
		} else if r.n > 1 {
			more++
		}
	}
	logger.Infof("(CacheReaper) reference snapshot: %d file.path(s) ending in .data; of %d cached node(s), %d have their data file named by 2 or more file.paths (used by other nodes) and %d by one (checked exactly); %s", n, len(s.ids), more, one, rootsSummary(sortedKeys(s.roots)))
	return s, nil
}

// beginRefPass is cache.References: it reads the snapshot for ids and sets it
// for the pass; end removes it. It also starts the S3 checks of the pass
// again (evictS3).
func beginRefPass(ids []string) (end func(), err error) {
	resetS3Checks()
	s, err := buildRefSnapshot(ids)
	if err != nil {
		return nil, err
	}
	setPassRefs(s)
	return func() { setPassRefs(nil) }, nil
}

// maxLoggedRoots is how many data roots the snapshot log line names.
const maxLoggedRoots = 10

// rootsSummary is "<n> data root(s) [<the first maxLoggedRoots of roots>]",
// followed by " ..." if there are more.
func rootsSummary(roots []string) string {
	if len(roots) <= maxLoggedRoots {
		return fmt.Sprintf("%d data root(s) %v", len(roots), roots)
	}
	return fmt.Sprintf("%d data root(s) %v ...", len(roots), roots[:maxLoggedRoots])
}

func sortedKeys(m map[string]bool) (keys []string) {
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return
}

// refCandidates returns the spellings of the data file of node id that the
// fresh check looks up in file.path. own is id's file.path. A reference this
// server creates spells id's data file one of these ways:
//   - getPath(id)/id.data: a copy or subset of id whose file.path is empty
//     (Update), a hand-over to id (handOverDataFile);
//   - own, if it ends in "/<id>.data": a copy of id itself gets id's file.path
//     verbatim (Update), and so do copies of such a copy;
//   - <root>/aa/bb/cc/id/id.data for every data root of the snapshot: the
//     legacy roots (/dpool/..., /boristore/...) and other spellings of
//     PATH_DATA found in any file.path.
//
// Node.Load does not rewrite file.path in this tree, so a copy made from a
// node that refers to id's data file gets that node's string verbatim; such a
// string was seen by the snapshot (cacheReferenced adds it, see checkPaths)
// unless the referring node was created after it, in which case it was made
// under id's lock from one of the spellings above.
// The node locks that make a new copy wait for (or finish before) the check
// are per process: this assumes that one Shock server writes the Nodes
// collection. id must be a node uuid.
func refCandidates(id string, own string, roots map[string]bool) []string {
	rel := id[0:2] + "/" + id[2:4] + "/" + id[4:6] + "/" + id + "/" + id + ".data"
	set := map[string]bool{getPath(id) + "/" + id + ".data": true}
	if strings.HasSuffix(own, "/"+id+".data") {
		set[own] = true
	}
	for root := range roots {
		set[root+"/"+rel] = true
	}
	return sortedKeys(set)
}

// checkPaths are the file.path values the fresh check of id looks up:
// refCandidates and the paths the snapshot saw naming id's data file (seen).
func checkPaths(id string, own string, roots map[string]bool, seen []string) []string {
	set := map[string]bool{}
	for _, p := range refCandidates(id, own, roots) {
		set[p] = true
	}
	for _, p := range seen {
		set[p] = true
	}
	return sortedKeys(set)
}

// errNotInSnapshot is the answer of cacheReferenced for an id that was not in
// the CacheMap when the pass started: routine on a busy cache, not a failed
// check.
var errNotInSnapshot = errors.New("added to the cache map after the reference snapshot of this pass was read; kept until the next pass")

// cacheReferenced reports whether another node's file.path refers to id's
// data file, using the snapshot of the running pass (outside a pass the check
// fails). own is id's file.path, loaded under its lock.
//   - 2 or more file.paths of the snapshot name id's data file: referenced,
//     without a query (each node has one file.path, so at least one of them is
//     another node's);
//   - otherwise the fresh check: one exact query for id's checkPaths in the
//     file.path of a node other than id (findDataFileRef). A single path that
//     is id's own legacy file.path is then "not referenced", another node's is
//     "referenced", and so is a copy made after the snapshot.
//
// The EvictionGuard calls it holding the node lock of id, and every new copy
// or subset node referring to id's data file is created under that lock
// (lockCopySource), so the fresh check sees the ones created after the
// snapshot. An id that was not in the CacheMap when the pass started is not in
// the snapshot: errNotInSnapshot, and the copy is kept until the next pass.
func cacheReferenced(id string, own string) (referenced bool, err error) {
	s := passRefs()
	if s == nil {
		return false, errors.New("no reference snapshot (no reaper pass running)")
	}
	if !dataFileName.MatchString(id + ".data") {
		return false, fmt.Errorf("%q is not a node id", id)
	}
	r := s.ids[id]
	if r == nil {
		return false, errNotInSnapshot
	}
	if r.n >= 2 {
		return true, nil
	}
	return findDataFileRef(id, checkPaths(id, own, s.roots, r.paths))
}
