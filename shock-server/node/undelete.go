package node

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/go-chi/chi/v5"
)

// Undelete puts a deleted node back from the objects it left at an S3
// location: the node archive <id>.node.zip (node document, subset
// definition, index files) and the data file <id>.data, which stays at the
// location and is fetched on the first read like that of any node whose
// local copy was released. It is the undo of a node delete while the objects
// are still there: during [Cache] delete_remote_delay, at a location with
// KeepOnNodeDelete, or without delete_remote.
//
// What comes back is the node as of its last archive upload. A node that
// never had an archive cannot be undeleted. A node deleted while other
// nodes used its data file was kept as a data holder and still exists.
//
// The archive decides what the node is (ACLs, where its data is), so it is
// taken only if it is the one last uploaded before the delete: its size and
// sha256 are in the pending delete (remoteDelete.ArchiveSha256). Without a
// pending delete with a checksum the bucket alone is trusted, and only for a
// node that has a data file of its own or none (ErrUndeleteUntrusted).

var (
	// ErrUndeleteExists: a node with the id exists.
	ErrUndeleteExists = errors.New("a node with this id exists")
	// ErrUndeleteNoSource: no location to restore from is known.
	ErrUndeleteNoSource = errors.New("no pending delete of this node names a location with its archive; name the location (location=<id>)")
	// ErrUndeleteNoArchive: the location has no archive of the node.
	ErrUndeleteNoArchive = errors.New("the location has no archive of this node")
	// ErrUndeleteNoData: the data file of the node is not at a location.
	ErrUndeleteNoData = errors.New("the data file of this node is at no S3 location of this server")
	// ErrUndeleteUntrusted: the archive cannot be checked and its node uses
	// data that is not its own.
	ErrUndeleteUntrusted = errors.New("no checksum of this node's archive is recorded (no pending delete with one), and its document uses the data of other nodes or a local path: not restored from the bucket alone")
	// ErrUndeleteLocalDocument: the node directory has a document already.
	ErrUndeleteLocalDocument = errors.New("the data directory holds a document of this node (left by a delete that did not finish, or by a restore); it is not replaced from the archive")
	// ErrUndeleteBadArchive: the archive is not the archive of the node.
	ErrUndeleteBadArchive = errors.New("the archive does not hold the document of this node")
)

// canonicalID is a node id as this server creates it. Other spellings of a
// UUID would make a node (and a node directory) of that spelling.
var canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// undeleteSource returns the S3 location to restore node id from, and the
// pending delete of the node there if it lists the node's archive and the
// location still has the bucket and URL of the record (nil if there is no
// such record). With location named it is that location, which must be
// configured with type S3; otherwise it is the location of such a record.
func undeleteSource(id string, location string) (*conf.LocationConfig, *remoteDelete, error) {
	recs, err := rdStore.forNode(id)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the pending deletes: %w", err)
	}
	usable := func(r remoteDelete) *conf.LocationConfig {
		lc, ok := conf.LocationsMap[r.Location]
		if !ok || lc == nil || lc.Type != "S3" || !contains(r.objectNames(), archiveObjectName(id)) {
			return nil
		}
		if bucket, url := s3Address(lc); r.Bucket == nil || r.URL == nil || bucket != *r.Bucket || url != *r.URL {
			return nil
		}
		return lc
	}
	if location != "" {
		lc, ok := conf.LocationsMap[location]
		if !ok || lc == nil || lc.Type != "S3" {
			return nil, nil, fmt.Errorf("%w: %q is not a configured S3 location", ErrUndeleteNoSource, location)
		}
		for i := range recs {
			if recs[i].Location == location && usable(recs[i]) != nil {
				return lc, &recs[i], nil
			}
		}
		return lc, nil, nil
	}
	for i := range recs {
		if lc := usable(recs[i]); lc != nil {
			return lc, &recs[i], nil
		}
	}
	return nil, nil, ErrUndeleteNoSource
}

// archiveDocument returns the entry <id>.bson of the node archive at path.
func archiveDocument(id string, path string) ([]byte, error) {
	zr, err := zip.OpenReader(path)
	if errors.Is(err, zip.ErrInsecurePath) && zr != nil {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUndeleteBadArchive, err.Error())
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != id+".bson" || !f.Mode().IsRegular() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrUndeleteBadArchive, err.Error())
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, int64(DocumentMaxByte)+1))
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrUndeleteBadArchive, err.Error())
		}
		if len(b) > DocumentMaxByte {
			return nil, fmt.Errorf("%w: the document has more than %d bytes", ErrUndeleteBadArchive, DocumentMaxByte)
		}
		return b, nil
	}
	return nil, fmt.Errorf("%w: no entry %s.bson", ErrUndeleteBadArchive, id)
}

