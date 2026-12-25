package node

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/MG-RAST/Shock/shock-server/db"
)

// POST: /node
func (cr *NodeController) Create(w http.ResponseWriter, r *http.Request) {
	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user
	if u == nil {
		if conf.ANON_WRITE {
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// Parse uploaded form
	// all POSTed files writen to temp dir
	params, files, err := request.ParseMultipartForm(r)
	// clean up temp dir !! (files as it is at the end: DataUpload below
	// replaces it)
	defer func() { file.RemoveAllFormFiles(files) }()
	if err != nil {
		if !strings.Contains(err.Error(), http.ErrNotMultipart.ErrorString) {
			// Some error other than request encoding. Theoretically
			// could be a lost db connection between user lookup and parsing.
			// Blame the user, Its probaby their fault anyway.
			err_msg := "err@node_Create: unable to parse form: " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, request.UploadErrorStatus(err, http.StatusBadRequest), err_msg)
			return
		}

		ownerName, hasOwner, oerr := ownerParam(u, r, nil)
		if oerr != nil {
			logger.Error("err@node_Create: " + oerr.Error())
			responder.RespondWithError(w, r, ownerErrorStatus(oerr), oerr.Error())
			return
		}

		// If not multipart/form-data it will try to read the Body of the
		// request. If the Body is not empty it will create a file from
		// the Body contents. If the Body is empty it will create an empty
		// node.
		if r.ContentLength != 0 {
			params, files, err = request.DataUpload(r)
			if err != nil {
				err_msg := "err@node_Create: (request.DataUpload) " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, request.UploadErrorStatus(err, http.StatusInternalServerError), err_msg)
				return
			}
		}

		var owner *user.User
		if hasOwner {
			if owner, err = lookupOwner(ownerName); err != nil {
				err_msg := "err@node_Create: (lookupOwner) " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
		}
		n, cn_err := node.CreateNodeUploadFor(u, owner, params, files)

		if cn_err != nil {
			err_msg := "err@node_Create: (node.CreateNodeUpload) " + cn_err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, copySourceErrorStatus(cn_err, http.StatusInternalServerError), err_msg)
			return
		}
		if n == nil {
			// Not sure how you could get an empty node with no error
			// Assume it's the user's fault
			err_msg := "err@node_Create: could not create node"
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		} else {
			responder.RespondWithData(w, r, n)
			return
		}

	}

	ownerName, hasOwner, err := ownerParam(u, r, params)
	if err != nil {
		logger.Error("err@node_Create: " + err.Error())
		responder.RespondWithError(w, r, ownerErrorStatus(err), err.Error())
		return
	}

	// special case, create preauth download url from list of ids
	if _, hasDownloadUrl := params["download_url"]; hasDownloadUrl {
		if idStr, hasIds := params["ids"]; hasIds {
			idList := strings.Split(idStr, ",")
			// validate id list
			var nodeIds []string
			var totalBytes int64
			for _, id := range idList {
				// check if node exists
				n, err := node.Load(id)
				if err != nil {
					if db.IsNotFound(err) {
						logger.Error("err@node_Create: (download_url) (node.Load) id=" + id + ": " + e.NodeNotFound)
						responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
						return
					} else {
						// In theory the db connection could be lost between
						// checking user and load but seems unlikely.
						err_msg := "err@node_Create (download_url) (node.Load) id=" + id + ": " + err.Error()
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
						return
					}
				}
				// check ACLs
				rights := n.Acl.CheckUser(u)
				prights := n.Acl.Check("public")
				if rights["read"] == false && u.Admin == false && !n.Acl.OwnedBy(u) && prights["read"] == false {
					logger.Error("err@node_Create: (download_url) (Authenticate) id=" + id + ": " + e.UnAuth)
					responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
					return
				}
				// a virtual node's data is read from its sources
				if n.File.Virtual {
					if err := node.CheckSourcesReadable(u, n.File.VirtualParts); err != nil {
						logger.Error("err@node_Create: (download_url) id=" + id + ": " + err.Error())
						if errors.Is(err, node.ErrSourceUnauthorized) {
							responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
						} else {
							responder.RespondWithError(w, r, http.StatusInternalServerError, err.Error())
						}
						return
					}
				}
				if n.HasFile() && !n.HasFileLock() {
					nodeIds = append(nodeIds, n.Id)
					totalBytes += n.File.Size
				}
			}
			if len(nodeIds) == 0 {
				err_msg := "err:@node_Create: (download_url) no available files found"
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
			// add options - set defaults first
			options := map[string]string{}
			options["archive"] = "zip" // default is zip
			if af, ok := params["archive_format"]; ok {
				if archive.IsValidToArchive(af) {
					options["archive"] = af
				}
			}
			preauthId := util.RandString(20)
			if fn, ok := params["file_name"]; ok {
				options["filename"] = fn
			} else {
				options["filename"] = preauthId
			}
			if !strings.HasSuffix(options["filename"], options["archive"]) {
				options["filename"] = options["filename"] + "." + options["archive"]
			}
			// set preauth
			if p, err := preauth.New(preauthId, "download", nodeIds, options, u.LoginUuid(), u.ServiceKey, u.APIKey); err != nil {
				err_msg := "err:@node_Create: (download_url) " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			} else {
				data := preauth.PreAuthResponse{
					Url:       util.ApiUrl(r) + "/preauth/" + p.Id,
					ValidTill: p.ValidTill.Format(time.ANSIC),
					Format:    options["archive"],
					Filename:  options["filename"],
					Files:     len(nodeIds),
					Size:      totalBytes,
				}
				responder.RespondWithData(w, r, data)
			}
			return
		}
	}
	var owner *user.User
	if hasOwner {
		if owner, err = lookupOwner(ownerName); err != nil {
			err_msg := "err@node_Create: (lookupOwner) " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			return
		}
	}
	// special case, creates multiple nodes
	if archiveId, hasArchiveNode := params["unpack_node"]; hasArchiveNode {
		ns, err := node.CreateNodesFromArchiveFor(u, owner, params, files, archiveId)
		if errors.Is(err, node.ErrSourceUnauthorized) {
			logger.Error("err@node_Create: (node.CreateNodesFromArchive) " + err.Error())
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
		if err != nil {
			err_msg := "err@node_Create: (node.CreateNodesFromArchive) " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		responder.RespondWithData(w, r, ns)
		return
	}
	// Create node
	n, err := node.CreateNodeUploadFor(u, owner, params, files)
	if errors.Is(err, node.ErrSourceUnauthorized) {
		logger.Error("err@node_Create: (node.CreateNodeUpload) " + err.Error())
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		return
	}
	if err != nil {
		err_msg := "err@node_Create: (node.CreateNodeUpload) " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, copySourceErrorStatus(err, http.StatusBadRequest), err_msg)
		return
	}
	responder.RespondWithData(w, r, n)
}

// copySourceErrorStatus returns the HTTP status for an error of creating or
// updating a copy or subset node from its source: 404 if the source is gone,
// 503 if its data file cannot be restored or its owner cannot be locked, 500
// if the source or its owner cannot be loaded (database error), and
// otherwise def.
func copySourceErrorStatus(err error, def int) int {
	switch {
	case errors.Is(err, node.ErrSourceNotFound):
		return http.StatusNotFound
	case errors.Is(err, node.ErrSourceDataUnavailable), errors.Is(err, node.ErrSourceBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, node.ErrSourceLookup):
		return http.StatusInternalServerError
	}
	return def
}

// ownerUsername matches the usernames accepted by the owner parameter.
var ownerUsername = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)

// errOwnerRole and errInvalidOwner are the owner parameter errors answered
// with 400; other ownerParam errors are database errors.
var (
	errOwnerRole    = errors.New("owner requires the delegate role")
	errInvalidOwner = errors.New("invalid owner")
)

// ownerParam returns the optional owner parameter of POST /node, read from the
// form or, when the form has none, from the query string. Only delegates may
// set it. It must be a username (not "public" or a uuid) that is neither a
// delegate nor an admin. A username without a realm ('@') must belong to an
// existing user, as such names are reserved for service accounts.
func ownerParam(u *user.User, r *http.Request, params map[string]string) (name string, has bool, err error) {
	if name, has = params["owner"]; !has {
		if _, has = r.URL.Query()["owner"]; has {
			name = r.URL.Query().Get("owner")
		}
	}
	if !has {
		return
	}
	if !conf.IsDelegate(u.Username) {
		return "", false, errOwnerRole
	}
	if !ownerUsername.MatchString(name) || name == "public" || util.IsUUID(name) {
		return "", false, fmt.Errorf("%w %q: must be a username", errInvalidOwner, name)
	}
	if conf.IsDelegate(name) || isAdminUser(name) {
		return "", false, fmt.Errorf("%w %q: must not be a delegate or admin", errInvalidOwner, name)
	}
	if !strings.Contains(name, "@") {
		if _, err = user.LookupUuid(name); err != nil {
			if db.IsNotFound(err) {
				return "", false, fmt.Errorf("%w %q: unknown user without realm", errInvalidOwner, name)
			}
			return "", false, err
		}
	}
	return
}

// ownerErrorStatus returns the HTTP status for an ownerParam error.
func ownerErrorStatus(err error) int {
	if errors.Is(err, errOwnerRole) || errors.Is(err, errInvalidOwner) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// isAdminUser reports whether username is listed in [Admin] users.
func isAdminUser(username string) bool {
	for _, a := range conf.AdminUsers {
		if a == username {
			return true
		}
	}
	return false
}

// lookupOwner returns the user named by the owner parameter, creating the user
// record if the username is unknown so data can be given to a user before
// their first login.
func lookupOwner(name string) (owner *user.User, err error) {
	owner = &user.User{Username: name}
	if err = owner.SetMongoInfo(); err != nil {
		return nil, err
	}
	return
}
