package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

// ownDataPath returns the path of the data file in the node's own data dir.
// The Set*File* functions write the data file there, never to FilePath(): a
// node without a file may still carry the file.path of the node it was copied
// from (a copy of a node without a file), and that file belongs to that node
// and its copies. They clear file.path once the node's own file is written.
func (node *Node) ownDataPath() string {
	return getPath(node.Id) + "/" + node.Id + ".data"
}

func (node *Node) SetFile(file file.FormFile) (err error) {
	fileStat, err := os.Stat(file.Path)
	if err != nil {
		return
	}

	err = os.Rename(file.Path, node.ownDataPath())
	if err != nil {
		return
	}
	node.File.Path = ""
	node.File.Name = file.Name
	node.File.Size = fileStat.Size()
	node.File.Checksum = file.Checksum
	node.File.CreatedOn = fileStat.ModTime()

	//fill size index info
	totalunits := node.File.Size / conf.CHUNK_SIZE
	m := node.File.Size % conf.CHUNK_SIZE
	if m != 0 {
		totalunits += 1
	}
	node.Indexes["size"] = &IdxInfo{
		Type:        "size",
		TotalUnits:  totalunits,
		AvgUnitSize: conf.CHUNK_SIZE,
		Format:      "dynamic",
		CreatedOn:   time.Now(),
	}

	// Queue for auto-upload if enabled; the caller saves the node with the
	// mark of the recovery sweep
	if conf.AUTO_UPLOAD && conf.DEFAULT_LOCATION != "" {
		node.markUploadPending()
		QueueUpload(node.Id)
	}

	return
}

func (node *Node) SetFileFromSubset(subsetIndices file.FormFile) (err error) {
	// load parent node
	var n *Node
	n, err = Load(node.Subset.Parent.Id)
	if err != nil {
		return err
	}

	if _, indexExists := n.Indexes[node.Subset.Parent.IndexName]; !indexExists {
		return errors.New("Index '" + node.Subset.Parent.IndexName + "' does not exist for parent node.")
	}

	parentIndexFile := n.IndexPath() + "/" + node.Subset.Parent.IndexName + ".idx"
	if _, statErr := os.Stat(parentIndexFile); statErr != nil {
		return errors.New("Could not stat index file for parent node where parent node = '" + node.Subset.Parent.Id + "' and index = '" + node.Subset.Parent.IndexName + "'.")
	}

	// we default to "array" index format for backwards compatibility
	indexFormat := "array"
	if n.Indexes[node.Subset.Parent.IndexName].Format == "array" || n.Indexes[node.Subset.Parent.IndexName].Format == "matrix" {
		indexFormat = n.Indexes[node.Subset.Parent.IndexName].Format
	}

	if fi, statErr := os.Stat(subsetIndices.Path); statErr != nil {
		return errors.New("Could not stat uploaded subset_indices file.")
	} else {
		if fi.Size() == 0 {
			return errors.New("Uploaded subset_indices file is size zero.  This is prohibited.")
		}
	}

	f, _ := os.Open(subsetIndices.Path)
	defer f.Close()
	idxer := index.NewSubsetIndexer(f)
	coIndexPath := node.Path() + "/" + node.Id + ".subset.idx"
	oIndexPath := node.Path() + "/idx/" + node.Subset.Parent.IndexName + ".idx"

	coCount, oCount, oSize, err := index.CreateSubsetNodeIndexes(&idxer, coIndexPath, oIndexPath, parentIndexFile, indexFormat, n.Indexes[node.Subset.Parent.IndexName].TotalUnits)
	if err != nil {
		return
	}
	if coCount == 0 || oCount == 0 {
		return errors.New("Uploaded subset_indices file lists no records.")
	}

	// this info refers to the compressed index for the subset node's data file
	node.Subset.Index.Path = coIndexPath
	node.Subset.Index.TotalUnits = coCount
	node.Subset.Index.AvgUnitSize = oSize / coCount
	node.Subset.Index.Format = "array"
	node.File.Size = oSize
	node.File.CreatedOn = time.Now()

	// this info is for the subset index that's been created in the index folder
	node.Indexes[node.Subset.Parent.IndexName] = &IdxInfo{
		Type:        "subset",
		TotalUnits:  oCount,
		AvgUnitSize: oSize / oCount,
		Format:      indexFormat,
		CreatedOn:   time.Now(),
	}

	// fill size index info
	totalunits := node.File.Size / conf.CHUNK_SIZE
	m := node.File.Size % conf.CHUNK_SIZE
	if m != 0 {
		totalunits += 1
	}
	node.Indexes["size"] = &IdxInfo{
		Type:        "size",
		TotalUnits:  totalunits,
		AvgUnitSize: conf.CHUNK_SIZE,
		Format:      "dynamic",
		CreatedOn:   time.Now(),
	}

	return
}

