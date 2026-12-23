package node

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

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

var (
	// ErrUndeleteExists: a node with the id exists.
	ErrUndeleteExists = errors.New("a node with this id exists")
	// ErrUndeleteNoSource: no location to restore from is known.
	ErrUndeleteNoSource = errors.New("no pending delete of this node names a location with its archive; name the location (location=<id>)")
	// ErrUndeleteNoArchive: the location has no archive of the node.
	ErrUndeleteNoArchive = errors.New("the location has no archive of this node")
	// ErrUndeleteNoData: the data file of the node is not at a location.
	ErrUndeleteNoData = errors.New("the data file of this node is at no S3 location of this server")
	// ErrUndeleteBadArchive: the archive is not the archive of the node.
	ErrUndeleteBadArchive = errors.New("the archive does not hold the document of this node")
)

// undeleteSource returns the S3 location to restore node id from: location
// if it is named (it must be configured with type S3), otherwise the
// location of a pending delete of the node that lists its archive and still
// has the bucket and URL of the record.
func undeleteSource(id string, location string) (*conf.LocationConfig, error) {
	if location != "" {
		lc, ok := conf.LocationsMap[location]
		if !ok || lc == nil || lc.Type != "S3" {
			return nil, fmt.Errorf("%w: %q is not a configured S3 location", ErrUndeleteNoSource, location)
		}
		return lc, nil
	}
	recs, err := rdStore.forNode(id)
	if err != nil {
		return nil, fmt.Errorf("cannot read the pending deletes: %w", err)
	}
	for _, r := range recs {
		lc, ok := conf.LocationsMap[r.Location]
		if !ok || lc == nil || lc.Type != "S3" || !contains(r.objectNames(), archiveObjectName(id)) {
			continue
		}
		if bucket, url := s3Address(lc); r.Bucket == nil || r.URL == nil || bucket != *r.Bucket || url != *r.URL {
			continue
		}
		return lc, nil
	}
	return nil, ErrUndeleteNoSource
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

// ownsDataFile reports whether n has a data file of its own (not a copy or
// subset of another node's, not virtual, not empty).
func ownsDataFile(n *Node) bool {
	return n.File.Size > 0 && n.File.Path == "" && !n.File.Virtual && n.Type != "subset"
}

// undeleteDataAt returns the S3 location where the data file of n was
// found: one the node document names as stored, configured with type S3,
// that has an object <id>.data of the size of the file.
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
		if size, _, perr := s3ParseHead(out); perr != nil || size != n.File.Size {
			last = fmt.Errorf("location %s: the object %s has %d bytes, the node's file %d", l.ID, dataObject(n.Id), size, n.File.Size)
			continue
		}
		return l.ID, nil
	}
	if last != nil {
		return "", last
	}
	return "", ErrUndeleteNoData
}

// Undelete puts the deleted node id back from its archive at an S3 location
// (location, or "" for the location of its pending delete) and drops the
// pending deletes of its objects. Nothing is stored unless the archive holds
// the node's document and, for a node with a data file of its own, that file
// is at a location. Local files that exist are kept.
func Undelete(id string, location string) (n *Node, err error) {
	if !util.IsUUID(id) {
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
	lc, err := undeleteSource(id, location)
	if err != nil {
		return nil, err
	}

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
	dataAt := ""
	if ownsDataFile(n) {
		if dataAt, err = undeleteDataAt(n); err != nil {
			return nil, err
		}
	}

	// the node directory: the document, then the other files of the archive
	dir := getPath(id)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	sidecar := filepath.Join(dir, id+".bson")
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
	if _, _, err = unpackNodeArchive(id, archive, nil); err != nil {
		return nil, fmt.Errorf("unpacking the archive: %w", err)
	}
	// the record, from the document (legacy documents are upgraded)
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
	markArchiveDirty(id)
	if dataAt != "" {
		logger.Infof("(Undelete) node %s is back from its archive at %s; its data file is at %s", id, lc.ID, dataAt)
	} else {
		logger.Infof("(Undelete) node %s is back from its archive at %s", id, lc.ID)
	}
	return loadAny(id)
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
		case errors.Is(err, ErrUndeleteExists), errors.Is(err, ErrUndeleteNoData):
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
