package node

import (
	"errors"
	"fmt"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"io"
	"os"
	"strconv"
)

type partsFile []string

// MaxPartsCount is the largest part count of a new parts node and the largest
// part number that can be uploaded to a parts=unknown node. A node created
// with a larger count before this limit keeps accepting part numbers up to its
// own count.
const MaxPartsCount = 1000000

type PartsList struct {
	Count       int         `bson:"count" json:"count"`
	Length      int         `bson:"length" json:"length"`
	VarLen      bool        `bson:"varlen" json:"varlen"`
	Parts       []partsFile `bson:"parts" json:"parts"`
	Compression string      `bson:"compression" json:"compression"`
}

func (node *Node) initParts(partsCount string, compressionFormat string) (err error) {
	// Function should only be called with a postive integer or string 'unknown'
	count, cerr := strconv.Atoi(partsCount)
	if partsCount != "unknown" && cerr != nil {
		return cerr
	}
	if partsCount != "unknown" && (count < 1 || count > MaxPartsCount) {
		return fmt.Errorf("parts value must be between 1 and %d", MaxPartsCount)
	}
	if err = os.MkdirAll(fmt.Sprintf("%s/parts", node.Path()), 0700); err != nil {
		return err
	}

	varlen := false
	if partsCount == "unknown" {
		count = 0
		varlen = true
	}

	node.Type = "parts"
	node.Parts = &PartsList{
		Count:       count,
		Length:      0,
		VarLen:      varlen,
		Parts:       make([]partsFile, count),
		Compression: compressionFormat,
	}

	return
}

func (node *Node) addVirtualParts(ids []string) (err error) {
	nodes := Nodes{}
	if _, err := dbFind(db.M{"id": db.M{"$in": ids}}, &nodes, "", nil); err != nil {
		return err
	}
	if len(ids) != len(nodes) {
		return errors.New("unable to load all node ids.")
	}
	node.File.Virtual = true
	for _, n := range nodes {
		if n.DataHolderSince != nil {
			// deleted, kept only as the holder of data other nodes use
			return errors.New("unable to load all node ids.")
		}
		if n.HasFile() && !n.HasFileLock() {
			node.File.VirtualParts = append(node.File.VirtualParts, n.Id)
		} else {
			return fmt.Errorf("node %s: has no file or file is locked. All nodes in source must have available files.", n.Id)
		}
	}
	if reader, err := node.FileReader(); err == nil {
		defer reader.Close()
		hasher := file.NewHasher()
		n, err := io.Copy(hasher, reader)
		if err != nil {
			return err
		}
		hasher.SetChecksums(node.File.Checksum)
		node.File.Size = n
	} else {
		return err
	}
	return
}

func (node *Node) addPart(n int, file *file.FormFile) (err error) {
	if n < 0 || (node.Parts.VarLen && n >= MaxPartsCount && n >= node.Parts.Count) {
		return errors.New("part number out of range: " + strconv.Itoa(n+1))
	}
	if n >= node.Parts.Count && !node.Parts.VarLen {
		return errors.New("part number is greater than node length: " + strconv.Itoa(node.Parts.Length))
	}

	if n < node.Parts.Count && len(node.Parts.Parts[n]) > 0 {
		return errors.New(e.FileImut)
	}

	// create part
	part := partsFile{file.Name, file.Checksum["md5"], file.Checksum["sha256"]}

	// add part to node
	if node.Parts.VarLen == true && n >= node.Parts.Count {
		for i := node.Parts.Count; i < n; i = i + 1 {
			node.Parts.Parts = append(node.Parts.Parts, partsFile{})
			node.Parts.Count = node.Parts.Count + 1
		}
		node.Parts.Parts = append(node.Parts.Parts, part)
		node.Parts.Count = node.Parts.Count + 1
		node.Parts.Length = node.Parts.Length + 1
	} else {
		node.Parts.Parts[n] = part
		node.Parts.Length = node.Parts.Length + 1
	}

	// put part into data directory
	if err = os.Rename(file.Path, fmt.Sprintf("%s/parts/%d", node.Path(), n+1)); err != nil {
		return err
	}
	return
}

func (node *Node) closeParts(allowEmpty bool) (err error) {
	// Second param says we will allow empty parts in merging of those parts, true for variable length parts
	// This is an asynchronous action that will update node in DB when completed, or send error to node.File.Locked.Error
	node.File.Locked = locker.FileLockMgr.Add(node.Id)
	go SetFileFromParts(node.Id, node.Parts.Compression, node.Parts.Count, allowEmpty)
	return
}