// SetFileFromPath imports the file at path, which must lie inside one of the
// local_paths directories (see openLocalImportAt). The file is opened once
// and hashed (and for copy_file copied) from that descriptor. copy_file
// copies it into a temporary file under PATH_DATA/temp and renames that to
// the node's data file; move_file renames the opened file itself to the data
// file (see moveLocalImport); keep_file leaves it in place and stores its
// resolved path, which FileReader opens the same way on every read.
// File.Name is the base name of the requested path.
func (node *Node) SetFileFromPath(path string, action string) (err error) {
	finish, err := node.importFromPath(path, action)
	if finish != nil {
		finish(false)
	}
	return
}

// errMovedFileKept is wrapped into the error of a request whose move_file
// import could not be moved back to its path after a later step failed: the
// file was left in the node directory (see moveBackLocalImport).
var errMovedFileKept = errors.New("the moved file could not be moved back to its path and was kept in the node directory")

// importFromPath is SetFileFromPath. For move_file it returns finish, which
// the caller must call once: finish(true) moves the data file back to its
// original path (see moveBackLocalImport), finish(false) keeps it in the
// node; both release the source directory. finish is nil for the other
// actions and on error.
func (node *Node) importFromPath(path string, action string) (finish func(moveBack bool) error, err error) {
	if action != "copy_file" && action != "move_file" && action != "keep_file" {
		err = errors.New("setting file from path requires action field equal to copy_file, move_file or keep_file")
		return
	}

	li, err := openLocalImportAt(path, conf.PATH_LOCAL)
	if err != nil {
		return
	}
	defer func() {
		if err == nil && action == "move_file" {
			// the source directory stays open for a move back
			dataPath := node.ownDataPath()
			finish = func(moveBack bool) error {
				defer li.Close()
				if !moveBack {
					return nil
				}
				return moveBackLocalImport(li, dataPath)
			}
			return
		}
		li.Close()
	}()

	if action == "keep_file" {
		if err = node.checkKeepFile(path, li.resolved); err != nil {
			return
		}
	}
	if action == "move_file" {
		// the file is renamed into PATH_DATA/temp and from there into the
		// node's dir, which only works on the device of both
		for _, dir := range []string{filepath.Join(conf.PATH_DATA, "temp"), node.Path()} {
			if err = li.sameDevice(dir); err != nil {
				return
			}
		}
	}

	fileStat, err := li.f.Stat()
	if err != nil {
		return
	}

	// Set writer
	var dst io.Writer
	hasher := file.NewHasher()

	var tmpFile *os.File
	if action == "copy_file" {
		tmpFile, err = os.CreateTemp(filepath.Join(conf.PATH_DATA, "temp"), "import-")
		if err != nil {
			return
		}
		defer func() {
			tmpFile.Close()
			if err != nil {
				os.Remove(tmpFile.Name())
			}
		}()
		dst = io.MultiWriter(tmpFile, hasher)
	} else {
		dst = hasher
	}

	if _, err = io.Copy(dst, li.f); err != nil {
		return
	}
	if tmpFile != nil {
		if err = tmpFile.Close(); err != nil {
			return
		}
	}

	if action == "copy_file" {
		err = os.Rename(tmpFile.Name(), node.ownDataPath())
		if err != nil {
			return
		}
		node.File.Path = ""
	} else if action == "move_file" {
		err = moveLocalImport(li, node.ownDataPath())
		if err != nil {
			return
		}
		node.File.Path = ""
	} else {
		node.File.Path = li.resolved
	}

	node.File.Name = filepath.Base(filepath.Clean(path))
	node.File.Size = fileStat.Size()
	node.File.CreatedOn = fileStat.ModTime()
	hasher.SetChecksums(node.File.Checksum)

	//fill size index info
	totalunits := node.File.Size / conf.CHUNK_SIZE
	m := node.File.Size % conf.CHUNK_SIZE
	if m != 0 {
		totalunits += 1
	}
	node.Indexes["size"] = &IdxInfo{
		Type:        "size",
		TotalUnits:  totalunits,
		AvgUnitSize: conf.CHUNK_SIZE,
		Format:      "dynamic",
		CreatedOn:   time.Now(),
	}

	// Queue for auto-upload if enabled; the caller saves the node with the
	// mark of the recovery sweep
	if conf.AUTO_UPLOAD && conf.DEFAULT_LOCATION != "" {
		node.markUploadPending()
		QueueUpload(node.Id)
	}

	return
}

