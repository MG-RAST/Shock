package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/acl"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
)

type Node struct {
	Id           string            `bson:"id" json:"id"`
	Version      string            `bson:"version" json:"version"`
	File         file.File         `bson:"file" json:"file"`
	Attributes   interface{}       `bson:"attributes" json:"attributes"`
	Indexes      Indexes           `bson:"indexes" json:"indexes"`
	Acl          acl.Acl           `bson:"acl" json:"-"`
	VersionParts map[string]string `bson:"version_parts" json:"version_parts"`
	Tags         []string          `bson:"tags" json:"tags"`
	Revisions    []Node            `bson:"revisions" json:"-"`
	Linkages     []linkage         `bson:"linkage" json:"linkage"`
	Priority     int               `bson:"priority" json:"priority"`
	CreatedOn    time.Time         `bson:"created_on" json:"created_on"`
	LastModified time.Time         `bson:"last_modified" json:"last_modified"`
	Expiration   time.Time         `bson:"expiration" json:"expiration"` // 0 means no expiration of Node
	Type         string            `bson:"type" json:"type"`
	Subset       Subset            `bson:"subset" json:"-"`
	Parts        *PartsList        `bson:"parts" json:"parts"`
	Locations    []Location        `bson:"locations" json:"locations"` // see below
	Restore      bool              `bson:"restore" json:"restore"`     // has a restore request been observed
	// UploadPending is when the data file was queued for the auto-upload with
	// auto_upload_release, until the attempt that releases it or ends for
	// good (markUploadPending, finishUpload); the recovery sweep queues the
	// nodes still marked again (SweepUploads, sparse index upload_pending_1).
	UploadPending *time.Time `bson:"upload_pending,omitempty" json:"-"`
	// DataHolderSince is set when the node was deleted while other nodes
	// (copy and subset nodes) still used its data file: the node stays,
	// stripped of what belonged to its user, only as the holder of that data
	// (markDataHolder). Load does not return such a node (loadAny does); it
	// is removed when the last node using its data file is deleted
	// (collectDataHolder).
	DataHolderSince *time.Time `bson:"data_holder_since,omitempty" json:"-"`
}

// Location a data type to represent storage locations (defined in LocationConfig) and status of data in flight
type Location struct {
	ID            string     `bson:"id" json:"id"`                                           // name of the location, if present data is verified to exist in said location
	Stored        bool       `bson:"stored,omitempty" json:"stored,omitempty"`               //
	RequestedDate *time.Time `bson:"requestedDate,omitempty" json:"requestedDate,omitempty"` // what is the date the data item was send on its way
	// ETag of the object, recorded by this server when it released the data
	// file after verifying the object against the content (releaseLocalData);
	// the eviction guard compares it with the object's (evictionS3Refusal).
	// Not part of the JSON: the locations API cannot set it.
	ETag string `bson:"etag,omitempty" json:"-"`
}

type linkage struct {
	Type      string   `bson:"relation" json:"relation"`
	Ids       []string `bson:"ids" json:"ids"`
	Operation string   `bson:"operation" json:"operation"`
}

type Indexes map[string]*IdxInfo

type IdxInfo struct {
	Type        string           `bson:"index_type" json:"-"`
	TotalUnits  int64            `bson:"total_units" json:"total_units"`
	AvgUnitSize int64            `bson:"average_unit_size" json:"average_unit_size"`
	Format      string           `bson:"format" json:"-"`
	CreatedOn   time.Time        `bson:"created_on" json:"created_on"`
	Locked      *locker.LockInfo `bson:"-" json:"locked"`
	Sha256      string           `bson:"sha256,omitempty" json:"sha256,omitempty"`     // sha256 of the index file, set for uploaded indexes
	Uploaded    bool             `bson:"uploaded,omitempty" json:"uploaded,omitempty"` // uploaded by a client; only an admin, the node owner or a delegate with write rights may replace or delete it
}

// Subset is used to store information about a subset node's parent and its index.
// A subset node's index defines the subset of the data file that this node represents.
// A subset node's index is immutable after it is defined.
type Subset struct {
	Parent Parent            `bson:"parent" json:"-"`
	Index  SubsetNodeIdxInfo `bson:"index" json:"-"`
}

type Parent struct {
	Id        string `bson:"id" json:"-"`
	IndexName string `bson:"index_name" json:"-"`
}

type SubsetNodeIdxInfo struct {
	Path        string `bson:"path" json:"-"`
	TotalUnits  int64  `bson:"total_units" json:"-"`
	AvgUnitSize int64  `bson:"average_unit_size" json:"-"`
	Format      string `bson:"format" json:"-"`
}

const (
	longDateForm  = "2006-01-02T15:04:05-07:00"
	shortDateForm = "2006-01-02"
)

func New(uuid string) (node *Node) {
	node = new(Node)
	node.Indexes = make(map[string]*IdxInfo)
	node.File.Checksum = make(map[string]string)

	if uuid == "" {
		node.setId()
	} else {

		logger.Infof("(Node-->New) we need to check with the upstream node (UUID-Master) if UUID is available ")

	}

	return
}

func (node *Node) DBInit() {
	node.File.Locked = locker.FileLockMgr.Get(node.Id)
	for name, info := range node.Indexes {
		info.Locked = locker.IndexLockMgr.Get(node.Id, name)
	}
}