// undeleteDataAt returns the S3 location where the data file of n was
// found: one the node document names as stored, configured with type S3,
// that has an object <id>.data of the size of the file and, if the document
// has the ETag of the object, with that ETag.
func undeleteDataAt(n *Node) (string, error) {
	var last error
	for _, l := range n.Locations {
		lc, ok := conf.LocationsMap[l.ID]
		if !l.Stored || !ok || lc == nil || lc.Type != "S3" {
			continue
		}
		out, found, err := s3Head(n.Id, lc)
		if err != nil {
			last = fmt.Errorf("location %s: %w", l.ID, err)
			continue
		}
		if !found {
			continue
		}
		size, etag, perr := s3ParseHead(out)
		if perr != nil || size != n.File.Size {
			last = fmt.Errorf("%w: at %s the object %s has %d bytes, the node's file %d", ErrUndeleteNoData, l.ID, dataObject(n.Id), size, n.File.Size)
			continue
		}
		if l.ETag != "" && etag != "" && etag != l.ETag {
			last = fmt.Errorf("%w: at %s the object %s has the ETag %s, the node's file had %s", ErrUndeleteNoData, l.ID, dataObject(n.Id), etag, l.ETag)
			continue
		}
		return l.ID, nil
	}
	if last != nil {
		return "", last
	}
	return "", ErrUndeleteNoData
}

// undeleteDataCheck checks that the data of the node n read from an archive
// can be served: its own data file is at an S3 location (the result), or
// the node whose data file it uses exists, or its virtual parts exist. An
// archive that was not checked against a recorded checksum (trusted false)
// may only be that of a node with a data file of its own or none: a
// document from the bucket alone must not point this server at the data of
// other nodes or at a local path.
//
// For a node that uses the data file of another node, that node's lock is
// taken and held until unlock is called (never nil): its Delete must see
// the restored node as a user of the file, or wait.
func undeleteDataCheck(n *Node, trusted bool) (dataAt string, unlock func(), err error) {
	unlock = func() {}
	if n.DataHolderSince != nil {
		return "", unlock, fmt.Errorf("%w: it is the archive of a data holder, not of a node", ErrUndeleteBadArchive)
	}
	virtual := n.File.Virtual || len(n.File.VirtualParts) > 0
	if n.OwnsDataFile() && !virtual {
		if !n.HasFile() {
			return "", unlock, nil
		}
		dataAt, err = undeleteDataAt(n)
		return dataAt, unlock, err
	}
	if !trusted {
		return "", unlock, ErrUndeleteUntrusted
	}
	for _, part := range n.File.VirtualParts {
		if _, err = loadAny(part); err != nil {
			return "", unlock, fmt.Errorf("%w: its virtual part %s: %s", ErrUndeleteNoData, part, err.Error())
		}
	}
	if owner, external := dataOwner(n); !external && owner != n.Id {
		if !tryLockUntil(owner, time.Now().Add(copySourceLockWait)) {
			return "", unlock, fmt.Errorf("%w: node %s, whose data file it uses, is locked by another request; retry later", ErrUndeleteNoData, owner)
		}
		unlock = func() { locker.NodeLockMgr.UnlockNode(owner) }
		if _, err = loadAny(owner); err != nil {
			return "", unlock, fmt.Errorf("%w: it uses the data file of node %s: %s (undelete that node first)", ErrUndeleteNoData, owner, err.Error())
		}
	}
	return "", unlock, nil
}

