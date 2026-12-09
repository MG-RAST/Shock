package node

import (
	"errors"
	"net/http"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
	"github.com/MG-RAST/Shock/shock-server/db"
)

// PUT: /node/{id} -> multipart-form
func (cr *NodeController) Replace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user (no auth) can be used in some cases
	if u == nil {
		if conf.ANON_WRITE {
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// lock before loading
	err = locker.NodeLockMgr.LockNode(id)
	if err != nil {
		err_msg := "err@node_Update: (LockMgr.LockNode) id=" + id + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}
	defer locker.NodeLockMgr.UnlockNode(id)

	// Load node by id
	n, err := node.Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			logger.Error("err@node_Update: (node.Load) id=" + id + ": " + e.NodeNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
			return
		} else {
			// In theory the db connection could be lost between
			// checking user and load but seems unlikely.
			err_msg := "err@node_Update: (node.Load) " + id + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			return
		}
	}

	rights := n.Acl.Check(u.Uuid)
	prights := n.Acl.Check("public")
	if rights["write"] == false && u.Admin == false && n.Acl.Owner != u.Uuid && prights["write"] == false {
		logger.Error("err@node_Update: (Authenticate) id=" + id + ": " + e.UnAuth)
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		return
	}

	if conf.LOG_PERF {
		logger.Perf("START PUT data: " + id)
	}
	params, files, err := request.ParseMultipartForm(r)
	// clean up temp dir !!
	defer file.RemoveAllFormFiles(files)
	if err != nil {
		err_msg := "err@node_Update: (ParseMultipartForm) id=" + id + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}

	// need delete rights to set or remove expiration
	_, hasExpiration := params["expiration"]
	_, hasRemoveExpiration := params["remove_expiration"]
	if hasExpiration || hasRemoveExpiration {
		if rights["delete"] == false && u.Admin == false && n.Acl.Owner != u.Uuid && prights["delete"] == false {
			logger.Error("err@node_Update: (Authenticate) id=" + id + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
	}

	if copy_data_id, hasCopyData := params["copy_data"]; hasCopyData {
		var copy_data_node *node.Node
		copy_data_node, err = node.Load(copy_data_id)
		if err != nil {
			respondSourceLoadError(w, r, id, "copy_data", copy_data_id, err)
			return
		}

		rights := copy_data_node.Acl.Check(u.Uuid)
		if copy_data_node.Acl.Owner != u.Uuid && u.Admin == false && copy_data_node.Acl.Owner != "public" && rights["read"] == false {
			logger.Error("err@node_Update: (Authenticate) id=" + copy_data_id + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
	}

	if parentNode_id, hasParentNode := params["parent_node"]; hasParentNode {
		var parentNode *node.Node
		parentNode, err = node.Load(parentNode_id)
		if err != nil {
			respondSourceLoadError(w, r, id, "parent_node", parentNode_id, err)
			return
		}

		rights := parentNode.Acl.Check(u.Uuid)
		if parentNode.Acl.Owner != u.Uuid && u.Admin == false && parentNode.Acl.Owner != "public" && rights["read"] == false {
			logger.Error("err@node_Update: (Authenticate) id=" + parentNode_id + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
	}

	if err = node.CheckSourcesReadable(u, node.VirtualSources(params)); err != nil {
		err_msg := "err@node_Update: (CheckSourcesReadable) id=" + id + ": " + err.Error()
		logger.Error(err_msg)
		if errors.Is(err, node.ErrSourceUnauthorized) {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		} else {
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		}
		return
	}

	err = n.Update(params, files, true)
	if err != nil {
		err_msg := "err@node_Update: (node.Update) id=" + id + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, copySourceErrorStatus(err, http.StatusBadRequest), err_msg)
		return
	}
	responder.RespondWithData(w, r, n)
	if conf.LOG_PERF {
		logger.Perf("END PUT data: " + id)
	}
}

// respondSourceLoadError answers a PUT whose copy_data or parent_node source
// could not be loaded: 404 if it does not exist, 500 otherwise.
func respondSourceLoadError(w http.ResponseWriter, r *http.Request, id string, param string, srcID string, err error) {
	err_msg := "err@node_Update: (node.Load) id=" + id + ": " + param + " " + srcID + ": " + err.Error()
	logger.Error(err_msg)
	if db.IsNotFound(err) {
		responder.RespondWithError(w, r, http.StatusNotFound, param+" node "+srcID+": "+e.NodeNotFound)
		return
	}
	responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
}