// ErrSourceUnauthorized is returned (wrapped) by CheckSourcesReadable when the
// user may not read one of the source nodes.
var ErrSourceUnauthorized = errors.New(e.UnAuth)

// CanRead reports whether u may read the node, with the same rules as
// GET /node/{id}: owner, admin, a user in the read ACL, or public read.
func (node *Node) CanRead(u *user.User) bool {
	rights := node.Acl.CheckUser(u)
	prights := node.Acl.Check("public")
	return rights["read"] || u.Admin || node.Acl.OwnedBy(u) || prights["read"]
}

// VirtualSources returns the source node ids of a type=virtual request, or nil.
func VirtualSources(params map[string]string) []string {
	if params["type"] != "virtual" {
		return nil
	}
	if source, hasSource := params["source"]; hasSource {
		return strings.Split(source, ",")
	}
	return nil
}

// CheckSourcesReadable returns an error wrapping ErrSourceUnauthorized if u may
// not read every existing node in ids, and, for virtual nodes among them, every
// node they are built from, at any depth. Unknown ids are left to the caller.
func CheckSourcesReadable(u *user.User, ids []string) (err error) {
	seen := map[string]bool{}
	for len(ids) > 0 {
		nodes := Nodes{}
		if _, err = dbFind(db.M{"id": db.M{"$in": ids}}, &nodes, "", nil); err != nil {
			return
		}
		ids = nil
		for _, n := range nodes {
			if seen[n.Id] {
				continue
			}
			seen[n.Id] = true
			if n.DataHolderSince != nil {
				continue // as an unknown id
			}
			if !n.CanRead(u) {
				logger.Error("err@CheckSourcesReadable: (Authenticate) id=" + n.Id + ": " + e.UnAuth)
				return fmt.Errorf("%w: source node %s", ErrSourceUnauthorized, n.Id)
			}
			if n.File.Virtual {
				// each node is expanded once, so cycles end
				ids = append(ids, n.File.VirtualParts...)
			}
		}
	}
	return
}

// setCreatorAcl sets the ACL of a new node created by u. Without owner, u owns
// the node with read, write and delete rights. With owner (a delegate creating
// a node on owner's behalf), owner gets those rights and u keeps read and
// write only.
func setCreatorAcl(node *Node, u *user.User, owner *user.User) {
	if owner == nil {
		node.Acl.SetOwner(u.Uuid)
		node.Acl.Set(u.Uuid, acl.Rights{"read": true, "write": true, "delete": true})
		return
	}
	node.Acl.UnSet(u.Uuid, acl.Rights{"delete": true})
	node.Acl.SetOwner(owner.Uuid)
	node.Acl.Set(owner.Uuid, acl.Rights{"read": true, "write": true, "delete": true})
	if u.Uuid != owner.Uuid {
		node.Acl.Set(u.Uuid, acl.Rights{"read": true, "write": true})
	}
}

func CreateNodeUpload(u *user.User, params map[string]string, files file.FormFiles) (node *Node, err error) {
	return CreateNodeUploadFor(u, nil, params, files)
}

// CreateNodeUploadFor is CreateNodeUpload with an optional owner: a non-nil
// owner owns the new node (see setCreatorAcl). Access to source nodes is
// checked for u.
func CreateNodeUploadFor(u *user.User, owner *user.User, params map[string]string, files file.FormFiles) (node *Node, err error) {
	// if copying node or creating subset node from parent, check if user has rights to the original node

	checkSumMD5, hasCheckSumMD5 := params["checksum-md5"] //TODO make checksum generic using strings.Split("-") ?
	if hasCheckSumMD5 {
		matchingNodes := Nodes{}

		// only nodes u may read: the result must not reveal whether a file
		// with this md5 exists
		q := db.M{"file.checksum.md5": checkSumMD5, "type": "basic"}
		if !u.Admin {
			q["$or"] = []db.M{{"acl.read": "public"}, {"acl.read": db.M{"$in": u.Uuids()}}, {"acl.owner": db.M{"$in": u.Uuids()}}}
		}
		_, err = dbFind(q, &matchingNodes, "", nil)
		if err != nil {
			return nil, err
		}

		for _, matchingNode := range matchingNodes {
			if matchingNode.DataHolderSince == nil && matchingNode.CanRead(u) {
				params["copy_data"] = matchingNode.Id
				delete(params, "path")
				break
			}
		}
		// no readable node found: continue as usual
	}

	if copy_data_id, hasCopyData := params["copy_data"]; hasCopyData {
		var copy_data_node *Node
		copy_data_node, err = loadSource(copy_data_id)
		if err != nil {
			return
		}

		if !copy_data_node.CanRead(u) {
			logger.Error("err@CreateNodeUpload: (Authenticate) id=" + copy_data_id + ": " + e.UnAuth)
			err = fmt.Errorf("%w: copy_data node %s", ErrSourceUnauthorized, copy_data_id)
			return
		}
	}

	if parentNode_id, hasParentNode := params["parent_node"]; hasParentNode {
		var parentNode *Node
		parentNode, err = loadSource(parentNode_id)
		if err != nil {
			return
		}

		if !parentNode.CanRead(u) {
			logger.Error("err@CreateNodeUpload: (Authenticate) id=" + parentNode_id + ": " + e.UnAuth)
			err = fmt.Errorf("%w: parent_node %s", ErrSourceUnauthorized, parentNode_id)
			return
		}
	}

	if err = CheckSourcesReadable(u, VirtualSources(params)); err != nil {
		return
	}

	node = New("")
	node.Type = "basic"

	setCreatorAcl(node, u, owner)

	err = node.Mkdir()
	if err != nil {
		return
	}

	// update saves node
	err = node.Update(params, files, false)
	if err != nil {
		err = fmt.Errorf("(node.Update) %w", err)
		if errors.Is(err, errMovedFileKept) {
			// a move_file source that could not be moved back stays
			node.rmdirKeepData()
		} else {
			node.Rmdir()
		}
		return
	}
	// a subset node consists of its node directory alone, a virtual node's
	// index over the combined file lives only there
	if node.Type == "subset" || node.File.Virtual {
		WakeNodeArchive(node.Id)
	}

	return
}

