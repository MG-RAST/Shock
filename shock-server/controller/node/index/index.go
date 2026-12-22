package index

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
)

type getRes struct {
	I interface{} `json:"indexes"`
	A interface{} `json:"available_indexers"`
}

type m map[string]string

const errUploadedWriteOnce = "This index was uploaded and can only be replaced or deleted by an admin, the node owner or a delegate with write access to the node."

const errVirtualIndexBuild = "Indexes cannot be built for virtual nodes; upload the index file with ?upload instead."

// checkVirtualSources responds and returns false when n is a virtual node and
// u may not read all of its sources; the index describes the sources' data.
func checkVirtualSources(w http.ResponseWriter, r *http.Request, u *user.User, n *node.Node) bool {
	if !n.File.Virtual {
		return true
	}
	if err := node.CheckSourcesReadable(u, n.File.VirtualParts); err != nil {
		err_msg := "err@node_Index: (CheckSourcesReadable) id=" + n.Id + ": " + err.Error()
		logger.Error(err_msg)
		if errors.Is(err, node.ErrSourceUnauthorized) {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		} else {
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		}
		return false
	}
	return true
}

// GET, PUT, DELETE: /node/{nid}/index/{idxType}
func IndexTypedRequest(w http.ResponseWriter, r *http.Request) {
	nid := chi.URLParam(r, "nid")
	idxType := chi.URLParam(r, "idxType")

	if idxType == "" {
		responder.RespondWithError(w, r, http.StatusInternalServerError, "idxType empty")
		return
	}

	rmeth := r.Method

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user (no auth) can be used in some cases
	if u == nil {
		if (rmeth == "GET" && conf.ANON_READ) || (rmeth == "PUT" && conf.ANON_WRITE) || (rmeth == "DELETE" && conf.ANON_WRITE) {
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// Load node by id; PUT and DELETE hold the node lock from here on and check the state loaded under it
	var n *node.Node
	if rmeth == "PUT" || rmeth == "DELETE" {
		n, err = node.LockAndLoad(nid)
		if err == nil {
			defer locker.NodeLockMgr.UnlockNode(nid)
		}
	} else {
		n, err = node.Load(nid)
	}
	if err != nil {
		if db.IsNotFound(err) {
			logger.Error("err@node_Index: (node.Load) id=" + nid + ": " + e.NodeNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
		} else {
			// In theory the db connection could be lost between
			// checking user and load but seems unlikely.
			err_msg := "err@node_Index: (node.Load) id=" + nid + ":" + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		}
		return
	}

	rights := n.Acl.Check(u.Uuid)
	// an uploaded index may be replaced or deleted by an admin, the node owner or a delegate with write rights
	mayReplaceUploaded := func(n *node.Node) bool {
		return u.Admin || (n.Acl.Owner == u.Uuid && u.Uuid != "public") || (n.Acl.Check(u.Uuid)["write"] && conf.IsDelegate(u.Username))
	}
	mayChangeUploaded := mayReplaceUploaded(n)
	prights := n.Acl.Check("public")

	switch rmeth {
	case "DELETE":
		if rights["write"] == false && u.Admin == false && n.Acl.Owner != u.Uuid {
			logger.Error("err@node_Index: (Authenticate) id=" + nid + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}

		if v, has := n.Indexes[idxType]; has {
			if v.Uploaded && !mayChangeUploaded {
				logger.Error("err@node_Index: (node.DeleteIndex) id=" + nid + ": " + errUploadedWriteOnce)
				responder.RespondWithError(w, r, http.StatusUnauthorized, errUploadedWriteOnce)
				return
			}
			if err = n.DeleteIndex(idxType); err != nil {
				err_msg := "err@node_Index: (node.DeleteIndex) id=" + nid + ":" + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
			if v.Uploaded {
				logger.Infof("uploaded index deleted: node=%s index=%s user=%s (%s) old_sha256=%s", nid, idxType, u.Username, u.Uuid, v.Sha256)
			}
			responder.RespondOK(w, r)
		} else {
			err_msg := fmt.Sprintf("Node %s does not have index of type %s.", n.Id, idxType)
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		}

	case "GET":
		if rights["read"] == false && u.Admin == false && n.Acl.Owner != u.Uuid && prights["read"] == false {
			logger.Error("err@node_Index: (Authenticate) id=" + nid + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
		if !checkVirtualSources(w, r, u, n) {
			return
		}

		if v, has := n.Indexes[idxType]; has {
			responder.RespondWithData(w, r, map[string]interface{}{idxType: v})
		} else {
			err_msg := fmt.Sprintf("Node %s does not have index of type %s.", n.Id, idxType)
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		}

	case "PUT": // PUT should be idempotent
		if rights["write"] == false && u.Admin == false && n.Acl.Owner != u.Uuid {
			logger.Error("err@node_Index: (Authenticate) id=" + nid + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
		if !checkVirtualSources(w, r, u, n) {
			return
		}

		// check for locks and file
		if n.HasFileLock() {
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + e.NodeFileLock)
			responder.RespondWithError(w, r, http.StatusLocked, e.NodeFileLock)
			return
		} else if n.HasIndexLock(idxType) {
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + e.NodeIndexLock)
			responder.RespondWithError(w, r, http.StatusLocked, e.NodeIndexLock)
			return
		} else if !n.HasFile() {
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + e.NodeNoFile)
			responder.RespondWithError(w, r, http.StatusBadRequest, e.NodeNoFile)
			return
		} else if idxType == "" {
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + e.InvalidIndex)
			responder.RespondWithError(w, r, http.StatusBadRequest, e.InvalidIndex+" , idxType is empty")
			return
		}

		// Gather query params
		query := r.URL.Query()
		forceRebuildStr, forceRebuild := query["force_rebuild"]
		if forceRebuild {
			if forceRebuildStr[0] == "0" {
				forceRebuild = false
			}
		}

		_, isUpload := query["upload"]
		if isUpload {
			if err = index.ValidateCustomName(idxType); err != nil {
				logger.Error("err@node_Index: (index.ValidateCustomName) id=" + nid + ": " + err.Error())
				responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
				return
			}
		}

		// does it already exist
		if v, has := n.Indexes[idxType]; has {
			if v.Uploaded && !mayChangeUploaded {
				logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + errUploadedWriteOnce)
				responder.RespondWithError(w, r, http.StatusUnauthorized, errUploadedWriteOnce)
				return
			}
			if idxType == "size" {
				responder.RespondOK(w, r)
				return
			} else if !forceRebuild {
				err_msg := "This index already exists, please add the parameter 'force_rebuild=1' to force a rebuild of the existing index."
				logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
		}

		if !isUpload {
			// check for invalid combinations
			if _, ok := index.Indexers[idxType]; !ok && idxType != "bai" && idxType != "subset" && idxType != "column" {
				logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + e.InvalidIndex)
				responder.RespondWithError(w, r, http.StatusBadRequest, e.InvalidIndex+" , invalid combination")
				return
			}
		}
		if idxType == "size" {
			err_msg := fmt.Sprintf("Index type size is a virtual index and does not require index building.")
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		if !isUpload && n.File.Virtual {
			// the indexers read the node's own data file, which a virtual node does not have
			logger.Error("err@node_Index: (node.Indexes) id=" + nid + ": " + errVirtualIndexBuild)
			responder.RespondWithError(w, r, http.StatusBadRequest, errVirtualIndexBuild)
			return
		}
		if idxType == "bai" {
			if n.Type == "subset" {
				err_msg := "subset nodes do not support bam indices"
				logger.Error("err@node_Index: (index/bai) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if ext := n.FileExt(); ext != ".bam" {
				err_msg := "Index type bai requires .bam file."
				logger.Error("err@node_Index: (index/bai) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if n.KeptFile() {
				logger.Error("err@node_Index: (index/bai) id=" + nid + ": " + node.ErrKeptFileBam.Error())
				responder.RespondWithError(w, r, http.StatusBadRequest, node.ErrKeptFileBam.Error())
				return
			}
		}
		if n.Type == "subset" && (idxType != "chunkrecord" || n.Subset.Parent.IndexName != "record") {
			err_msg := "For subset nodes, Shock currently only supports subset and chunkrecord indexes. Also, for a chunkrecord index, the subset node must have been generated from a record index."
			logger.Error("err@node_Index: (index/subset) id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		var colNum int
		if idxType == "column" {
			if n.Type == "subset" {
				err_msg := "Shock does not support column index creation on subset nodes."
				logger.Error("err@node_Index: (index/column) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}

			if _, exists := query["number"]; !exists {
				err_msg := "Index type column requires a number parameter in the url."
				logger.Error("err@node_Index: (index/column) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			num_str := query.Get("number")
			idxType = idxType + num_str
			colNum, err = strconv.Atoi(num_str)
			if err != nil || colNum < 1 {
				err_msg := "Index type column requires a number parameter in the url of an integer greater than zero."
				logger.Error("err@node_Index: (index/column) id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
		}

		if isUpload {

			indexFormat := ""
			indexFormatValue, hasIndexFormat := query["indexFormat"]
			if hasIndexFormat {
				indexFormat = indexFormatValue[0]
			}

			var avgUnitSize int64
			avgUnitSize = 0
			avgUnitSizeValue, hasAvgUnitSize := query["avgUnitSize"]
			if hasAvgUnitSize {
				avgUnitSize, err = strconv.ParseInt(avgUnitSizeValue[0], 10, 64)
				if err != nil {
					err = fmt.Errorf("Could not parse avgUnitSize: %s", err.Error())
					responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
					return
				}
			}

			var totalUnits int64
			totalUnits = 0
			totalUnitsValue, hasTotalUnits := query["totalUnits"]
			if hasTotalUnits {
				totalUnits, err = strconv.ParseInt(totalUnitsValue[0], 10, 64)
				if err != nil {
					err = fmt.Errorf("Could not parse totalUnits: %s", err.Error())
					responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
					return
				}
			}

			var files file.FormFiles
			_, files, err = request.ParseMultipartForm(r)
			defer file.RemoveAllFormFiles(files)
			if err != nil {
				responder.RespondWithError(w, r, request.UploadErrorStatus(err, http.StatusBadRequest), err.Error())
				return
			}
			indexUpload, hasIndexUpload := files["upload"]

			if !hasIndexUpload {
				err = fmt.Errorf("index file missing, use upload field")
				responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
				return
			}

			// the number of entries is taken from the file, every entry must lie within the data file
			count, sum, verr := index.ValidateUploadedIndex(indexUpload.Path, n.File.Size)
			if verr != nil {
				logger.Error("err@node_Index: (index.ValidateUploadedIndex) id=" + nid + ": " + verr.Error())
				responder.RespondWithError(w, r, http.StatusBadRequest, "invalid index file: "+verr.Error())
				return
			}
			if hasTotalUnits && totalUnits != count {
				err = fmt.Errorf("totalUnits %d does not match the %d entries in the index file", totalUnits, count)
				responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
				return
			}
			totalUnits = count

			// move the index file into the index directory; it gets its final name once the node is saved
			tmpPath, terr := n.IndexTempPath(idxType)
			if terr != nil {
				responder.RespondWithError(w, r, http.StatusInternalServerError, terr.Error())
				return
			}
			err = os.Rename(indexUpload.Path, tmpPath)
			if err != nil {
				os.Remove(tmpPath)
				responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
				return
			}

			idxInfo := &node.IdxInfo{
				Type:        idxType,
				TotalUnits:  totalUnits,
				AvgUnitSize: avgUnitSize,
				Format:      indexFormat,
				CreatedOn:   time.Now(),
				Locked:      nil,
				Sha256:      sum,
				Uploaded:    true,
			}

			old := n.Indexes[idxType]
			if err = n.InstallIndex(idxType, tmpPath, idxInfo); err != nil {
				err_msg := "err@node_Index (node.InstallIndex): id=" + nid + ": " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if old != nil && old.Uploaded {
				logger.Infof("uploaded index replaced: node=%s index=%s user=%s (%s) old_sha256=%s", nid, idxType, u.Username, u.Uuid, old.Sha256)
			}
			responder.RespondWithData(w, r, idxInfo)
			return
		}
		// a subset index needs its form read before the response is sent
		var subset *node.SubsetIndexParams
		if idxType == "subset" {
			params, files, perr := request.ParseMultipartForm(r)
			indices, hasIndices := files["subset_indices"]
			delete(files, "subset_indices")
			file.RemoveAllFormFiles(files)
			if perr == nil && !hasIndices {
				perr = errors.New("Index type subset requires subset_indices file.")
			}
			if perr != nil {
				indices.Remove()
				logger.Error("err@node_Index: (index/subset) id=" + nid + ": " + perr.Error())
				responder.RespondWithError(w, r, request.UploadErrorStatus(perr, http.StatusBadRequest), perr.Error())
				return
			}
			subset = &node.SubsetIndexParams{
				ParentIndex: params["parent_index"],
				IndexName:   params["index_name"],
				IndicesPath: indices.Path,
				Admin:       u.Admin,
				MayReplace:  mayReplaceUploaded,
				User:        u.Username + " (" + u.Uuid + ")",
			}
			if err = node.CheckSubsetIndex(n, subset); err != nil {
				indices.Remove()
				status := http.StatusBadRequest
				if errors.Is(err, node.ErrSubsetOverUploaded) {
					status = http.StatusUnauthorized
				}
				logger.Error("err@node_Index: (index/subset) id=" + nid + ": " + err.Error())
				responder.RespondWithError(w, r, status, err.Error())
				return
			}
		}

		// lock this index, trigger async indexing, save state
		idxInfo := &node.IdxInfo{
			Type:   idxType,
			Locked: locker.IndexLockMgr.Add(nid, idxType),
		}
		n.SetIndexInfo(idxType, idxInfo)
		if err = n.Save(); err != nil {
			if subset != nil {
				os.Remove(subset.IndicesPath)
			}
			err_msg := "err@node_Index (node.Save): id=" + nid + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}

		// AsyncIndexer derives the column<N> name itself from colNum
		asyncType := idxType
		if colNum > 0 {
			asyncType = "column"
		}
		go node.AsyncIndexer(asyncType, nid, colNum, subset)
		responder.RespondOK(w, r)

	default:
		responder.RespondWithError(w, r, http.StatusNotImplemented, "This request type is not implemented.")
	}
	return
}

func contains(list []string, s string) bool {
	for _, i := range list {
		if i == s {
			return true
		}
	}
	return false
}

func availIndexers() (indexers []string) {
	for name, _ := range index.Indexers {
		indexers = append(indexers, name)
	}
	return
}
