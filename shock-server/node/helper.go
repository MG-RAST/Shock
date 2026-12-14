package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/google/uuid"
)

// has
func (node *Node) HasFile() bool {
	if node.File.Size == 0 && len(node.File.Checksum) == 0 {
		return false
	}
	return true
}

func (node *Node) HasFileLock() bool {
	node.File.Locked = locker.FileLockMgr.Get(node.Id)
	if node.File.Locked != nil {
		return true
	}
	return false
}

func (node *Node) HasIndexLock(name string) bool {
	if info, ok := node.Indexes[name]; ok {
		info.Locked = locker.IndexLockMgr.Get(node.Id, name)
		if info.Locked != nil {
			return true
		}
	}
	return false
}

func (node *Node) HasIndex(index string) bool {
	if virtIdx[index] {
		return true
	} else {
		if node.HasFile() {
			if _, err := os.Stat(node.IndexPath() + "/" + index); err == nil {
				return true
			}
		}
	}
	return false
}

func (node *Node) HasParent() bool {
	for _, linkage := range node.Linkages {
		if linkage.Type == "parent" {
			return true
		}
	}
	return false
}

// path
func (node *Node) Path() string {
	return getPath(node.Id)
}

func (node *Node) IndexPath() string {
	return getIndexPath(node.Id)
}

// IndexFiles lists the files in the index directory of the node, after the
// missing files of its indexes were restored from the node archive
// (EnsureIndexFiles).
func (node *Node) IndexFiles() []string {
	node.EnsureIndexFiles()
	return getIndexFiles(node.Id)
}

// FilePath returns the path of the data file of node. A file.path naming a
// Shock data file (see dataOwner: copy and subset nodes, also nodes whose
// file.path was written by an older server under another data root such as
// /dpool/... or /boristore/...) gives the owner's data file under the current
// data root, getPath(owner)/<owner>.data; any other file.path (keep_file) is
// returned as stored. The node is not changed: the stored file.path stays as
// it is, and the reference queries (dataReferenceQuery, usesDataOf) keep
// matching it by its "/<owner>.data" suffix.
func (node *Node) FilePath() string {
	if node.File.Path != "" {
		if owner, external := dataOwner(node); !external {
			return getPath(owner) + "/" + owner + ".data"
		}
		return node.File.Path
	}
	return getPath(node.Id) + "/" + node.Id + ".data"
}

// OpenLocalData opens the data file of the node for reading without
// downloading it: a keep_file import through local_paths (see
// openLocalImport), any other file at FilePath.
func (node *Node) OpenLocalData() (*os.File, error) {
	if node.keptFile() {
		return openLocalImport(node.File.Path, conf.PATH_LOCAL)
	}
	return os.Open(node.FilePath())
}

// OpenData opens the data file of the node for reading as FileReader does: a
// keep_file import through local_paths, any other file at FilePath through
// FMOpen, which downloads it again from the node's locations if it is
// missing (e.g. a cached copy evicted by the cache reaper).
func (node *Node) OpenData() (*os.File, error) {
	if node.keptFile() {
		return openLocalImport(node.File.Path, conf.PATH_LOCAL)
	}
	return FMOpen(node.FilePath())
}

// FetchData makes sure the data file of the node is present at FilePath for
// a reader that needs its path (samtools, archive unpacking): it opens it
// through OpenData, which downloads a missing file, and closes it again.
func (node *Node) FetchData() error {
	f, err := node.OpenData()
	if err != nil {
		return err
	}
	return f.Close()
}

// misc
func (node *Node) setId() {
	node.Id = uuid.NewString()
	return
}

func (node *Node) FileExt() string {
	if node.File.Name != "" {
		return filepath.Ext(node.File.Name)
	}
	return ""
}

func (node *Node) ToJson() (s string, err error) {
	m, err := json.Marshal(node)
	s = string(m)
	return
}

func contains(list []string, elem string) bool {
	for _, t := range list {
		if t == elem {
			return true
		}
	}
	return false
}

func getPath(id string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", conf.PATH_DATA, id[0:2], id[2:4], id[4:6], id)
}

// uuid2Path build PATH for UUID
func uuid2Path(id string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", conf.PATH_DATA, id[0:2], id[2:4], id[4:6], id)
}

// uuid2CachePath build Cache Path for UUID
func uuid2CachePath(id string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", conf.PATH_CACHE, id[0:2], id[2:4], id[4:6], id)
}

// Path2uuid extract uuid from path
func Path2uuid(filepath string) string {

	ext := path.Ext(filepath)                     // identify extension
	filename := strings.TrimSuffix(filepath, ext) // find filename
	uuid := path.Base(filename)                   // implement basename cmd

	return uuid
}

func getIndexPath(id string) string {
	return fmt.Sprintf("%s/idx", getPath(id))
}

// getIndexFiles return index files
func getIndexFiles(id string) (files []string) {

	indexpath := getIndexPath(id)

	files, err := filepath.Glob(indexpath + "/*")
	if err != nil {
		// only a malformed pattern (a data path containing glob syntax)
		logger.Errorf("(getIndexFiles) %s: %s", indexpath, err.Error())
	}

	return
}