func CreateNodesFromArchive(u *user.User, params map[string]string, files file.FormFiles, archiveId string) (nodes []*Node, err error) {
	return CreateNodesFromArchiveFor(u, nil, params, files, archiveId)
}

// CreateNodesFromArchiveFor is CreateNodesFromArchive with an optional owner
// of the new nodes (see setCreatorAcl). u must be able to read the archive
// node, otherwise an error wrapping ErrSourceUnauthorized is returned.
func CreateNodesFromArchiveFor(u *user.User, owner *user.User, params map[string]string, files file.FormFiles, archiveId string) (nodes []*Node, err error) {
	// get parent node
	archiveNode, err := Load(archiveId)
	if err != nil {
		return nil, err
	}
	if !archiveNode.CanRead(u) {
		logger.Error("err@CreateNodesFromArchive: (Authenticate) id=" + archiveNode.Id + ": " + e.UnAuth)
		return nil, fmt.Errorf("%w: archive node %s", ErrSourceUnauthorized, archiveNode.Id)
	}
	if archiveNode.File.Size == 0 {
		return nil, errors.New("parent archive node has no file")
	}

	// get format
	aFormat, hasFormat := params["archive_format"]
	if !hasFormat {
		return nil, errors.New("missing archive_format parameter. use one of: " + archive.ArchiveList)
	}
	if !archive.IsValidArchive(aFormat) {
		return nil, errors.New("invalid archive_format parameter. use one of: " + archive.ArchiveList)
	}

	// get attributes
	var attributes interface{}
	if attrFile, ok := files["attributes"]; ok {
		defer attrFile.Remove()
		attr, err := readAttributesFile(attrFile.Path)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(attr, &attributes); err != nil {
			return nil, err
		}
	} else if attrStr, ok := params["attributes_str"]; ok {
		if err = json.Unmarshal([]byte(attrStr), &attributes); err != nil {
			return nil, err
		}
	}

	// get files / delete unpack dir when done
	archivePath := archiveNode.FilePath()
	if archiveNode.keptFile() {
		// a keep_file import: unpack the file opened through local_paths
		af, aerr := openLocalImport(archiveNode.File.Path, conf.PATH_LOCAL)
		if aerr != nil {
			return nil, aerr
		}
		defer af.Close()
		archivePath = fmt.Sprintf("/proc/self/fd/%d", af.Fd())
	} else if err = archiveNode.FetchData(); err != nil {
		// unpacked by path: an evicted cached copy is downloaded first
		return nil, err
	}
	fileList, unpackDir, err := archive.FilesFromArchive(aFormat, archivePath)
	defer os.RemoveAll(unpackDir)
	if err != nil {
		return nil, err
	}

	// preserve acls
	_, preserveAcls := params["preserve_acls"]

	// build nodes
	var tempNodes []*Node
	for _, f := range fileList {
		// create link
		link := linkage{Type: "parent", Operation: aFormat, Ids: []string{archiveId}}
		// create and populate node
		node := New("")
		node.Type = "basic"
		node.Linkages = append(node.Linkages, link)
		node.Attributes = attributes

		if preserveAcls {
			// copy over acls from parent node
			node.Acl = archiveNode.Acl
		}
		// this user (or the delegate's owner) needs to be owner of new nodes
		setCreatorAcl(node, u, owner)

		if err = node.Mkdir(); err != nil {
			return nil, err
		}
		// set file
		ffile := file.FormFile{Name: f.Name, Path: f.Path, Checksum: f.Checksum}
		if err = node.SetFile(ffile); err != nil {
			node.Rmdir()
			return nil, err
		}
		tempNodes = append(tempNodes, node)
	}

	// save nodes, only return those that were created / saved
	for _, n := range tempNodes {
		if serr := n.Save(); serr != nil {
			n.Rmdir()
			continue
		}
		nodes = append(nodes, n)
	}
	return
}

func (node *Node) FileReader() (reader file.ReaderAt, err error) {
	if node.File.Virtual {
		readers := []file.ReaderAt{}
		nodes := Nodes{}
		if _, err := dbFind(db.M{"id": db.M{"$in": node.File.VirtualParts}}, &nodes, "", nil); err != nil {
			return nil, err
		}
		// as when the virtual node was made (addVirtualParts): every source must exist
		if len(nodes) != len(node.File.VirtualParts) {
			return nil, fmt.Errorf("virtual node %s: %d of its %d source nodes not found", node.Id, len(node.File.VirtualParts)-len(nodes), len(node.File.VirtualParts))
		}
		if len(nodes) > 0 {
			for _, n := range nodes {
				if r, err := n.FileReader(); err == nil {
					readers = append(readers, r)
				} else {
					for _, opened := range readers {
						opened.Close()
					}
					return nil, err
				}
			}
		}
		mr, err := file.MultiReaderAt(readers...)
		if err != nil {
			for _, opened := range readers {
				opened.Close()
			}
			return nil, err
		}
		return mr, nil
	}
	if node.keptFile() {
		// a keep_file import: opened through local_paths on every read
		return openLocalImport(node.File.Path, conf.PATH_LOCAL)
	}
	return FMOpen(node.FilePath())
}

