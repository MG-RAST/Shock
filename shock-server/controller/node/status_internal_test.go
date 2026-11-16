package node

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
)

func TestCopySourceErrorStatus(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("(node.Update) %w", fmt.Errorf("%w: detail", err)) }
	assert.Equal(t, http.StatusNotFound, copySourceErrorStatus(wrap(node.ErrSourceNotFound), http.StatusBadRequest))
	assert.Equal(t, http.StatusServiceUnavailable, copySourceErrorStatus(wrap(node.ErrSourceDataUnavailable), http.StatusBadRequest))
	assert.Equal(t, http.StatusServiceUnavailable, copySourceErrorStatus(wrap(node.ErrSourceBusy), http.StatusInternalServerError))
	assert.Equal(t, http.StatusInternalServerError, copySourceErrorStatus(wrap(node.ErrSourceLookup), http.StatusBadRequest))
	assert.Equal(t, http.StatusBadRequest, copySourceErrorStatus(errors.New("not found"), http.StatusBadRequest))
	assert.Equal(t, http.StatusInternalServerError, copySourceErrorStatus(errors.New("x"), http.StatusInternalServerError))
}
