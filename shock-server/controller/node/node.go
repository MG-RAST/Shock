// Package node implements /node resource
package node

import (
	"errors"
	"net/http"

	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/golib/stretchr/goweb/context"
)

type NodeController struct{}

// copyErrorStatus returns the HTTP status for an error of creating or updating a node from
// copy_data or parent_node; def for any other error
func copyErrorStatus(err error, def int) int {
	switch {
	case errors.Is(err, node.ErrSourceNotFound):
		return http.StatusNotFound
	case errors.Is(err, node.ErrSourceDataUnavailable), errors.Is(err, node.ErrSourceBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, node.ErrCopyOfSelf):
		return http.StatusBadRequest
	case errors.Is(err, node.ErrSourceLookup):
		return http.StatusInternalServerError
	}
	return def
}

// Options: /node
func (cr *NodeController) Options(ctx context.Context) error {
	return responder.RespondOK(ctx)
}

// Will not implement
// PUT: /node
func (cr *NodeController) UpdateMany(ctx context.Context) error {
	return responder.RespondWithError(ctx, http.StatusNotImplemented, "This request type is not implemented.")
}

// DELETE: /node
func (cr *NodeController) DeleteMany(ctx context.Context) error {
	return responder.RespondWithError(ctx, http.StatusNotImplemented, "This request type is not implemented.")
}