func (node *Node) DynamicIndex(name string) (idx index.Index, err error) {
	if index.Has(name) {
		idx = index.NewVirtual(name, node.FilePath(), node.File.Size, 10240)
	} else {
		if _, has := node.Indexes[name]; has {
			idx = index.New()
		} else {
			err_str := fmt.Sprintf("Node %s does not have index of type %s.", node.Id, name)
			err = errors.New(err_str)
		}
	}
	return
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// DeleteFiles delete the files on disk while keeping information in Mongo
// FMopen will stage back the files from external Locations if requested
// data for nodes will subsequently be cached in PATH_CACHE not stored in PATH_DATA
//
// The node stays in the database, so nodes whose file.path names its data file
// (copy and subset nodes) keep reaching the data through it. Only a data file
// that occupies PATH_DATA is handed over to the first of those nodes. Nothing
// is done if the data file is a symlink into the node's own cache dir: moving
// the link frees nothing in PATH_DATA, and the copy node would depend on a
// cache file that the next download of this node replaces. Nor if the data
// file is missing: FMOpen downloads it on the next access through this node,
// and restoring it here would only produce such a symlink.
//
// The caller (ExpireNodeFiles) holds the node lock; taking it again here
// would wait for the 30 minute lock timeout.
func (node *Node) deleteFiles() (err error) {
	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(node.Id), node.Id)
	if cache.LinksInto(dataFilePath, node.Id) {
		logger.Debug(2, "(Node->DeleteFiles) %s: the data file is a cached copy, nothing to free", node.Id)
		return nil
	}
	if !dataFileExists(dataFilePath) {
		logger.Debug(2, "(Node->DeleteFiles) %s: no data file, nothing to free", node.Id)
		return nil
	}
	// Check to see if this node's data file is referenced by another node.
	// If it is, we will move the data file to the first node we find, and point all other nodes to that node's path
	copiedNodes, err := node.dataReferences("DeleteFiles")
	if err != nil {
		return
	}
	if len(copiedNodes) != 0 {
		if _, _, _, err = node.handOverDataFile("DeleteFiles", dataFilePath, copiedNodes); err != nil {
			return
		}
	}

	// we shoudl really delete the index files as well
	logger.Debug(1, "(Node->DeleteFiles) we still need to delete the index files!")
	// IndexFilePath := fmt.Sprintf("%s/%s.idx", node.IndexPath(), indextype)
	// if err = os.Remove(IndexFilePath); err != nil {
	// 	return
	// }

	return
}

// dataFileExists reports whether p (followed if it is a symlink) exists.
func dataFileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// usesDataOf reports whether the file.path of n names the data file of node
// id, with the rule of dataReferenceQuery.
func usesDataOf(n *Node, id string) bool {
	return n.Id != id && strings.HasSuffix(n.File.Path, "/"+id+".data")
}

