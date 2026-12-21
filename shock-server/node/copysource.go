package node

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

var (
	// ErrSourceDataUnavailable is returned (wrapped) when a copy or subset
	// node is not created because the data file of its source is missing
	// locally and cannot be downloaded again (HTTP 503).
	ErrSourceDataUnavailable = errors.New("source data unavailable")
	// ErrSourceNotFound is returned (wrapped) when the source node of a copy
	// or subset node does not exist (any more) (HTTP 404).
	ErrSourceNotFound = errors.New("source node not found")
	// ErrSourceBusy is returned (wrapped) when the node that owns the source
	// data file could not be locked (HTTP 503).
	ErrSourceBusy = errors.New("source node busy")
	// ErrSourceLookup is returned (wrapped) when the source of a copy or
	// subset node, or the node owning its data file, cannot be loaded for a
	// reason other than not existing (database error, HTTP 500).
	ErrSourceLookup = errors.New("source node lookup failed")
	// No longer returned by Delete for a node that owns its data file (such
	// a node stays as data holder, see markDataHolder); kept for the
	// hand-over of a data file found at the place of a node that does not.
	// ErrDataFileMissing is returned (wrapped) by Delete when other nodes use
	// the node's data file and that file is missing locally (HTTP 409).
	ErrDataFileMissing = errors.New("data file missing")
)

// openData opens a data file, downloading it if it is missing (FMOpen);
// replaced in tests.
var openData = FMOpen

// copySourceAttempts is how often lockCopySource locks the owner of the
// source data file before giving up when the owner keeps changing.
const copySourceAttempts = 3

// copySourceLockWait is how long lockCopySource tries in all to lock the
// owner of the source data file, every copySourceLockPoll, without waiting
// in LockNode: the caller holds the lock of the node being written, and a
// Delete of the owner holds the owner's lock while it locks the copy nodes.
// Replaced in tests.
var (
	copySourceLockWait = 60 * time.Second
	copySourceLockPoll = 20 * time.Millisecond
)

// shockDataFilePattern matches a file.path ending in "/<uuid>/<uuid>.data";
// dataOwner also requires both uuids to be equal. This is the rule of the
// 2021 servers (helper.go shockDataFile there): neither the data root nor the
// aa/bb/cc levels are checked, since copies were written under other data
// roots (/dpool/..., /boristore/...).
var shockDataFilePattern = regexp.MustCompile(`/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.data$`)

// dataOwner returns the id of the node that owns the data file of n: n
// itself if its file.path is empty, the node named by a file.path ending in
// "/<uuid>/<uuid>.data" with both uuids equal (n is a copy or subset node, or
// a node whose own data file was recorded under an old data root), or n
// itself with external true for any other file.path (keep_file of a local
// path). The file.path is matched as stored, not cleaned.
func dataOwner(n *Node) (owner string, external bool) {
	if n.File.Path == "" {
		return n.Id, false
	}
	m := shockDataFilePattern.FindStringSubmatch(n.File.Path)
	if m == nil || m[1] != m[2] {
		return n.Id, true
	}
	return m[1], false
}

