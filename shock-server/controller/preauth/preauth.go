// Package preauth implements /preauth resource
package preauth

import (
	"errors"
	"github.com/MG-RAST/Shock/shock-server/auth/apikey"
	"github.com/MG-RAST/Shock/shock-server/auth/service"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/filter"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
	"io"
	"net/http"
	"strconv"
)

// preAuthNotFound is the error for unknown, already used and concurrently
// claimed preauth ids.
const preAuthNotFound = "preauth not found"

func PreAuthRequest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if p, err := preauth.Load(id); err != nil {
		if db.IsNotFound(err) {
			logger.Error("err:@preAuth load: " + preAuthNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, preAuthNotFound)
			return
		}
		err_msg := "err:@preAuth load: " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
	} else {
		if p.Expired() {
			// an expired preauth can never be used again: remove it like a consumed one
			if err := preauth.Delete(id); err != nil {
				logger.Error("err:@preAuth delete expired " + id + ": " + err.Error())
			}
			logger.Error("err:@preAuth: " + id + " expired: " + preAuthNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, preAuthNotFound)
			return
		}
		if p.ServiceKey != "" && !service.InForce(p.ServiceKey) {
			fetchUnauthorized(w, r, id+" was made with a service key that was removed")
			return
		}
		if p.APIKey != "" {
			if ok, err := apikey.Valid(p.APIKey); err != nil {
				fetchError(w, r, http.StatusInternalServerError, "(apikey.Valid) "+err.Error())
				return
			} else if !ok {
				fetchUnauthorized(w, r, id+" was made with an API key that was revoked or has expired")
				return
			}
		}
		switch p.Type {
		case "download":
			// the preauth is consumed by streamDownload once streaming starts
			streamDownload(w, r, id, p.Creator, p.APIKey != "", p.Nodes, p.Options)
		default:
			responder.RespondWithError(w, r, http.StatusNotFound, "Preauthorization type not supported: "+p.Type)
		}
	}
	return
}

// fetchError reports a download that cannot be delivered; the preauth is not
// consumed.
func fetchError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	err_msg := "err:@preAuth: " + msg
	logger.Error(err_msg)
	responder.RespondWithError(w, r, status, err_msg)
}

// fetchUnauthorized refuses a download with a generic message; the detail
// (creator, node) is only logged. The preauth is not consumed.
func fetchUnauthorized(w http.ResponseWriter, r *http.Request, detail string) {
	logger.Error("err:@preAuth: " + detail + ": " + e.UnAuth)
	responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
}

// loadCreator returns the user a preauth was created by, or nil for a record
// written before creators were stored. On failure it responds and returns
// ok=false; the preauth is not consumed.
func loadCreator(w http.ResponseWriter, r *http.Request, creator string) (u *user.User, ok bool) {
	switch creator {
	case "":
		return nil, true
	case "public":
		return &user.User{Uuid: "public"}, true
	}
	u, err := user.FindByUuid(creator)
	if err != nil {
		if db.IsNotFound(err) {
			fetchUnauthorized(w, r, "creator "+creator)
		} else {
			fetchError(w, r, http.StatusInternalServerError, "(user.FindByUuid) creator "+creator+": "+err.Error())
		}
		return nil, false
	}
	if conf.AUTH_ACCOUNT_LINKS {
		if err := u.ResolveLinks(); err != nil {
			fetchError(w, r, http.StatusInternalServerError, "(user.ResolveLinks) creator "+creator+": "+err.Error())
			return nil, false
		}
	}
	return u, true
}

// creatorCanRead reports, after responding if not, whether the creator of a
// preauth may still read node n (and every source of a virtual node). A
// record without creator (u == nil) is only served for non-virtual nodes.
func creatorCanRead(w http.ResponseWriter, r *http.Request, u *user.User, n *node.Node) bool {
	if u == nil {
		if n.File.Virtual {
			fetchUnauthorized(w, r, "node "+n.Id)
			return false
		}
		return true
	}
	if !n.CanRead(u) {
		fetchUnauthorized(w, r, "node "+n.Id)
		return false
	}
	if n.File.Virtual {
		if err := node.CheckSourcesReadable(u, n.File.VirtualParts); err != nil {
			if errors.Is(err, node.ErrSourceUnauthorized) {
				fetchUnauthorized(w, r, "node "+n.Id)
			} else {
				fetchError(w, r, http.StatusInternalServerError, "(node.CheckSourcesReadable) node "+n.Id+": "+err.Error())
			}
			return false
		}
	}
	return true
}

// claimPreAuth deletes the preauth right before streaming. It returns false,
// after responding, when the preauth could not be claimed (another request
// used it first, or a db error).
func claimPreAuth(w http.ResponseWriter, r *http.Request, pid string) bool {
	claimed, err := preauth.Claim(pid)
	if err != nil {
		err_msg := "err:@preAuth claim: " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		return false
	}
	if !claimed {
		logger.Error("err:@preAuth claim: " + preAuthNotFound)
		responder.RespondWithError(w, r, http.StatusNotFound, preAuthNotFound)
		return false
	}
	return true
}