// handOverDataFile moves the data file of node (dataFilePath) to the first of
// copies that has a file of its own and points the other copies at that file.
// All copy nodes are locked first and then loaded again: copies is the result
// of a query made before, and a request may have changed or deleted a copy
// node while this waited for its lock. Copy nodes that are gone, or whose
// file.path no longer names the data file, are left alone; the others keep
// every change made meanwhile, only their file.path is set. Copy nodes without
// a file (copied while the node had none) are only pointed at the new file;
// if no copy node has a file, nothing is handed over and newOwner is "".
// If the data file is a symlink into the node's cache dir, that dir is
// pinned just before the move, since the new owner will depend on it.
// On error everything done so far is undone (saves reverted, then the file
// moved back and a pin written here removed), so the caller can abort with
// the node intact. If a revert fails, the file stays with the new owner and
// the pin stays too; the node's data file is then missing and FMOpen refuses
// to download into the pinned cache dir. pinned reports whether the cache dir
// is pinned for the new owner. users is the number of copy nodes that still
// used the data file when they were loaded again (0 if none does any more).
func (node *Node) handOverDataFile(fn string, dataFilePath string, copies Nodes) (newOwner string, pinned bool, users int, err error) {
	for _, c := range copies {
		if err = locker.NodeLockMgr.LockNode(c.Id); err != nil {
			return "", false, 0, fmt.Errorf("(Node->%s) node %s left unchanged: its data file is used by node %s, which could not be locked: %s", fn, node.Id, c.Id, err.Error())
		}
		defer locker.NodeLockMgr.UnlockNode(c.Id)
	}
	// reload under the locks; the new owner goes first, in query order
	// (created_on) otherwise
	var owner *Node
	others := Nodes{}
	for _, c := range copies {
		cur, lerr := Load(c.Id)
		if lerr != nil {
			if db.IsNotFound(lerr) {
				logger.Debug(2, "(Node->%s) node %s, which used the data file of %s, is gone", fn, c.Id, node.Id)
				continue
			}
			return "", false, 0, fmt.Errorf("(Node->%s) node %s left unchanged: its data file is used by node %s, which could not be loaded again: %s", fn, node.Id, c.Id, lerr.Error())
		}
		if !usesDataOf(cur, node.Id) {
			logger.Debug(2, "(Node->%s) node %s no longer uses the data file of %s (file.path %q)", fn, c.Id, node.Id, cur.File.Path)
			continue
		}
		if owner == nil && cur.HasFile() {
			owner = cur
			continue
		}
		others = append(others, cur)
	}
	if owner == nil {
		logger.Infof("(Node->%s) data file of %s not handed over: none of the %d node(s) still using it has a file of its own", fn, node.Id, len(others))
		return "", false, len(others), nil
	}
	copies = append(Nodes{owner}, others...)

	// pin just before the move; a pin that was there already stays, and is
	// never removed by the undo below (Pin reports it as not new)
	pinnedHere := false
	if cache.LinksInto(dataFilePath, node.Id) {
		if pinnedHere, err = cache.Pin(node.Id); err != nil {
			return "", false, 0, fmt.Errorf("(Node->%s) node %s left unchanged: its data file is a cached copy shared with node %s and the cache directory cannot be pinned: %s", fn, node.Id, copies[0].Id, err.Error())
		}
		pinned = true
	}
	unpin := func() {
		if pinnedHere {
			if uerr := cache.Unpin(node.Id); uerr != nil {
				logger.Errorf("(Node->%s) cannot unpin the cache directory of %s: %s", fn, node.Id, uerr.Error())
			}
		}
	}

	newDataFilePath := fmt.Sprintf("%s/%s.data", getPath(copies[0].Id), copies[0].Id)
	renamed := false
	if rerr := os.Rename(dataFilePath, newDataFilePath); rerr == nil {
		renamed = true
	} else if _, cerr := util.CopyFile(dataFilePath, newDataFilePath); cerr != nil {
		os.Remove(newDataFilePath)
		unpin()
		return "", false, 0, fmt.Errorf("(Node->%s) node %s left unchanged: its data file is used by node %s and could neither be moved (%s) nor copied (%s) there", fn, node.Id, copies[0].Id, rerr.Error(), cerr.Error())
	} else if pinned {
		// the copy node got a regular file and does not depend on the cache dir
		unpin()
		pinned, pinnedHere = false, false
	}
	undoMove := func() {
		if renamed {
			if uerr := os.Rename(newDataFilePath, dataFilePath); uerr != nil {
				logger.Errorf("(Node->%s) cannot move the data file %s back to %s: %s", fn, newDataFilePath, dataFilePath, uerr.Error())
				return // keep the pin: the copy node's path may depend on it
			}
		} else {
			os.Remove(newDataFilePath)
		}
		unpin()
	}

	type savedPath struct {
		n    *Node
		path string
	}
	done := []savedPath{}
	for index, copiedNode := range copies {
		orig := copiedNode.File.Path
		if index == 0 {
			copiedNode.File.Path = ""
		} else {
			copiedNode.File.Path = newDataFilePath
		}
		if serr := copiedNode.Save(); serr != nil {
			// Restore the database first. The failed save may have been
			// applied anyway (e.g. a timeout after the write), so it is
			// restored as well. Only if every restore worked is the data file
			// moved back: a copy node left at its new path (copies[0] at "")
			// needs the file at newDataFilePath, and one restored to the
			// path of node is still found by the reference query, so the
			// next Delete restores the data file or aborts for it.
			restored := true
			for _, d := range append(done, savedPath{copiedNode, orig}) {
				d.n.File.Path = d.path
				if rerr := d.n.Save(); rerr != nil {
					restored = false
					logger.Errorf("(Node->%s) cannot restore file.path %s of node %s: %s", fn, d.path, d.n.Id, rerr.Error())
				}
			}
			if !restored {
				// keep the file where it is now, and the pin with it
				logger.Errorf("(Node->%s) leaving the data file of %s at %s (pinned: %v): the copy nodes could not all be restored", fn, node.Id, newDataFilePath, pinned)
				return owner.Id, pinned, len(copies), fmt.Errorf("(Node->%s) node %s not deleted: saving node %s after handing over the data file failed (%s) and the hand-over could not be fully undone; the data file stays at %s", fn, node.Id, copiedNode.Id, serr.Error(), newDataFilePath)
			}
			undoMove()
			return "", false, 0, fmt.Errorf("(Node->%s) node %s left unchanged: saving node %s after handing over the data file failed, hand-over undone: %s", fn, node.Id, copiedNode.Id, serr.Error())
		}
		done = append(done, savedPath{copiedNode, orig})
	}
	return owner.Id, pinned, len(copies), nil
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// ExpireNode -- delete the node from Mongo and Disk
//
// If other nodes name the data file of node in their file.path (copy and
// subset nodes) and node owns that file, node is not removed: it stays as
// the holder of the data, hidden from the API (see markDataHolder), until
// the last of those nodes is deleted (see collectDataHolder, called here
// after the delete of a node that used the data file of another). Nothing is
// moved or downloaded for that. The cache dir is removed only if the node
// owned it (see ownsCacheDir).
//
// With [Cache] delete_remote the objects of the node at its S3 locations are
// queued for deletion right before the node record is removed (see
// queueRemoteDeletes); a background worker deletes them.
//
// The node lock is released when Delete returns. Its entry stays in the lock
// manager (RemoveOld drops it later): a request waiting for it gets it and
// finds the node gone, and later lockers of the id wait for the same lock.
func (node *Node) Delete() (deleted bool, err error) {
	deleted, err = node.delete(false)
	if deleted {
		node.collectAfterDelete()
	}
	return
}

// collectAfterDelete runs after a successful delete of node, with the node
// lock released and node as it was loaded under that lock. A node that used
// the data file of another may have been the last one using a data holder.
// A node that became a data holder itself is checked as well: the nodes that
// used its data file may have been deleted while it was being marked, and
// their check of this node found it locked.
func (node *Node) collectAfterDelete() {
	if node.DataHolderSince != nil {
		collectDataHolder(node.Id)
		return
	}
	if owner, external := dataOwner(node); owner != node.Id && !external {
		collectDataHolder(owner)
	}
}

// errNotExpired is returned by DeleteExpired for a node that no longer
// exists or is no longer expired.
var errNotExpired = errors.New("no longer expired")

// DeleteExpired is Delete for the node reaper, which read node before: if the
// node, loaded again under its lock, has no expiration or is not expired (its
// expiration was changed meanwhile), or is gone, nothing is done and an error
// wrapping errNotExpired is returned.
func (node *Node) DeleteExpired() (deleted bool, err error) {
	deleted, err = node.delete(true)
	if deleted {
		node.collectAfterDelete()
	}
	return
}

// delete deletes node, which the caller loaded before: under the node lock
// it is loaded again and node is set to that state, so that nothing here
// acts on, or saves, what another request changed meanwhile (a location
// recorded by the uploader, a delete that ran first). A node that is gone, or
// is a data holder already, is left alone: deleted is true without an error
// (for the reaper: errNotExpired).
func (node *Node) delete(expiredOnly bool) (deleted bool, err error) {
	// lock node
	err = locker.NodeLockMgr.LockNode(node.Id)
	if err != nil {
		return
	}
	defer locker.NodeLockMgr.UnlockNode(node.Id)

	cur, lerr := loadAny(node.Id)
	if lerr != nil {
		if !db.IsNotFound(lerr) {
			err = fmt.Errorf("(Node->Delete) node %s not deleted: cannot load it again under its lock: %s", node.Id, lerr.Error())
			return
		}
		if expiredOnly {
			err = fmt.Errorf("(Node->Delete) node %s is gone: %w", node.Id, errNotExpired)
			return
		}
		return true, nil
	}
	if cur.DataHolderSince != nil {
		if expiredOnly {
			err = fmt.Errorf("(Node->Delete) node %s is gone (kept as data holder): %w", node.Id, errNotExpired)
			return
		}
		return true, nil
	}
	if expiredOnly {
		// as NodeReaper.getQuery
		if cur.Expiration.IsZero() || !cur.Expiration.Before(time.Now()) {
			err = fmt.Errorf("(Node->Delete) node %s not deleted, its expiration is now %s: %w", node.Id, cur.Expiration.Format(time.RFC3339), errNotExpired)
			return
		}
	}
	*node = *cur

	// check to make sure this node isn't referenced by a vnode
	virtualNodes := Nodes{}
	if _, err = dbFind(db.M{"file.virtual_parts": node.Id}, &virtualNodes, "", nil); err != nil {
		return
	}
	if len(virtualNodes) != 0 {
		err = errors.New(e.NodeReferenced)
		return
	}

	dataFilePath := fmt.Sprintf("%s/%s.data", getPath(node.Id), node.Id)
	// Decided now, before anything changes: the cache dir is removed with the
	// node only if the node's data file links into it or it holds no data
	// file. A data file there that the node does not link to may be the data
	// of a copy node that an older takeover (without a pin) pointed at it.
	ownsCacheDir := cache.LinksInto(dataFilePath, node.Id) || !cache.HoldsData(node.Id)

	// The nodes whose file.path names the data file of this node (copy and
	// subset nodes).
	copiedNodes, err := node.dataReferences("Delete")
	if err != nil {
		return
	}
	newOwner, pinned, refs := "", false, len(copiedNodes)
	if len(copiedNodes) != 0 {
		if node.HasFile() && node.OwnsDataFile() {
			// the node stays as the holder of the data: nothing is moved or
			// downloaded, also if the data file was evicted from the cache
			if err = node.markDataHolder(len(copiedNodes)); err != nil {
				return false, err
			}
			return true, nil
		}
		// a node that does not own the data file other nodes name (a
		// file.path of its own: a copy of another node, or a keep_file
		// path): as before, the file found at its place is handed over
		if dataFileExists(dataFilePath) {
			if newOwner, pinned, refs, err = node.handOverDataFile("Delete", dataFilePath, copiedNodes); err != nil {
				return
			}
		}
	}
	return node.remove(refs, newOwner, pinned, ownsCacheDir)
}

// remove removes the node record, the node directory and, if ownsCacheDir,
// the cache directory of node; with [Cache] delete_remote the remote objects
// are queued for deletion first. refs, newOwner and pinned are the result of
// a hand-over of the data file (0, "", false without one). The caller holds
// the node lock.
func (node *Node) remove(refs int, newOwner string, pinned bool, ownsCacheDir bool) (deleted bool, err error) {
	// [Cache] delete_remote: the records of the remote deletes are written
	// before the node record goes; never fails the delete. The node archive
	// belongs to this id alone, also after a hand-over.
	if conf.DELETE_REMOTE {
		node.queueRemoteDeletes(refs, newOwner)
		node.queueArchiveDeletes()
	}

	err = dbDelete(db.M{"id": node.Id})
	if err != nil {
		logger.Debug(2, "(Node->Delete) we failed to delete %s from Mongo database: %s", node.Id, err.Error())
		if pinned {
			// the copy node owns the data file now; the node stays without
			// one, and FMOpen will not download into the pinned cache dir
			logger.Errorf("(Node->Delete) node %s kept after its data file was handed over to node %s; its cache directory stays pinned", node.Id, newOwner)
		}
		return
	}
	forgetNodeArchive(node.Id)
	err = node.Rmdir()
	if err != nil {
		logger.Debug(2, "(Node->Delete) we failed to delete %s from disk: %s", node.Id, err.Error())
		return
	}
	if conf.PATH_CACHE != "" && !pinned {
		if ownsCacheDir {
			// the data dir is gone; the cache dir would only be an orphan
			if rerr := cache.Remove(node.Id); rerr != nil {
				logger.Errorf("(Node->Delete) cannot remove cache directory of %s: %s", node.Id, rerr.Error())
			}
		} else {
			cache.Forget(node.Id)
			logger.Infof("(Node->Delete) leaving the cache directory of %s to the cleanup tool: it holds a data file the node did not link to", node.Id)
		}
	}
	deleted = true
	return
}

//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//
// ExpireNodeFiles -- remove files in DATA_PATH if present on >= conf.MIN_REPLICA_COUNT external Locations
func (n *Node) ExpireNodeFiles() (deleted bool, err error) {

	// lock node
	err = locker.NodeLockMgr.LockNode(n.Id)
	if err != nil {
		return
	}
	defer locker.NodeLockMgr.UnlockNode(n.Id)

	// leave if we are not set up to remove NodeFiles
	if conf.NODE_DATA_REMOVAL == false {
		deleted = false
		return
	}

LocationsLoop:
	for _, loc := range n.Locations {
		counter := 0 // we need at least N locations before we can erase data files on local disk
		// delete only if other locations exist
		locObj, ok := conf.LocationsMap[loc.ID]
		if !ok {
			logger.Errorf("(Reaper-->FileReaper) location %s is not defined in this server instance", loc.ID)
			continue LocationsLoop
		}
		//fmt.Printf("(Reaper-->FileReaper) locObj.Persistent =  %b  \n ", locObj.Persistent)
		if locObj.Persistent == true {
			logger.Debug(2, "(Reaper-->FileReaper) has remote Location (%s) removing from Data: %s", loc.ID, n.Id)
			counter++ // increment counter
		}
		if counter >= conf.MIN_REPLICA_COUNT {
			err = n.deleteFiles() // delete all data files for node in PATH_DATA NOTE: this is different from PATH_CACHE
			if err != nil {
				logger.Errorf("(Reaper-->FileReaper) files for node %s could not be deleted (Err: %s) ", n.Id, err.Error())
				continue
			}
			deleted = true
			return
		}
	}
	return
}

//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//	************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//
// LockAndLoad takes the node lock and then loads the node, so the returned
// node is the current state while the lock is held. On success the caller
// must release the lock with locker.NodeLockMgr.UnlockNode(id).
func LockAndLoad(id string) (n *Node, err error) {
	if err = locker.NodeLockMgr.LockNode(id); err != nil {
		return nil, err
	}
	if n, err = Load(id); err != nil {
		locker.NodeLockMgr.UnlockNode(id)
		return nil, err
	}
	return n, nil
}

// IndexTempPath creates an empty temporary file in the index directory of the
// node for building or receiving index name and returns its path. The name
// does not end in .idx, so it is never read as an index.
func (node *Node) IndexTempPath(name string) (string, error) {
	f, err := os.CreateTemp(node.IndexPath(), name+".*.tmp")
	if err != nil {
		return "", err
	}
	path := f.Name()
	f.Close()
	return path, nil
}

// InstallIndex records info as index name, saves the node and then renames
// tmpPath (a file in the index directory) to <name>.idx. If the save or the
// rename fails, tmpPath is removed, any existing <name>.idx is left as it was
// and the previous entry of the index is restored (and saved again after a
// failed rename). The caller holds the node lock.
func (node *Node) InstallIndex(name string, tmpPath string, info *IdxInfo) (err error) {
	prev, had := node.Indexes[name]
	restore := func() {
		os.Remove(tmpPath)
		if had {
			node.Indexes[name] = prev
		} else {
			delete(node.Indexes, name)
		}
	}
	node.SetIndexInfo(name, info)
	if err = node.Save(); err != nil {
		restore()
		return err
	}
	if err = os.Rename(tmpPath, node.IndexPath()+"/"+name+".idx"); err != nil {
		restore()
		if serr := node.Save(); serr != nil {
			err = fmt.Errorf("%s; restoring the index entry failed: %s", err.Error(), serr.Error())
		}
		return err
	}
	WakeNodeArchive(node.Id)
	return nil
}

// DeleteIndex removes index indextype and its file and saves the node. The
// caller holds the node lock and works on a node loaded under it (LockAndLoad).
func (node *Node) DeleteIndex(indextype string) (err error) {
	delete(node.Indexes, indextype)
	IndexFilePath := fmt.Sprintf("%s/%s.idx", node.IndexPath(), indextype)
	if err = os.Remove(IndexFilePath); err != nil {
		return
	}
	if err = node.Save(); err == nil {
		WakeNodeArchive(node.Id)
	}
	return
}

func (node *Node) SetIndexInfo(indextype string, idxinfo *IdxInfo) {
	node.Indexes[indextype] = idxinfo
}

// MaxExpirationYears is how far ahead SetExpiration may set the expiration;
// a time.Duration holds about 292 years.
const MaxExpirationYears = 290

func (node *Node) SetExpiration(expire string) (err error) {
	parts := ExpireRegex.FindStringSubmatch(expire)
	if len(parts) == 0 {
		return errors.New("expiration format is invalid")
	}
	expireNum, cerr := strconv.ParseInt(parts[1], 10, 64)
	if cerr != nil {
		return fmt.Errorf("expiration value %s is not a valid number", parts[1])
	}
	currTime := time.Now()

	var unit time.Duration
	switch parts[2] {
	case "M":
		unit = time.Minute
	case "H":
		unit = time.Hour
	case "D":
		unit = 24 * time.Hour
	}
	// compare in units so that the multiplication below cannot overflow
	maxAhead := currTime.AddDate(MaxExpirationYears, 0, 0).Sub(currTime)
	if expireNum > int64(maxAhead/unit) {
		return fmt.Errorf("expiration %s lies more than %d years ahead", expire, MaxExpirationYears)
	}

	node.Expiration = currTime.Add(time.Duration(expireNum) * unit)
	return
}

// MaxAttributesFileBytes is the largest attributes file SetAttributes reads;
// a MongoDB document cannot hold more (DocumentMaxByte).
const MaxAttributesFileBytes = 16 * 1024 * 1024

// readAttributesFile reads an uploaded attributes file whole; a file larger
// than MaxAttributesFileBytes is refused before it is read.
func readAttributesFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > MaxAttributesFileBytes {
		return nil, fmt.Errorf("attributes file is larger than the limit of %d bytes (16 MiB)", MaxAttributesFileBytes)
	}
	return ioutil.ReadFile(path)
}