// lockCopySource loads node srcID, the source of a copy (copy_data) or subset
// (parent_node) node being created or updated as selfID, and locks the node
// that owns its data file (see dataOwner). It returns the source as loaded
// under that lock and the function that releases the lock; the caller holds
// it until the new node is saved, so that a Delete of the owner sees the new
// node among the nodes using the data file and a cache eviction skips it.
//
// If the owner has a file and its data file is missing (evicted from the
// cache, also a dangling link), it is downloaded once through openData. The
// data file of a virtual source or of an external path is not checked.
//
// Errors: the source missing (also after waiting for the lock) wraps
// ErrSourceNotFound; the owner lock not free within copySourceLockWait, or
// the owner changing on every attempt (a Delete handing the file over in
// between), wraps ErrSourceBusy; a data file that cannot be restored
// (download failed, cache dir pinned) wraps ErrSourceDataUnavailable; a
// database error loading the source or the owner wraps ErrSourceLookup. If
// the owner is selfID (whose lock the caller holds and which is not
// re-entrant) an error is returned right away.
func lockCopySource(selfID string, srcID string) (src *Node, unlock func(), err error) {
	if src, err = loadSource(srcID); err != nil {
		return nil, nil, err
	}
	deadline := time.Now().Add(copySourceLockWait)
	owner, external := dataOwner(src)
	for attempt := 0; attempt < copySourceAttempts; attempt++ {
		if owner == selfID {
			return nil, nil, fmt.Errorf("node %s cannot use its own data file (source %s)", selfID, srcID)
		}
		if !tryLockUntil(owner, deadline) {
			return nil, nil, fmt.Errorf("%w: node %s that owns the data file of %s is locked by another request (waited %s); retry later", ErrSourceBusy, owner, srcID, copySourceLockWait)
		}
		lockedOwner := owner
		unlock = func() { locker.NodeLockMgr.UnlockNode(lockedOwner) }

		if src, err = loadSource(srcID); err != nil {
			unlock()
			return nil, nil, err
		}
		if o, ext := dataOwner(src); o != owner || ext != external {
			// the data file moved to another node while waiting for the lock
			unlock()
			owner, external = o, ext
			continue
		}
		if external || src.File.Virtual {
			return src, unlock, nil
		}
		ownerNode := src
		if owner != src.Id {
			if ownerNode, err = loadAny(owner); err != nil {
				if db.IsNotFound(err) {
					// a dangling reference: nothing to restore through it
					return src, unlock, nil
				}
				unlock()
				return nil, nil, fmt.Errorf("%w: loading node %s that owns the data file of %s: %s", ErrSourceLookup, owner, srcID, err.Error())
			}
		}
		if err = ensureDataFile(ownerNode); err != nil {
			unlock()
			return nil, nil, err
		}
		return src, unlock, nil
	}
	return nil, nil, fmt.Errorf("%w: the data file of %s moved to another node %d times while waiting", ErrSourceBusy, srcID, copySourceAttempts)
}

// tryLockUntil takes the lock of id with TryLockNode, polling every
// copySourceLockPoll until deadline, and reports whether it got it.
func tryLockUntil(id string, deadline time.Time) bool {
	for {
		if locker.NodeLockMgr.TryLockNode(id) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(copySourceLockPoll)
	}
}

// loadSource loads node id; a missing node gives an error wrapping
// ErrSourceNotFound, another error one wrapping ErrSourceLookup.
func loadSource(id string) (*Node, error) {
	n, err := Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrSourceNotFound, id)
		}
		return nil, fmt.Errorf("%w: (node.Load) %s", ErrSourceLookup, err.Error())
	}
	return n, nil
}

// ensureDataFile downloads the data file of n once through openData if n has
// a file and its data file is missing. The caller holds the lock of n.
func ensureDataFile(n *Node) error {
	if !n.HasFile() {
		return nil
	}
	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(n.Id), n.Id)
	if _, err := os.Stat(dataFilePath); err == nil {
		return nil
	}
	f, err := openData(dataFilePath)
	if err != nil {
		return fmt.Errorf("%w: copy not created: data file of %s missing locally and not restorable: %s", ErrSourceDataUnavailable, n.Id, err.Error())
	}
	f.Close()
	if _, err = os.Stat(dataFilePath); err != nil {
		return fmt.Errorf("%w: copy not created: data file of %s missing locally and not restorable: still missing after the download: %s", ErrSourceDataUnavailable, n.Id, err.Error())
	}
	return nil
}

// OwnsDataFile reports whether the data file of n is its own
// (<node dir>/<id>.data): not the data file of another node (copy and subset
// nodes) and not an external path (keep_file), see dataOwner.
func (n *Node) OwnsDataFile() bool {
	owner, external := dataOwner(n)
	return owner == n.Id && !external
}
