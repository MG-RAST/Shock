package node

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/query"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
)

// GET: /node
// To do:
// - Iterate node queries
func (cr *NodeController) ReadMany(w http.ResponseWriter, r *http.Request) {
	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// Gather query params
	params := r.URL.Query()

	// Setup query and nodes objects
	// Note: query is composed of 3 sub-query objects:
	// 1) qPerm - user permissions (system-defined)
	// 2) qOpts - query options (user-defined)
	// 3) qAcls - ACL queries (user-defined)
	q := db.M{}
	qPerm := db.M{}
	nodes := node.Nodes{}

	if u != nil {
		// Skip this part if user is an admin
		if !u.Admin {
			qPerm["$or"] = []db.M{db.M{"acl.read": "public"}, db.M{"acl.read": db.M{"$in": u.Uuids()}}, db.M{"acl.owner": db.M{"$in": u.Uuids()}}}
		}
	} else {
		// User is anonymous
		if conf.ANON_READ {
			// select on only nodes that are publicly readable
			qPerm["acl.read"] = "public"
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// Compile the user-defined part of the query: "query" / "querynode"
	// filters (field allowlist, literal wildcards), ACL parameters, ordering
	// and paging. Invalid input is a client error.
	mode := query.ModeFromParams(params)
	cq, err := query.Compile(mode, params)
	if err != nil {
		logger.Error("err@node_ReadMany: (Compile) " + err.Error())
		responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	qOpts, sortSpec := query.Render(cq)

	// Allowing user to query based on ACL's with a comma-separated list of users.
	// Users can be written as a username or a UUID.
	// Usernames are looked up without creating users; an unknown username
	// matches no node.
	unknownUser := false
	aclFilter, err := cq.ACL.Filter(func(v string) (string, error) {
		if util.IsUUID(v) {
			return v, nil
		}
		uuid, err := user.LookupUuid(v)
		if db.IsNotFound(err) {
			unknownUser = true
			return "", nil
		}
		return uuid, err
	})
	if err != nil {
		err_msg := "err@node_ReadMany: (LookupUuid) " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}
	qAcls := query.RenderFilter(aclFilter)
	if unknownUser {
		qAcls = db.M{"_id": db.M{"$exists": false}}
	}

	// Combine permissions query with query parameters and ACL query into one AND clause
	q["$and"] = []db.M{qPerm, qOpts, qAcls}

	// process distinct query
	if _, ok := params["distinct"]; ok {
		dField := params.Get("distinct")
		if !node.HasAttributeField(dField) {
			err_msg := "unable to run distinct query on non-indexed attributes field: " + dField
			logger.Error("err@node_ReadMany: (HasAttributeField) " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		results, err := node.DbFindDistinct(q, dField)
		if err != nil {
			err_msg := "err@node_ReadMany: (DbFindDistinct) " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		responder.RespondWithData(w, r, results)
		return
	}

	// Get nodes from db
	limit, offset := cq.Limit, cq.Offset
	order := query.DefaultOrder
	if len(sortSpec) > 0 {
		order = sortSpec[0].String()
	}
	count, err := nodes.GetPaginated(q, limit, offset, order)
	if err != nil {
		err_msg := "err@node_ReadMany: (GetPaginated) " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}

	// process preauth url request, requires archive option
	if _, ok := params["download_url"]; ok {
		// the archive is built from this page only: refuse instead of leaving
		// out matching nodes that are not on it
		if count > len(nodes) {
			err_msg := fmt.Sprintf("err@node_ReadMany: (download_url) %d nodes match the query but the requested page (limit=%d, offset=%d) holds %d; narrow the query or raise limit (max %d)",
				count, limit, offset, len(nodes), query.MaxLimit)
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		// add options - set defaults first
		options := map[string]string{}
		options["archive"] = "zip" // default is zip
		if _, ok := params["archive"]; ok {
			if archive.IsValidToArchive(params.Get("archive")) {
				options["archive"] = params.Get("archive")
			}
		}
		preauthId := util.RandString(20)
		if _, ok := params["file_name"]; ok {
			options["filename"] = params.Get("file_name")
		} else {
			options["filename"] = preauthId
		}
		if !strings.HasSuffix(options["filename"], options["archive"]) {
			options["filename"] = options["filename"] + "." + options["archive"]
		}
		// get valid nodes
		var nodeIds []string
		var totalBytes int64
		for _, n := range nodes {
			// a virtual node's data is read from its sources
			if n.File.Virtual {
				if err := node.CheckSourcesReadable(u, n.File.VirtualParts); err != nil {
					logger.Error("err@node_ReadMany: (download_url) id=" + n.Id + ": " + err.Error())
					// left out like nodes without a file
					if errors.Is(err, node.ErrSourceUnauthorized) {
						continue
					}
					responder.RespondWithError(w, r, http.StatusInternalServerError, err.Error())
					return
				}
			}
			if n.HasFile() && !n.HasFileLock() {
				nodeIds = append(nodeIds, n.Id)
				totalBytes += n.File.Size
			}
		}
		if len(nodeIds) == 0 {
			err_msg := "err@node_ReadMany: (download_url) no available files found"
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		// set preauth
		if p, err := preauth.New(preauthId, "download", nodeIds, options, u.LoginUuid(), u.ServiceKey, u.APIKey); err != nil {
			err_msg := "err@node_ReadMany: (download_url) " + err.Error()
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

	responder.RespondWithPaginatedData(w, r, nodes, limit, offset, count)
}