func (node *Node) SetAttributes(attr file.FormFile) (err error) {
	defer attr.Remove()
	attributes, err := readAttributesFile(attr.Path)
	if err != nil {
		return
	}
	err = json.Unmarshal(attributes, &node.Attributes)
	if err != nil {
		return
	}
	return
}

func (node *Node) SetAttributesFromString(attributes string) (err error) {
	err = json.Unmarshal([]byte(attributes), &node.Attributes)
	if err != nil {
		return
	}
	return
}

func (node *Node) UpdateDataTags(types string) {
	tagslist := strings.Split(types, ",")
	for _, newtag := range tagslist {
		if contains(node.Tags, newtag) {
			continue
		}
		node.Tags = append(node.Tags, newtag)
	}
}

func (node *Node) UpdateLinkages(ltype string, ids string, operation string) {
	var link linkage
	link.Type = ltype
	idList := strings.Split(ids, ",")
	for _, id := range idList {
		link.Ids = append(link.Ids, id)
	}
	link.Operation = operation
	node.Linkages = append(node.Linkages, link)
}

// AddLocation _
func (node *Node) AddLocation(loc Location) (err error) {
	if node.Locations == nil {
		node.Locations = []Location{loc}
		return
	}

	for _, location := range node.Locations {
		if location.ID == loc.ID {
			err = fmt.Errorf("%s already exists", loc.ID)
			return
		}
	}

	node.Locations = append(node.Locations, loc)
	return
}

