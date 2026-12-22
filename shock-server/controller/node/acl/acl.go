// Package acl implements /node/:id/acl resource
package acl

import (
	"errors"
	"net/http"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/go-chi/chi/v5"
)

var (
	validAclTypes = map[string]bool{"all": true, "read": true, "write": true, "delete": true, "owner": true,
		"public_all": true, "public_read": true, "public_write": true, "public_delete": true}
)

// GET, POST, PUT, DELETE: /node/{nid}/acl/
// GET is the only action implemented here.
func AclRequest(w http.ResponseWriter, r *http.Request) {
	nid := chi.URLParam(r, "nid")
	rmeth := r.Method

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user (no auth) can perform a GET operation with the proper node permissions
	if u == nil {
		if rmeth == "GET" && conf.ANON_READ {
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// Load node by id
	n, err := node.Load(nid)
	if err != nil {
		if db.IsNotFound(err) {
			logger.Error("err@node_Acl: (node.Load) id=" + nid + ": " + e.NodeNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
			return
		} else {
			// In theory the db connection could be lost between
			// checking user and load but seems unlikely.
			err_msg := "err@node_Acl: (node.Load) id=" + nid + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			return
		}
	}

	// Only the owner, an admin, or someone with read access can view acl's.
	//
	// NOTE: If the node is publicly owned, then anyone can view all acl's. The owner can only
	//       be "public" when anonymous node creation (ANON_WRITE) is enabled in Shock config.

	rights := n.Acl.Check(u.Uuid)
	if n.Acl.Owner != u.Uuid && u.Admin == false && n.Acl.Owner != "public" && rights["read"] == false {
		logger.Error("err@node_Acl: (Authenticate) id=" + nid + ": " + e.UnAuth)
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		return
	}

	if rmeth == "GET" {
		query := r.URL.Query()
		verbosity := ""
		if _, ok := query["verbosity"]; ok {
			verbosity = query.Get("verbosity")
		}
		responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
	} else {
		responder.RespondWithError(w, r, http.StatusNotImplemented, "This request type is not implemented.")
	}
	return
}

// GET, POST, PUT, DELETE: /node/{nid}/acl/{type}
func AclTypedRequest(w http.ResponseWriter, r *http.Request) {
	nid := chi.URLParam(r, "nid")
	rtype := chi.URLParam(r, "type")
	rmeth := r.Method
	query := r.URL.Query()
	verbosity := ""
	if _, ok := query["verbosity"]; ok {
		verbosity = query.Get("verbosity")
	}

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	if !validAclTypes[rtype] {
		responder.RespondWithError(w, r, http.StatusBadRequest, "Invalid acl type")
		return
	}

	// without a token only a GET with [Anonymous] read can be allowed; refuse
	// anything else before the node is looked up
	if u == nil && !(rmeth == "GET" && conf.ANON_READ) {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		return
	}

	// Load node by id
	n, err := node.Load(nid)
	if err != nil {
		respondLoadError(w, r, nid, err)
		return
	}

	// public user (no auth) can perform a GET operation given the proper node permissions
	if u == nil {
		rights := n.Acl.Check("public")
		if rmeth == "GET" && conf.ANON_READ && (rights["read"] || n.Acl.Owner == "public") {
			responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
			return
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// lock node
	err = locker.NodeLockMgr.LockNode(nid)
	if err != nil {
		err_msg := "err@node_Acl: (LockNode) id=" + nid + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}
	defer locker.NodeLockMgr.UnlockNode(nid)

	// load the node again under the lock, so a change is applied to its
	// current state and does not overwrite a concurrent update
	n, err = node.Load(nid)
	if err != nil {
		respondLoadError(w, r, nid, err)
		return
	}

	// Users that are not an admin or the node owner can only delete themselves from an ACL.
	if n.Acl.Owner != u.Uuid && u.Admin == false {
		// A user who is in no ACL of the node gets the same answer as from
		// GET /node/{nid}/acl/, unless anyone may view the ACLs (public owner).
		rights := n.Acl.Check(u.Uuid)
		inAcl := rights["read"] || rights["write"] || rights["delete"]
		mayView := rights["read"] || n.Acl.Owner == "public"
		if !inAcl && !mayView {
			logger.Error("err@node_Acl: (Authenticate) id=" + nid + ": " + e.UnAuth)
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}

		// Users that are not an admin or the node owner cannot remove public from ACL's.
		if rtype == "public_read" || rtype == "public_write" || rtype == "public_delete" || rtype == "public_all" {
			err_msg := "Users that are not node owners can only delete themselves from ACLs."
			logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}

		// Parse user list (unknown usernames are skipped, never created)
		ids, err := parseAclRequestTyped(r, false)
		if err != nil {
			err_msg := "err@node_Acl: (parseAclRequestTyped) id=" + nid + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		if rmeth == "DELETE" {
			if len(ids) != 1 || (len(ids) == 1 && ids[0] != u.Uuid) {
				err_msg := "Users that are not node owners can delete only themselves from ACLs."
				logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if rtype == "owner" {
				err_msg := "Deleting node ownership is not a supported request type."
				logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if (rtype == "all" && !inAcl) || (rtype != "all" && !rights[rtype]) {
				err_msg := "Users that are not node owners can delete themselves only from ACLs they are in."
				logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			if rtype == "all" {
				n.Acl.UnSet(ids[0], map[string]bool{"read": true, "write": true, "delete": true})
			} else {
				n.Acl.UnSet(ids[0], map[string]bool{rtype: true})
			}
			if !saveNode(w, r, n) {
				return
			}
			// the ACLs are shown only to a user who could view them
			// before the change (as with GET /node/{nid}/acl/)
			if mayView {
				responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
			} else {
				responder.RespondOK(w, r)
			}
			return
		}
		err_msg := "Users that are not node owners can only delete themselves from ACLs."
		logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}

	// At this point we know we're dealing with an admin or the node owner.
	// Admins and node owners can view/edit/delete ACLs
	if rmeth == "GET" {
		responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
		return
	} else if rmeth == "POST" || rmeth == "PUT" {
		if rtype == "public_read" || rtype == "public_write" || rtype == "public_delete" || rtype == "public_all" {
			if rtype == "public_read" {
				n.Acl.Set("public", map[string]bool{"read": true})
			} else if rtype == "public_write" {
				n.Acl.Set("public", map[string]bool{"write": true})
			} else if rtype == "public_delete" {
				n.Acl.Set("public", map[string]bool{"delete": true})
			} else if rtype == "public_all" {
				n.Acl.Set("public", map[string]bool{"read": true, "write": true, "delete": true})
			}
			if !saveNode(w, r, n) {
				return
			}
			responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
			return
		}

		// Parse user list. Granting access to an unknown username creates the
		// user record, so access can be granted before the user's first login
		// (e.g. with token auth).
		ids, err := parseAclRequestTyped(r, true)
		if err != nil {
			err_msg := "err@node_Acl: (parseAclRequestTyped) id=" + nid + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		if rtype == "owner" {
			if len(ids) == 1 {
				n.Acl.SetOwner(ids[0])
			} else {
				err_msg := "Too many users. Nodes may have only one owner."
				logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
		} else if rtype == "all" {
			for _, i := range ids {
				n.Acl.Set(i, map[string]bool{"read": true, "write": true, "delete": true})
			}
		} else {
			for _, i := range ids {
				n.Acl.Set(i, map[string]bool{rtype: true})
			}
		}
		if !saveNode(w, r, n) {
			return
		}
		responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
		return
	} else if rmeth == "DELETE" {
		if rtype == "public_read" || rtype == "public_write" || rtype == "public_delete" || rtype == "public_all" {
			if rtype == "public_read" {
				n.Acl.UnSet("public", map[string]bool{"read": true})
			} else if rtype == "public_write" {
				n.Acl.UnSet("public", map[string]bool{"write": true})
			} else if rtype == "public_delete" {
				n.Acl.UnSet("public", map[string]bool{"delete": true})
			} else if rtype == "public_all" {
				n.Acl.UnSet("public", map[string]bool{"read": true, "write": true, "delete": true})
			}
			if !saveNode(w, r, n) {
				return
			}
			responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
			return
		}

		// Parse user list; revoking an unknown username is a no-op for that name
		ids, err := parseAclRequestTyped(r, false)
		if err != nil {
			err_msg := "err@node_Acl: (parseAclRequestTyped) id=" + nid + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		if rtype == "owner" {
			err_msg := "Deleting ownership is not a supported request type."
			logger.Error("err@node_Acl: id=" + nid + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		} else if rtype == "all" {
			for _, i := range ids {
				n.Acl.UnSet(i, map[string]bool{"read": true, "write": true, "delete": true})
			}
		} else {
			for _, i := range ids {
				n.Acl.UnSet(i, map[string]bool{rtype: true})
			}
		}
		if !saveNode(w, r, n) {
			return
		}
		responder.RespondWithData(w, r, n.Acl.FormatDisplayAcl(verbosity))
		return
	} else {
		responder.RespondWithError(w, r, http.StatusNotImplemented, "This request type is not implemented.")
		return
	}
}

// respondLoadError answers a failed node.Load: 404 if the node does not
// exist, else 500.
func respondLoadError(w http.ResponseWriter, r *http.Request, nid string, err error) {
	if db.IsNotFound(err) {
		logger.Error("err@node_Acl: (node.Load) id=" + nid + ": " + e.NodeNotFound)
		responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
		return
	}
	err_msg := "err@node_Acl: (node.Load) id=" + nid + ": " + err.Error()
	logger.Error(err_msg)
	responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
}

// saveNode saves n. If that fails it answers 500 and returns false.
func saveNode(w http.ResponseWriter, r *http.Request, n *node.Node) bool {
	if err := n.Save(); err != nil {
		err_msg := "err@node_Acl: (node.Save) id=" + n.Id + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		return false
	}
	return true
}

// parseAclRequestTyped resolves the "users" parameter (usernames or uuids) to
// uuids. With create, an unknown username is created as a new user; otherwise
// it is left out of the result.
func parseAclRequestTyped(r *http.Request, create bool) (ids []string, err error) {
	var users []string
	query := r.URL.Query()
	params, files, err := request.ParseMultipartForm(r)
	// only values are used; do not keep files a client sent along
	file.RemoveAllFormFiles(files)
	if _, ok := query["users"]; ok && err != nil && strings.Contains(err.Error(), http.ErrNotMultipart.ErrorString) {
		users = strings.Split(query.Get("users"), ",")
	} else if params["users"] != "" {
		users = strings.Split(params["users"], ",")
	} else {
		return nil, errors.New("Action requires list of comma separated usernames in 'users' parameter")
	}
	for _, v := range users {
		if v == "" {
			return nil, errors.New("empty username in 'users' parameter")
		}
	}
	for _, v := range users {
		if util.IsUUID(v) {
			ids = append(ids, v)
		} else if create {
			u := user.User{Username: v}
			if err := u.SetMongoInfo(); err != nil {
				return nil, err
			}
			ids = append(ids, u.Uuid)
		} else {
			uuid, err := user.LookupUuid(v)
			if db.IsNotFound(err) {
				continue
			} else if err != nil {
				return nil, err
			}
			ids = append(ids, uuid)
		}
	}
	return ids, nil
}