// this runs asynchronously and uses FileLockMgr
func SetFileFromParts(id string, compress string, numParts int, allowEmpty bool) {
	// use function closure to get current value of err at return time
	var err error
	defer func() {
		locker.FileLockMgr.Error(id, err)
	}()

	outf := fmt.Sprintf("%s/%s.data", getPath(id), id) // never file.path, see ownDataPath

	var outh *os.File
	outh, err = os.OpenFile(outf, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return
	}
	defer outh.Close()

	pReader, pWriter := io.Pipe()
	defer pReader.Close()

	// buffered: the send of the goroutine below never waits, also when this
	// function returned early (decompressor setup failed) without reading it
	cError := make(chan error, 1)
	cKill := make(chan bool)

	// goroutine to add file readers to pipe while reading pipe
	// allows us to only open one file at a time but stream the data as if it was one reader
	go func() {
		var ferr error
		killed := false
		for i := 1; i <= numParts; i++ {
			select {
			case <-cKill:
				killed = true
				break
			default:
			}
			filename := fmt.Sprintf("%s/parts/%d", getPath(id), i)
			// skip this portion unless either
			// 1. file exists, or
			// 2. file does not exist and allowEmpty == false
			if _, errf := os.Stat(filename); errf == nil || (errf != nil && allowEmpty == false) {
				var part *os.File
				part, ferr = os.Open(filename)
				if ferr != nil {
					break
				}
				_, ferr = io.Copy(pWriter, part)
				part.Close()
				if ferr != nil {
					break
				}
			}
		}
		pWriter.Close()
		select {
		case <-cKill:
			killed = true
		default:
		}
		if killed {
			return
		}
		cError <- ferr
	}()

	hasher := file.NewHasher()
	dst := io.MultiWriter(outh, hasher)

	// write from pipe to outfile / md5
	// handle optional compression
	var ucReader io.Reader
	ucReader, err = archive.UncompressReader(compress, pReader)
	if err != nil {
		close(cKill)
		os.Remove(outf)
		return
	}
	_, cerr := io.Copy(dst, ucReader)
	// nothing reads the pipe after the copy: a write of the feeding goroutine
	// that is pending or follows (copy or decompression failed, data after the
	// end of the compressed stream) fails instead of waiting forever
	pReader.CloseWithError(cerr)

	// get any errors from channel / finish copy
	err = <-cError
	if err != nil {
		os.Remove(outf)
		return
	}
	if cerr != nil {
		os.Remove(outf)
		err = cerr
		return
	}

	// get file info and update node
	var fileStat os.FileInfo
	fileStat, err = outh.Stat()
	if err != nil {
		return
	}

	// lock node while updating
	err = locker.NodeLockMgr.LockNode(id)
	if err != nil {
		return
	}
	defer locker.NodeLockMgr.UnlockNode(id)

	var node *Node
	node, err = Load(id)
	if err != nil {
		return
	}

	if node.File.Name == "" {
		node.File.Name = node.Id
	}
	// outf is the node's own data file (see ownDataPath)
	node.File.Path = ""
	node.File.Size = fileStat.Size()
	hasher.SetChecksums(node.File.Checksum)
	node.File.CreatedOn = fileStat.ModTime()

	//fill size index info
	totalunits := node.File.Size / conf.CHUNK_SIZE
	m := node.File.Size % conf.CHUNK_SIZE
	if m != 0 {
		totalunits += 1
	}
	node.Indexes["size"] = &IdxInfo{
		Type:        "size",
		TotalUnits:  totalunits,
		AvgUnitSize: conf.CHUNK_SIZE,
		Format:      "dynamic",
		CreatedOn:   time.Now(),
	}

	err = os.RemoveAll(node.Path() + "/parts/")
	if err != nil {
		return
	}
	// saved with the node, queued below
	if conf.AUTO_UPLOAD && conf.DEFAULT_LOCATION != "" {
		node.markUploadPending()
	}
	err = node.Save()
	if err != nil {
		return
	}
	locker.FileLockMgr.Remove(id)

	// Queue for auto-upload if enabled
	if conf.AUTO_UPLOAD && conf.DEFAULT_LOCATION != "" {
		QueueUpload(id)
	}

	return
}

func (node *Node) Rmdir() (err error) {
	return os.RemoveAll(node.Path())
}

// rmdirKeepData removes everything in the node directory except the node's
// data file, which is kept with the directory.
func (node *Node) rmdirKeepData() {
	entries, _ := os.ReadDir(node.Path())
	for _, entry := range entries {
		if entry.Name() != node.Id+".data" {
			os.RemoveAll(filepath.Join(node.Path(), entry.Name()))
		}
	}
}

func (node *Node) Mkdir() (err error) {
	err = os.MkdirAll(node.Path(), 0700)
	if err != nil {
		return
	}
	err = os.MkdirAll(node.IndexPath(), 0700)
	if err != nil {
		return
	}
	return
}