// Undelete puts the deleted node id back from its archive at an S3 location
// (location, or "" for the location of its pending delete) and drops the
// pending deletes of its objects. Nothing is stored unless the archive is
// the one recorded with the pending delete (if a checksum is recorded),
// holds the node's document, and the node's data can be served
// (undeleteDataCheck). A node directory that holds a document already is
// left alone. A failed call leaves no node document in the node directory;
// index files it unpacked into a directory that existed stay.
func Undelete(id string, location string) (n *Node, err error) {
	if !canonicalID.MatchString(id) {
		return nil, fmt.Errorf("%w: %q is not a node id", ErrUndeleteBadArchive, id)
	}
	if err = locker.NodeLockMgr.LockNode(id); err != nil {
		return nil, fmt.Errorf("node lock: %w", err)
	}
	defer locker.NodeLockMgr.UnlockNode(id)

	if _, err = loadAny(id); err == nil {
		return nil, ErrUndeleteExists
	} else if !db.IsNotFound(err) {
		return nil, fmt.Errorf("cannot look up the node: %w", err)
	}
	lc, rec, err := undeleteSource(id, location)
	if err != nil {
		return nil, err
	}
	trusted := rec != nil && rec.ArchiveSha256 != ""

	tempDir := filepath.Join(conf.PATH_DATA, "temp")
	if err = os.MkdirAll(tempDir, 0700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(tempDir, "node-undelete-*.zip")
	if err != nil {
		return nil, err
	}
	archive := f.Name()
	f.Close()
	defer os.Remove(archive)
	if _, err = s3DownloadArchive(archiveObjectName(id), archive, lc, archiveScriptTimeout); err != nil {
		if msg := err.Error(); strings.Contains(msg, "(404)") || strings.Contains(msg, "NoSuchKey") {
			return nil, fmt.Errorf("%w (%s)", ErrUndeleteNoArchive, lc.ID)
		}
		return nil, fmt.Errorf("download of the archive from %s: %w", lc.ID, err)
	}
	if trusted {
		if err = checkArchiveFile(archive, rec.ArchiveSize, rec.ArchiveSha256); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrUndeleteBadArchive, err.Error())
		}
	}
	doc, err := archiveDocument(id, archive)
	if err != nil {
		return nil, err
	}
	n, _, err = DecodeSidecar(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUndeleteBadArchive, err.Error())
	}
	if n.Id != id {
		return nil, fmt.Errorf("%w: it holds the document of node %q", ErrUndeleteBadArchive, n.Id)
	}
	dataAt, unlockOwner, err := undeleteDataCheck(n, trusted)
	defer unlockOwner()
	if err != nil {
		return nil, err
	}

	// the node directory: the other files of the archive, then the
	// document, then the record. What this call wrote is removed if it fails.
	dir := getPath(id)
	_, statErr := os.Lstat(dir)
	created := errors.Is(statErr, fs.ErrNotExist)
	sidecar := filepath.Join(dir, id+".bson")
	if _, serr := os.Lstat(sidecar); serr == nil {
		return nil, ErrUndeleteLocalDocument
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return nil, serr
	}
	wrote := false
	defer func() {
		if err == nil {
			return
		}
		if wrote {
			os.Remove(sidecar)
		}
		if created {
			os.RemoveAll(dir)
		}
	}()
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if _, _, err = unpackNodeArchive(id, archive, nil); err != nil {
		return nil, fmt.Errorf("unpacking the archive: %w", err)
	}
	tmp, err := os.CreateTemp(dir, id+".bson.tmp*")
	if err != nil {
		return nil, err
	}
	_, err = tmp.Write(doc)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), sidecar)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	wrote = true
	// the record, from the document (legacy documents are upgraded); this
	// also marks the node for an archive upload
	if _, err = ReloadNode(dir); err != nil {
		return nil, fmt.Errorf("storing the node: %w", err)
	}

	// the node exists again: its objects are not deleted any more. A record
	// that cannot be removed is dropped by the worker when it is due.
	if recs, rerr := rdStore.forNode(id); rerr != nil {
		logger.Errorf("(Undelete) cannot read the pending deletes of %s, the worker drops them when they are due: %s", id, rerr.Error())
	} else {
		for _, r := range recs {
			if rerr = rdStore.remove(id, r.Location); rerr != nil {
				logger.Errorf("(Undelete) cannot remove the pending delete of %s at %s, the worker drops it when it is due: %s", id, r.Location, rerr.Error())
			}
		}
	}
	if dataAt != "" {
		logger.Infof("(Undelete) node %s is back from its archive at %s; its data file is at %s", id, lc.ID, dataAt)
	} else {
		logger.Infof("(Undelete) node %s is back from its archive at %s", id, lc.ID)
	}
	// as stored (ReloadNode may have upgraded the document)
	if stored, lerr := loadAny(id); lerr == nil {
		n = stored
	}
	return n, nil
}

// UndeleteRequest is POST /node/{nid}/undelete[?location=<id>]: admins only.
func UndeleteRequest(w http.ResponseWriter, r *http.Request) {
	nid := chi.URLParam(r, "nid")
	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}
	if conf.USE_AUTH && (u == nil || !u.Admin) {
		if u == nil {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		} else {
			responder.RespondWithError(w, r, http.StatusForbidden, "only an admin may undelete a node")
		}
		return
	}
	if r.Method != http.MethodPost {
		responder.RespondWithError(w, r, http.StatusMethodNotAllowed, "undelete is a POST request")
		return
	}
	n, err := Undelete(nid, r.URL.Query().Get("location"))
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrUndeleteExists), errors.Is(err, ErrUndeleteNoData), errors.Is(err, ErrUndeleteUntrusted), errors.Is(err, ErrUndeleteLocalDocument):
			status = http.StatusConflict
		case errors.Is(err, ErrUndeleteNoSource), errors.Is(err, ErrUndeleteNoArchive):
			status = http.StatusNotFound
		case errors.Is(err, ErrUndeleteBadArchive):
			status = http.StatusBadRequest
		}
		logger.Error("err@node_Undelete: id=" + util.Truncate(nid, 100) + ": " + err.Error())
		responder.RespondWithError(w, r, status, err.Error())
		return
	}
	responder.RespondWithData(w, r, n)
}
