// Package node implements /node resource
package node

import (
	"fmt"
	"net/http"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
)

type NodeController struct{}

// Options: /node
func (cr *NodeController) Options(w http.ResponseWriter, r *http.Request) {
	responder.RespondOK(w, r)
}

// markAllNodeArchives marks every node for the upload of its node archive
// (node.MarkAllNodeArchives); replaced in tests.
var markAllNodeArchives = node.MarkAllNodeArchives

// PUT: /node?archive_all (admin only) marks every node for the upload of its
// node archive and responds with {"marked": <count>}. Any other PUT /node is
// not implemented.
func (cr *NodeController) UpdateMany(w http.ResponseWriter, r *http.Request) {
	if !r.URL.Query().Has("archive_all") {
		responder.RespondWithError(w, r, http.StatusNotImplemented, "This request type is not implemented.")
		return
	}
	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}
	if u == nil {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		return
	}
	if !u.Admin {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		return
	}
	marked, err := markAllNodeArchives(time.Now())
	if err != nil {
		err_msg := fmt.Sprintf("err@node_UpdateMany: (archive_all) %d node(s) marked before: %s", marked, err.Error())
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		return
	}
	logger.Infof("node archives: %d node(s) marked for upload by %s (%s)", marked, u.Username, u.Uuid)
	responder.RespondWithData(w, r, map[string]int{"marked": marked})
}

// DELETE: /node
func (cr *NodeController) DeleteMany(w http.ResponseWriter, r *http.Request) {
	responder.RespondWithError(w, r, http.StatusNotImplemented, "This request type is not implemented.")
}
