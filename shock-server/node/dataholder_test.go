package node

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
)

// deleteByHandOver deletes node the way Delete did before data holders: the
// data file is handed over to the oldest node that uses it
// (handOverDataFile). Delete still does that for a node that does not own
// the data file other nodes name, and deleteFiles for a regular file; the
// tests of the hand-over itself run it through here for an owner.
func (node *Node) deleteByHandOver() (deleted bool, err error) {
	if err = locker.NodeLockMgr.LockNode(node.Id); err != nil {
		return
	}
	defer locker.NodeLockMgr.UnlockNode(node.Id)
	virtualNodes := Nodes{}
	if _, err = dbFind(db.M{"file.virtual_parts": node.Id}, &virtualNodes, "", nil); err != nil {
		return
	}
	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(node.Id), node.Id)
	ownsCacheDir := cache.LinksInto(dataFilePath, node.Id) || !cache.HoldsData(node.Id)
	copiedNodes, err := node.dataReferences("Delete")
	if err != nil {
		return
	}
	newOwner, pinned, refs := "", false, len(copiedNodes)
	if len(copiedNodes) != 0 {
		if owner, external := dataOwner(node); !dataFileExists(dataFilePath) && node.HasFile() && owner == node.Id && !external {
			return false, fmt.Errorf("(Node->Delete) %w: node %s not deleted", ErrDataFileMissing, node.Id)
		}
		if dataFileExists(dataFilePath) {
			if newOwner, pinned, refs, err = node.handOverDataFile("Delete", dataFilePath, copiedNodes); err != nil {
				return
			}
		}
	}
	return node.remove(refs, newOwner, pinned, ownsCacheDir)
}

func handOverNode(t *testing.T, id string) (bool, error) {
	t.Helper()
	n, err := Load(id)
	mustOK(t, err)
	return n.deleteByHandOver()
}

func startHandOver(t *testing.T, id string) chan deleteResult {
	t.Helper()
	n, err := Load(id)
	mustOK(t, err)
	done := make(chan deleteResult, 1)
	go func() {
		d, e := n.deleteByHandOver()
		done <- deleteResult{d, e}
	}()
	return done
}

// isDataHolder reports whether node id is in the store as a data holder.
func isDataHolder(id string) bool {
	n, err := loadAny(id)
	return err == nil && n.DataHolderSince != nil
}

// holderEnv is a delStore with node a (cached copy of its data file) and its
// copy node b.
func holderEnv(t *testing.T) (s *delStore, a string, b string) {
	t.Helper()
	s = useDelStore(t, http.StatusOK, delContent)
	a, b = uid("da7a01-holder-src"), uid("da7a01-holder-cpy")
	s.addNode(t, a, "")
	cachedCopyOf(t, a)
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	s.addCopy(t, b, a)
	return
}

// Marking keeps what serves the data (file description, locations, indexes,
// type) and removes what belonged to the user. The sidecar says the same,
// the API does not find the node, nothing is moved or downloaded.
func TestDataHolderKeepsDataDropsUserFields(t *testing.T) {
	s, a, b := holderEnv(t)
	noOpenData(t)
	pending := time.Now().Add(-time.Minute)
	n := s.nodes[a]
	n.Attributes = map[string]interface{}{"secret": "x"}
	n.Acl = acl.Acl{Owner: "u1", Read: []string{"u1", "public"}, Write: []string{"u1"}, Delete: []string{"u1"}}
	n.Tags = []string{"t"}
	n.Linkages = []linkage{{Type: "r", Ids: []string{"x"}}}
	n.Revisions = []Node{{Id: a, Attributes: "old"}}
	n.Expiration = time.Now().Add(time.Hour)
	n.Priority = 3
	n.Restore = true
	n.Type = "basic"
	n.File.Name = "name.fastq"
	n.File.Format = "fastq"
	n.Indexes = Indexes{"bai": &IdxInfo{Type: "bai"}}
	n.Locations = []Location{{ID: "remote", Stored: true, ETag: "etag-1"}}
	n.UploadPending = &pending

	deleted, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)

	_, err = Load(a)
	assert.True(t, db.IsNotFound(err), "Load")
	_, err = LockAndLoad(a)
	assert.True(t, db.IsNotFound(err), "LockAndLoad")
	assert.True(t, lockFree(a))
	_, err = loadSource(a)
	assert.ErrorIs(t, err, ErrSourceNotFound, "not a source for new copies")

	h, err := loadAny(a)
	mustOK(t, err)
	if assert.NotNil(t, h.DataHolderSince) {
		assert.WithinDuration(t, time.Now(), *h.DataHolderSince, time.Minute)
	}
	assert.Nil(t, h.Attributes)
	assert.Equal(t, acl.Acl{}, h.Acl)
	assert.Empty(t, h.Tags)
	assert.Empty(t, h.Linkages)
	assert.Empty(t, h.Revisions)
	assert.True(t, h.Expiration.IsZero())
	assert.Zero(t, h.Priority)
	assert.False(t, h.Restore)
	assert.Equal(t, "", h.File.Name)
	// kept
	assert.Equal(t, int64(len(delContent)), h.File.Size)
	assert.Equal(t, md5Of(delContent), h.File.Checksum["md5"])
	assert.Equal(t, "fastq", h.File.Format)
	assert.Equal(t, "basic", h.Type)
	assert.Contains(t, h.Indexes, "bai")
	assert.Equal(t, []Location{{ID: "remote", Stored: true, ETag: "etag-1"}}, h.Locations)
	if assert.NotNil(t, h.UploadPending) {
		assert.True(t, pending.Equal(*h.UploadPending))
	}

	side, err := os.ReadFile(fmt.Sprintf("%s/%s.bson", getPath(a), a))
	mustOK(t, err)
	assert.Contains(t, string(side), "data_holder_since")
	assert.NotContains(t, string(side), "secret")

	assert.Equal(t, dataPath(a), s.path(b), "copy node unchanged")
	assert.True(t, cache.LinksInto(dataPath(a), a), "data file where it was")
	assert.False(t, cache.Pinned(a))
	assert.Equal(t, delContent, readData(t, dataPath(a)))
}

