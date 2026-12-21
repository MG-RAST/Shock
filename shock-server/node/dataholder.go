package node

import (
	"fmt"
	"os"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

// Data holders. A node that owns its data file and is deleted while copy or
// subset nodes still name that file is not removed: it is stripped of what
// belonged to its user and marked (Node.DataHolderSince). From then on the
// API does not see it (Load: not found; listings and queries leave it out),
// while the code that serves the data of the other nodes still does
// (loadAny): the data file, the cache directory, the locations and the
// remote objects stay as they are, so a read of a copy node fetches the
// object of the holder as before. When the last node using the data file is
// deleted, the holder is removed like any node (collectDataHolder), with
// [Cache] delete_remote including its remote objects.

// dataHolderGrace is how long a holder is left alone by the sweep
// (SweepDataHolders): nodes that use its data may not be in the database yet
// after a reload or a restore.
var dataHolderGrace = 24 * time.Hour

// markDataHolder turns node, deleted while refs other nodes use its data
// file, into a data holder and saves it. The caller holds the node lock and
// loaded node under it. Kept: the file description (size, checksums,
// format), the locations, the pending-upload mark, the type and the indexes
// with their files (an index built through a copy node is stored with the
// owner). Removed: attributes, ACL, tags, linkages, revisions, expiration,
// priority, the restore flag and the file name. If the save fails the
// sidecar is written back as it was and the node is unchanged.
func (node *Node) markDataHolder(refs int) error {
	orig := *node
	now := time.Now()
	node.Attributes = nil
	node.Acl = acl.Acl{}
	node.Tags = nil
	node.Linkages = nil
	node.Revisions = nil
	node.Expiration = time.Time{}
	node.Priority = 0
	node.Restore = false
	node.File.Name = ""
	node.DataHolderSince = &now

	sidecar := fmt.Sprintf("%s/%s.bson", node.Path(), node.Id)
	before, rerr := os.ReadFile(sidecar)
	if err := node.saveAsIs(); err != nil {
		if rerr == nil {
			if werr := os.WriteFile(sidecar, before, 0600); werr != nil {
				logger.Errorf("(Node->Delete) cannot write back the sidecar of %s after the failed save: %s", node.Id, werr.Error())
			}
		}
		*node = orig
		return fmt.Errorf("(Node->Delete) node %s left unchanged: %d node(s) use its data file and marking it as their data holder failed: %s", node.Id, refs, err.Error())
	}
	logger.Infof("(Node->Delete) node %s deleted; kept as data holder: %d node(s) use its data file", node.Id, refs)
	WakeNodeArchive(node.Id)
	return nil
}

// saveAsIs writes the sidecar and the database record of node as it is: no
// new version and no revision (Save adds both).
func (node *Node) saveAsIs() error {
	node.LastModified = time.Now()
	nbson, err := encodeSidecar(node)
	if err != nil {
		return fmt.Errorf("(bson.Marshal) %s", err.Error())
	}
	sidecar := fmt.Sprintf("%s/%s.bson", node.Path(), node.Id)
	if err = os.WriteFile(sidecar, nbson, 0600); err != nil {
		if err = node.Mkdir(); err != nil {
			return fmt.Errorf("(node.Mkdir) %s", err.Error())
		}
		if err = os.WriteFile(sidecar, nbson, 0600); err != nil {
			return fmt.Errorf("(os.WriteFile) %s", err.Error())
		}
	}
	if err = dbUpsert(node); err != nil {
		return fmt.Errorf("(node.dbUpsert) %s", err.Error())
	}
	return nil
}

// virtualReference returns the id of a virtual node that has id among its
// parts, "" if there is none.
func virtualReference(id string) (string, error) {
	nodes := Nodes{}
	if _, err := dbFind(db.M{"file.virtual_parts": id}, &nodes, "", nil); err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return "", nil
	}
	return nodes[0].Id, nil
}

// collectDataHolder removes node id if it is a data holder that no node uses
// any more, and reports whether it did. It never waits and never fails a
// request: the holder is left for a later call (the delete of another node
// using it, or SweepDataHolders) if its lock is taken, its data file is in
// transit (a fetch or an upload is running), a node still names its data
// file or has it as a virtual part, or any lookup fails.
func collectDataHolder(id string) bool {
	if !locker.NodeLockMgr.TryLockNode(id) {
		logger.Infof("(DataHolder) %s is locked, not collected now", id)
		return false
	}
	defer locker.NodeLockMgr.UnlockNode(id)

	// as the eviction guard: nothing else may work on the data file
	TransitMapMutex.Lock()
	if _, busy := conf.TransitMap[id]; busy {
		TransitMapMutex.Unlock()
		logger.Infof("(DataHolder) the data file of %s is in transit, not collected now", id)
		return false
	}
	conf.TransitMap[id] = struct{}{}
	TransitMapMutex.Unlock()
	defer func() {
		TransitMapMutex.Lock()
		delete(conf.TransitMap, id)
		TransitMapMutex.Unlock()
	}()

	n, err := loadAny(id)
	if err != nil {
		if !db.IsNotFound(err) {
			logger.Errorf("(DataHolder) cannot load %s, not collected: %s", id, err.Error())
		}
		return false
	}
	if n.DataHolderSince == nil {
		return false
	}
	refs, err := findCopies(id)
	if err != nil {
		logger.Errorf("(DataHolder) cannot look up the nodes that use the data file of %s, not collected: %s", id, err.Error())
		return false
	}
	if len(refs) != 0 {
		return false
	}
	v, err := virtualReference(id)
	if err != nil {
		logger.Errorf("(DataHolder) cannot look up the virtual nodes that use %s, not collected: %s", id, err.Error())
		return false
	}
	if v != "" {
		logger.Infof("(DataHolder) %s is a part of virtual node %s, not collected", id, v)
		return false
	}

	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(n.Id), n.Id)
	ownsCacheDir := cache.LinksInto(dataFilePath, n.Id) || !cache.HoldsData(n.Id)
	deleted, err := n.remove(0, "", false, ownsCacheDir)
	if err != nil {
		logger.Errorf("(DataHolder) removing %s failed: %s", id, err.Error())
	}
	if deleted {
		logger.Infof("(DataHolder) %s removed: no node uses its data file any more (holder since %s)", id, n.DataHolderSince.Format(time.RFC3339))
	}
	return deleted
}

// SweepDataHolders collects the data holders older than dataHolderGrace that
// no node uses any more (left behind when collectDataHolder could not run:
// a crash, a busy lock). Only with [Runtime] collect_data_holders; it reads
// the holders with a query on data_holder_since, which has no index.
func SweepDataHolders(now time.Time) (collected int) {
	if !conf.COLLECT_DATA_HOLDERS {
		return 0
	}
	holders := Nodes{}
	if _, err := dbFind(db.M{"data_holder_since": db.M{"$lt": now.Add(-dataHolderGrace)}}, &holders, "", nil); err != nil {
		logger.Errorf("(DataHolder) cannot read the data holders, none collected in this pass: %s", err.Error())
		return 0
	}
	for _, h := range holders {
		if h.DataHolderSince == nil {
			continue
		}
		if collectDataHolder(h.Id) {
			collected++
		}
	}
	return collected
}
