package node

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node"
)

func TestCopyErrorStatus(t *testing.T) {
	for err, want := range map[error]int{
		node.ErrSourceNotFound:        http.StatusNotFound,
		node.ErrSourceDataUnavailable: http.StatusServiceUnavailable,
		node.ErrSourceBusy:            http.StatusServiceUnavailable,
		node.ErrCopyOfSelf:            http.StatusBadRequest,
		node.ErrSourceLookup:          http.StatusInternalServerError,
		errors.New("other"):           http.StatusTeapot,
		// CreateNodeUpload wraps the error of Update
		fmt.Errorf("(node.Update) %w", node.ErrSourceBusy): http.StatusServiceUnavailable,
	} {
		if got := copyErrorStatus(err, http.StatusTeapot); got != want {
			t.Errorf("copyErrorStatus(%v) = %d, want %d", err, got, want)
		}
	}
}