// The review's stale-save case: the request loaded the node, then the
// uploader recorded the location; the delete must not save the old state.
func TestDataHolderDeleteUsesStateUnderLock(t *testing.T) {
	s, a, _ := holderEnv(t)
	s.nodes[a].Locations = nil
	stale, err := Load(a)
	mustOK(t, err)
	s.mu.Lock()
	s.nodes[a].Locations = []Location{{ID: "remote", Stored: true, ETag: "recorded-later"}}
	s.mu.Unlock()

	deleted, err := stale.Delete()
	mustOK(t, err)
	assert.True(t, deleted)
	h, err := loadAny(a)
	mustOK(t, err)
	assert.NotNil(t, h.DataHolderSince)
	assert.Equal(t, []Location{{ID: "remote", Stored: true, ETag: "recorded-later"}}, h.Locations)
}

// A delete that loaded the node before another delete removed it does
// nothing: the record is not written back.
func TestDeleteOfNodeGoneUnderLockDoesNothing(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a := uid("da7a01-gone-src")
	s.addNode(t, a, "")
	writeRegular(t, a)
	stale, err := Load(a)
	mustOK(t, err)
	deleted, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)

	deleted, err = stale.Delete()
	mustOK(t, err)
	assert.True(t, deleted)
	assert.False(t, s.has(a))
	stale.Expiration = time.Now().Add(-time.Hour)
	_, err = stale.DeleteExpired()
	assert.ErrorIs(t, err, errNotExpired)
}

// If the save of the marker fails the node is as it was: record, sidecar and
// files; the delete reports the error.
func TestDataHolderSaveFailureLeavesNode(t *testing.T) {
	s, a, b := holderEnv(t)
	n, err := Load(a)
	mustOK(t, err)
	n.Attributes = map[string]interface{}{"k": "v"}
	mustOK(t, n.Save())
	sidecar := fmt.Sprintf("%s/%s.bson", getPath(a), a)
	before, err := os.ReadFile(sidecar)
	mustOK(t, err)

	s.failSave[a] = errors.New("write concern timeout")
	deleted, err := deleteNode(t, a)
	assert.False(t, deleted)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "left unchanged")
	}
	delete(s.failSave, a)
	cur, err := Load(a)
	mustOK(t, err)
	assert.Nil(t, cur.DataHolderSince)
	assert.NotNil(t, cur.Attributes)
	after, err := os.ReadFile(sidecar)
	mustOK(t, err)
	assert.Equal(t, before, after, "sidecar written back")
	assert.Equal(t, dataPath(a), s.path(b))
	assert.True(t, lockFree(a))

	// and the delete can be repeated
	deleted, err = deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)
	assert.True(t, isDataHolder(a))
}

// A read of the copy node downloads the object of the holder when the
// holder's data file is not there (evicted).
func TestDataHolderServesCopyAfterEviction(t *testing.T) {
	s := useDelStore(t, http.StatusOK, delContent)
	a, b := uid("da7a01-evict-src"), uid("da7a01-evict-cpy")
	s.addNode(t, a, "") // no local data file: as after an eviction
	t.Cleanup(func() { os.RemoveAll(uuid2CachePath(a)) })
	s.addCopy(t, b, a)
	deleted, err := deleteNode(t, a)
	mustOK(t, err)
	assert.True(t, deleted)
	assert.True(t, isDataHolder(a))

	cp, err := Load(b)
	mustOK(t, err)
	r, err := cp.FileReader()
	mustOK(t, err)
	got, err := io.ReadAll(io.NewSectionReader(r, 0, int64(len(delContent))))
	r.Close()
	mustOK(t, err)
	assert.Equal(t, delContent, string(got))
	assert.True(t, cache.LinksInto(dataPath(a), a), "downloaded into the cache dir of the holder")
}

