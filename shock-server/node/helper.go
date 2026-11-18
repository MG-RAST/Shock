package node

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/golib/go-uuid/uuid"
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

func (node *Node) IndexFiles() []string {
	return getIndexFiles(node.Id)
}

func (node *Node) FilePath() string {
	if node.File.Path != "" {
		return node.File.Path
	}
	return getPath(node.Id) + "/" + node.Id + ".data"
}

// shockDataFilePattern matches a file.path ".../<uuid>/<uuid>.data"; shockDataFile checks that both uuids are equal
var shockDataFilePattern = regexp.MustCompile(`/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.data$`)

// dataFileName matches the base name of a Shock data file, <uuid>.data; keep_file refuses such files
var dataFileName = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.data$`)

// shockDataFile is the one rule for "this file.path is a Shock data file": p ends in
// "/<uuid>/<uuid>.data" with both uuids equal. owner is that uuid and rebased the owner's data file
// under PATH_DATA (getPath(owner)/owner.data). Neither the root nor aa/bb/cc in p is checked: copies
// were written under other data roots (/dpool/mgrast/shock/data/..., /boristore/shock/data/...), and
// Node.Load does not check aa/bb/cc either. Any other non-empty file.path is external (keep_file, or
// a copy or subset of one); Update refuses keep_file of any file named <uuid>.data.
func shockDataFile(p string) (owner, rebased string, ok bool) {
	m := shockDataFilePattern.FindStringSubmatch(p)
	if m == nil || m[1] != m[2] {
		return "", "", false
	}
	return m[1], getPath(m[1]) + "/" + m[1] + ".data", true
}

// misc
func (node *Node) setId() {
	node.Id = uuid.New()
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
		log.Println(err)
		return nil
	}

	return
}