// GetLocations _
func (node *Node) GetLocations() (locations []Location) {

	locations = node.Locations
	if locations == nil {
		locations = []Location{}
	}

	return
}

// GetLocation _
func (node *Node) GetLocation(locID string) (myLocation Location, err error) {
	if node.Locations == nil {
		err = fmt.Errorf("location %s not found", locID)
		return
	}

	for _, location := range node.Locations {
		if location.ID == locID {
			myLocation = location
			return
		}

	}

	err = fmt.Errorf("location %s not found", locID)

	return
}

// DeleteLocation _
func (node *Node) DeleteLocation(locID string) (err error) {
	if node.Locations == nil {
		err = fmt.Errorf("location %s not found", locID)
		return
	}

	newLocations := []Location{}
	found := false
	for _, location := range node.Locations {
		if location.ID == locID {
			found = true
			continue
		}
		newLocations = append(newLocations, location)
	}

	if !found {
		err = fmt.Errorf("location %s not found", locID)
		return
	}
	node.Locations = newLocations
	return
}

// DeleteLocations _
func (node *Node) DeleteLocations() (err error) {
	node.Locations = []Location{}
	return
}

// GetRestore return true if node has been marked for restoring from external Location
func (node *Node) GetRestore() (stat bool) {

	stat = node.Restore

	return
}

// SetRestore set Restore value to true to mark node for restoring from external Location
func (node *Node) SetRestore() {
	node.Restore = true
	return
}

// UnsetRestore set Restore value to false, node restore has been requested e.g. via TSM client
func (node *Node) UnSetRestore() {

	node.Restore = false
	return
}