// The holder goes with the last node that uses its data file, and only then.
func TestDataHolderCollectedWithLastCopy(t *testing.T) {
	s, a, b := holderEnv(t)
	c := uid("da7a01-holder-cp2")
	s.addCopy(t, c, a)
	_, err := deleteNode(t, a)
	mustOK(t, err)

	_, err = deleteNode(t, b)
	mustOK(t, err)
	assert.False(t, s.has(b))
	assert.True(t, isDataHolder(a), "another copy node uses the data file")
	assert.Equal(t, delContent, readData(t, dataPath(a)))

	_, err = deleteNode(t, c)
	mustOK(t, err)
	assert.False(t, s.has(a), "holder removed")
	assert.NoDirExists(t, getPath(a))
	assert.NoDirExists(t, uuid2CachePath(a))
	assert.True(t, lockFree(a))
}

// collectDataHolder leaves the holder if anything says it may be in use or
// cannot be checked, and never waits.
func TestDataHolderNotCollected(t *testing.T) {
	for _, why := range []string{"locked", "in transit", "virtual part", "virtual lookup fails", "copy lookup fails", "delete fails", "not a holder"} {
		t.Run(why, func(t *testing.T) {
			s, a, b := holderEnv(t)
			if why != "not a holder" {
				_, err := deleteNode(t, a)
				mustOK(t, err)
			}
			s.mu.Lock()
			delete(s.nodes, b) // the copy node is gone
			s.mu.Unlock()
			switch why {
			case "locked":
				mustOK(t, locker.NodeLockMgr.LockNode(a))
				defer locker.NodeLockMgr.UnlockNode(a)
			case "in transit":
				TransitMapMutex.Lock()
				conf.TransitMap[a] = struct{}{}
				TransitMapMutex.Unlock()
				defer func() {
					TransitMapMutex.Lock()
					delete(conf.TransitMap, a)
					TransitMapMutex.Unlock()
				}()
			case "virtual part":
				s.virtual = map[string]string{a: "some-virtual-node"}
			case "virtual lookup fails":
				s.virtualErr = errors.New("connection refused")
			case "copy lookup fails":
				s.findErr = errors.New("connection refused")
			case "delete fails":
				s.deleteErr = errors.New("connection refused")
			}
			start := time.Now()
			assert.False(t, collectDataHolder(a))
			assert.Less(t, time.Since(start), 2*time.Second, "does not wait")
			assert.True(t, s.has(a), "left alone")
			assert.Equal(t, delContent, readData(t, dataPath(a)), "data file kept")
			if why != "locked" {
				assert.True(t, lockFree(a))
			}
			if why != "in transit" {
				TransitMapMutex.Lock()
				_, busy := conf.TransitMap[a]
				TransitMapMutex.Unlock()
				assert.False(t, busy, "transit released")
			}
		})
	}
}

// Without the reason to keep it, the same holder is collected.
func TestDataHolderCollectedWhenUnused(t *testing.T) {
	s, a, b := holderEnv(t)
	_, err := deleteNode(t, a)
	mustOK(t, err)
	assert.False(t, collectDataHolder(a), "the copy node uses it")
	s.mu.Lock()
	delete(s.nodes, b)
	s.mu.Unlock()
	assert.True(t, collectDataHolder(a))
	assert.False(t, s.has(a))
	assert.False(t, collectDataHolder(a), "gone")
}

// The sweep is off unless collect_data_holders is set, and leaves holders
// younger than the grace period alone.
func TestSweepDataHolders(t *testing.T) {
	s, a, b := holderEnv(t)
	_, err := deleteNode(t, a)
	mustOK(t, err)
	s.mu.Lock()
	delete(s.nodes, b)
	s.mu.Unlock()
	prev := conf.COLLECT_DATA_HOLDERS
	t.Cleanup(func() { conf.COLLECT_DATA_HOLDERS = prev })
	later := time.Now().Add(dataHolderGrace + time.Hour)

	conf.COLLECT_DATA_HOLDERS = false
	assert.Zero(t, SweepDataHolders(later))
	assert.True(t, s.has(a), "sweep off")

	conf.COLLECT_DATA_HOLDERS = true
	assert.Zero(t, SweepDataHolders(time.Now()))
	assert.True(t, s.has(a), "younger than the grace period")

	assert.Equal(t, 1, SweepDataHolders(later))
	assert.False(t, s.has(a))
}

// A holder is no source for a virtual node, and the md5 shortcut does not
// pick it; listings leave it out.
func TestDataHolderHiddenFromQueries(t *testing.T) {
	_, a, _ := holderEnv(t)
	_, err := deleteNode(t, a)
	mustOK(t, err)

	q := db.M{"type": "basic"}
	r := withoutDataHolders(q)
	assert.Equal(t, db.M{"type": "basic", "data_holder_since": nil}, r)
	assert.Equal(t, db.M{"type": "basic"}, q, "query of the caller not changed")
	assert.Equal(t, db.M{"data_holder_since": nil}, withoutDataHolders(nil))

	h, err := loadAny(a)
	mustOK(t, err)
	prev := store
	store = idStore{&memStore{nodes: map[string]*Node{a: h}}}
	t.Cleanup(func() { store = prev })
	v := &Node{Id: uid("da7a01-virtual"), File: file.File{Checksum: map[string]string{}}}
	err = v.addVirtualParts([]string{a})
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "unable to load all node ids")
	}
	assert.Empty(t, v.File.VirtualParts)
}
