package node

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

// SubsetIndexParams are the form values of PUT /node/{id}/index/subset, read
// by the handler before it responds.
type SubsetIndexParams struct {
	ParentIndex string // parent_index: index the subset entries refer to
	IndexName   string // index_name: name of the new index
	IndicesPath string // path of the subset_indices file, removed by AsyncIndexer
	Admin       bool   // an admin may replace an uploaded index
	// MayReplace, if set, reports whether the acting user may replace an
	// uploaded index of n (node owner, delegate with write rights). It is
	// evaluated on the current node, also after the index was built.
	MayReplace func(n *Node) bool
	User       string // acting user, logged when an uploaded index is replaced
}

// ErrSubsetOverUploaded is wrapped by CheckSubsetIndex when index_name names an
// uploaded index and the user may not replace it.
var ErrSubsetOverUploaded = errors.New("is an uploaded index and can only be replaced by an admin, the node owner or a delegate with write access to the node.")

// CheckSubsetIndex checks the parameters of a custom subset index against n.
func CheckSubsetIndex(n *Node, p *SubsetIndexParams) error {
	if p.ParentIndex == "" {
		return errors.New("Index type subset requires parent_index param.")
	} else if _, has := n.Indexes[p.ParentIndex]; !has {
		return fmt.Errorf("Node %s does not have index of type %s.", n.Id, p.ParentIndex)
	}
	if p.IndexName == "" {
		return errors.New("Index type subset requires index_name param.")
	} else if _, reservedName := index.Indexers[p.IndexName]; reservedName || p.IndexName == "bai" {
		return fmt.Errorf("%s is a reserved index name and cannot be used to create a custom subset index.", p.IndexName)
	} else if err := index.ValidateCustomName(p.IndexName); err != nil {
		return err
	} else if existing, has := n.Indexes[p.IndexName]; has && existing.Uploaded && !p.Admin && !(p.MayReplace != nil && p.MayReplace(n)) {
		return fmt.Errorf("%s %w", p.IndexName, ErrSubsetOverUploaded)
	}
	return nil
}

// AsyncIndexer builds index idxType of node nid. For idxType "subset" the
// index named subset.IndexName is built into a temporary file and moved into
// place under the node lock after subset is checked again.
func AsyncIndexer(idxType string, nid string, colNum int, subset *SubsetIndexParams) {
	// use function closure to get current value of err at return time
	var err error
	defer func() {
		locker.IndexLockMgr.Error(nid, idxType, err)
	}()
	if subset != nil {
		defer os.Remove(subset.IndicesPath)
	}

	// get node - this is read only
	var n *Node
	n, err = Load(nid)
	if err != nil {
		return
	}

	avgSize := int64(0)
	subsetSize := int64(0)
	count := int64(0)
	indexFormat := ""
	subsetName := ""
	subsetTmp := ""

	var f *os.File
	if idxType == "bai" {
		if n.keptFile() {
			err = ErrKeptFileBam
			return
		}
		// samtools reads the path: download an evicted cached copy first
		if err = n.FetchData(); err != nil {
			return
		}
		err = index.CreateBamIndex(n.FilePath())
		if err != nil {
			return
		}
		indexFormat = "bai"
	} else if idxType == "column" {
		idxType = fmt.Sprintf("%s%d", idxType, colNum)
		f, err = n.OpenData() // downloads an evicted cached copy
		if err != nil {
			return
		}
		defer f.Close()
		idxer := index.NewColumnIndexer(f)
		count, indexFormat, err = index.CreateColumnIndex(&idxer, colNum, n.IndexPath()+"/"+idxType+".idx")
		if err != nil {
			return
		}
	} else if idxType == "subset" {
		if err = CheckSubsetIndex(n, subset); err != nil {
			return
		}
		subsetName = subset.IndexName
		parent := n.Indexes[subset.ParentIndex]

		f, err = os.Open(subset.IndicesPath)
		if err != nil {
			return
		}
		defer f.Close()
		idxer := index.NewSubsetIndexer(f)

		// we default to "array" index format for backwards compatibility
		indexFormat = "array"
		if parent.Format == "array" || parent.Format == "matrix" {
			indexFormat = parent.Format
		}
		subsetTmp, err = n.IndexTempPath(subsetName)
		if err != nil {
			return
		}
		defer os.Remove(subsetTmp) // no-op once installed
		count, subsetSize, err = index.CreateSubsetIndex(&idxer, subsetTmp, n.IndexPath()+"/"+subset.ParentIndex+".idx", indexFormat, parent.TotalUnits)
		if err != nil {
			return
		}
	} else if n.File.Size > 0 {
		newIndexer, ok := index.Indexers[idxType] // newIndexer is only a constructor function
		if !ok {
			err = fmt.Errorf("no indexer for index type %q", idxType)
			return
		}
		f, err = n.OpenData() // downloads an evicted cached copy
		if err != nil {
			return
		}
		defer f.Close()
		var idxer index.Indexer
		if n.Type == "subset" {
			idxer = newIndexer(f, n.Type, n.Subset.Index.Format, n.IndexPath()+"/"+n.Subset.Parent.IndexName+".idx")
		} else {
			idxer = newIndexer(f, n.Type, "", "")
		}
		count, indexFormat, err = idxer.Create(n.IndexPath() + "/" + idxType + ".idx")
		if err != nil {
			return
		}
	}

	// lock node for writes
	err = locker.NodeLockMgr.LockNode(nid)
	if err != nil {
		return
	}
	defer locker.NodeLockMgr.UnlockNode(nid)

	// refresh node
	n, err = Load(nid)
	if err != nil {
		return
	}
	if idxType == "subset" {
		// the node may have changed while the index was built
		if err = CheckSubsetIndex(n, subset); err != nil {
			return
		}
	}

	if idxType == "bai" {
		avgSize = 0
	} else if (count == 0) && (n.File.Size > 0) {
		err = errors.New("Index is empty.")
		return
	} else if count > 0 {
		if idxType == "subset" {
			avgSize = subsetSize / count
		} else {
			avgSize = n.File.Size / count
		}
	}

	idxInfo := &IdxInfo{
		Type:        idxType,
		TotalUnits:  count,
		AvgUnitSize: avgSize,
		Format:      indexFormat,
		CreatedOn:   time.Now(),
		Locked:      nil,
	}
	if idxType == "subset" {
		// drop the placeholder that carried the lock of the build
		delete(n.Indexes, idxType)
		old := n.Indexes[subsetName]
		if err = n.InstallIndex(subsetName, subsetTmp, idxInfo); err != nil {
			return
		}
		if old != nil && old.Uploaded {
			logger.Infof("uploaded index replaced: node=%s index=%s user=%s old_sha256=%s", nid, subsetName, subset.User, old.Sha256)
		}
	} else {
		n.SetIndexInfo(idxType, idxInfo)
		err = n.Save()
		if err != nil {
			return
		}
		WakeNodeArchive(nid)
	}

	locker.IndexLockMgr.Remove(nid, idxType)
	return
}