// handle download and its options
// Everything that can fail is checked before the preauth is claimed, so a
// failed fetch leaves the preauth usable.
func streamDownload(w http.ResponseWriter, r *http.Request, pid string, creator string, withAPIKey bool, nodes []string, options map[string]string) {
	// get defaults
	filename := pid
	var filterFunc filter.FilterFunc = nil
	var compressionFormat string = ""
	var archiveFormat string = ""

	// use options if exist
	if fn, has := options["filename"]; has {
		filename = fn
	}
	if fl, has := options["filter"]; has {
		if !filter.Has(fl) {
			fetchError(w, r, http.StatusBadRequest, "unsupported filter: "+fl)
			return
		}
		filterFunc = filter.Filter(fl)
	}
	if cp, has := options["compression"]; has {
		if cp != "" && !archive.IsValidCompress(cp) {
			fetchError(w, r, http.StatusBadRequest, "unsupported compression: "+cp)
			return
		}
		compressionFormat = cp
	}
	if ar, has := options["archive"]; has {
		if ar != "" && !archive.IsValidArchive(ar) {
			fetchError(w, r, http.StatusBadRequest, "unsupported archive format: "+ar)
			return
		}
		archiveFormat = ar
	}
	var files []*file.FileInfo

	// the preauth grants only what its creator can still read
	cu, ok := loadCreator(w, r, creator)
	if !ok {
		return
	}
	if withAPIKey && cu != nil {
		cu.Admin = false // an API key has no admin rights
	}

	// process nodes
	for _, nid := range nodes {
		// get node
		n, err := node.Load(nid)
		if err != nil {
			if db.IsNotFound(err) {
				fetchError(w, r, http.StatusNotFound, "node "+nid+": "+e.NodeNotFound)
			} else {
				fetchError(w, r, http.StatusInternalServerError, "(node.Load) node "+nid+": "+err.Error())
			}
			return
		}
		if !creatorCanRead(w, r, cu, n) {
			return
		}
		if !n.HasFile() {
			fetchError(w, r, http.StatusNotFound, "node "+nid+": "+e.NodeNoFile)
			return
		}
		if n.HasFileLock() {
			fetchError(w, r, http.StatusLocked, "node "+nid+": "+e.NodeFileLock)
			return
		}
		// get filereader
		nf, err := n.FileReader()
		if err != nil {
			fetchError(w, r, http.StatusInternalServerError, "(node.FileReader) node "+nid+": "+err.Error())
			return
		}
		defer nf.Close()
		// add to file array
		var fileInfo file.FileInfo
		if n.Type == "subset" {
			if n.File.Size == 0 {
				// handle empty subset file
				fileInfo.R = append(fileInfo.R, nf)
			} else {
				idx := index.New()
				fullRange := "1-" + strconv.FormatInt(n.Subset.Index.TotalUnits, 10)
				recSlice, err := idx.Range(fullRange, n.SubsetIndexFile(), n.Subset.Index.TotalUnits)
				if err != nil {
					fetchError(w, r, http.StatusInternalServerError, "(index.Range) node "+nid+": "+err.Error())
					return
				}
				for _, rec := range recSlice {
					fileInfo.R = append(fileInfo.R, io.NewSectionReader(nf, rec[0], rec[1]))
				}
			}
		} else {
			fileInfo.R = append(fileInfo.R, nf)
		}
		// add to file info
		fileInfo.Name = n.File.Name
		fileInfo.Size = n.File.Size
		fileInfo.ModTime = n.File.CreatedOn
		if _, ok := n.File.Checksum["md5"]; ok {
			fileInfo.Checksum = n.File.Checksum["md5"]
		}
		files = append(files, &fileInfo)
	}

	if (len(nodes) == 1) && (len(files) == 1) {
		if !claimPreAuth(w, r, pid) {
			return
		}
		// create single node / file streamer
		s := &request.Streamer{
			R:           files[0].R,
			W:           w,
			ContentType: "application/octet-stream",
			Filename:    filename,
			Size:        files[0].Size,
			Filter:      filterFunc,
			Compression: compressionFormat,
		}
		if err := s.Stream(false); err != nil {
			err_msg := "err:@preAuth: " + err.Error()
			logger.Error(err_msg)
			return
		}
	} else if (len(files) > 1) && (archiveFormat != "") {
		if !claimPreAuth(w, r, pid) {
			return
		}
		// create multi node / file streamer, must have archive format
		m := &request.MultiStreamer{
			Files:       files,
			W:           w,
			ContentType: "application/octet-stream",
			Filename:    filename,
			Archive:     archiveFormat,
		}
		if err := m.MultiStream(); err != nil {
			err_msg := "err:@preAuth: " + err.Error()
			logger.Error(err_msg)
			return
		}
	} else {
		// something broke
		err_msg := "err:@preAuth: no files available to download for given combination of options"
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
	}
	return
}
