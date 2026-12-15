package node

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// PUT /node?archive_all without authentication is refused (401) and marks
// nothing; PUT /node without it is still not implemented (501).
func TestArchiveAllNeedsAuth(t *testing.T) {
	prev := markAllNodeArchives
	t.Cleanup(func() { markAllNodeArchives = prev })
	calls := 0
	markAllNodeArchives = func(time.Time) (int, error) {
		calls++
		return 0, nil
	}
	nc := &NodeController{}
	for _, c := range []struct {
		url  string
		want int
	}{
		{"/node?archive_all", http.StatusUnauthorized},
		{"/node", http.StatusNotImplemented},
	} {
		w := httptest.NewRecorder()
		nc.UpdateMany(w, httptest.NewRequest("PUT", c.url, nil))
		assert.Equal(t, c.want, w.Code, c.url)
	}
	assert.Zero(t, calls)
}
