package node

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

// lkRouter routes the locations and restore requests as main.go does.
func lkRouter() http.Handler {
	r := chi.NewRouter()
	r.HandleFunc("/node/{nid}/locations/{loc}", LocationsRequest)
	r.HandleFunc("/node/{nid}/locations/", LocationsRequest)
	r.HandleFunc("/node/{nid}/restore/{val}", RestoreRequest)
	r.HandleFunc("/node/{nid}/restore/", RestoreRequest)
	return r
}

// lkServe runs one request without authentication through lkRouter and
// returns the response; a panic of the handler is returned as an error.
func lkServe(method string, path string, body string) (rec *httptest.ResponseRecorder, err error) {
	rec = httptest.NewRecorder()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("handler panicked: %v", p)
		}
	}()
	lkRouter().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec, nil
}

// lkNoAuth configures a server without authentication.
func lkNoAuth(t *testing.T) {
	t.Helper()
	useLogger()
	prev := conf.USE_AUTH
	conf.USE_AUTH = false
	t.Cleanup(func() { conf.USE_AUTH = prev })
}

// TestLocationsDeleteWithoutUser checks that DELETE on the locations of a
// node without authentication (use_auth off) is answered with 401 and leaves
// the locations as they are.
func TestLocationsDeleteWithoutUser(t *testing.T) {
	lkNoAuth(t)
	id := uid("lk-locations-delete-nouser")
	s, _ := useMemStore(t, id)
	s.nodes[id].Locations = []Location{{ID: "lkloc"}}

	for _, path := range []string{"/node/" + id + "/locations/lkloc", "/node/" + id + "/locations/"} {
		rec, err := lkServe("DELETE", path, "")
		mustOK(t, err)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)
	}
	n, err := s.Load(id)
	mustOK(t, err)
	assert.Equal(t, []Location{{ID: "lkloc"}}, n.Locations)
}

// TestLocationsAndRestoreSaveError checks that a failed save of the node is
// answered with 500 by POST on locations and on restore.
func TestLocationsAndRestoreSaveError(t *testing.T) {
	lkNoAuth(t)
	id := uid("lk-locations-save-error")
	s, _ := useMemStore(t, id)
	s.failUpsert = errors.New("store unavailable")

	rec, err := lkServe("POST", "/node/"+id+"/locations/", `{"id":"lkloc"}`)
	mustOK(t, err)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "POST locations")
	assert.Contains(t, rec.Body.String(), "store unavailable")

	rec, err = lkServe("POST", "/node/"+id+"/restore/true", "")
	mustOK(t, err)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "POST restore")
	assert.Contains(t, rec.Body.String(), "store unavailable")

	// the node lock was released
	assert.True(t, locker.NodeLockMgr.TryLockNode(id))
	locker.NodeLockMgr.UnlockNode(id)
}

// lkWhileLocked holds the lock of id, starts the request and checks that it
// does not complete while the lock is held; change then runs (still under
// the lock), the lock is released and the response returned.
func lkWhileLocked(t *testing.T, id string, method string, path string, body string, change func()) *httptest.ResponseRecorder {
	t.Helper()
	mustOK(t, locker.NodeLockMgr.LockNode(id))
	type result struct {
		rec *httptest.ResponseRecorder
		err error
	}
	got := make(chan result, 1)
	go func() {
		rec, err := lkServe(method, path, body)
		got <- result{rec, err}
	}()
	select {
	case res := <-got:
		locker.NodeLockMgr.UnlockNode(id)
		t.Fatalf("%s %s completed while the node was locked (status %d, err %v)", method, path, res.rec.Code, res.err)
	case <-time.After(200 * time.Millisecond):
	}
	change()
	locker.NodeLockMgr.UnlockNode(id)
	select {
	case res := <-got:
		mustOK(t, res.err)
		return res.rec
	case <-time.After(10 * time.Second):
		t.Fatalf("%s %s did not complete after the node was unlocked", method, path)
	}
	return nil
}

// TestLocationsPostUnderNodeLock checks that POST on locations waits for the
// node lock and saves the node loaded after it: a change saved by the holder
// of the lock is kept.
func TestLocationsPostUnderNodeLock(t *testing.T) {
	lkNoAuth(t)
	id := uid("lk-locations-post-lock")
	s, _ := useMemStore(t, id)

	rec := lkWhileLocked(t, id, "POST", "/node/"+id+"/locations/", `{"id":"lkloc"}`, func() {
		s.mu.Lock()
		s.nodes[id].Restore = true
		s.mu.Unlock()
	})
	assert.Equal(t, http.StatusOK, rec.Code)
	n, err := s.Load(id)
	mustOK(t, err)
	assert.True(t, n.Restore, "change made under the lock is kept")
	assert.Equal(t, []Location{{ID: "lkloc"}}, n.Locations)
}

// TestRestorePostUnderNodeLock checks that POST on restore waits for the
// node lock and saves the node loaded after it: a change saved by the holder
// of the lock is kept.
func TestRestorePostUnderNodeLock(t *testing.T) {
	lkNoAuth(t)
	id := uid("lk-restore-post-lock")
	s, _ := useMemStore(t, id)

	rec := lkWhileLocked(t, id, "POST", "/node/"+id+"/restore/true", "", func() {
		s.mu.Lock()
		s.nodes[id].Locations = []Location{{ID: "lkloc"}}
		s.mu.Unlock()
	})
	assert.Equal(t, http.StatusOK, rec.Code)
	n, err := s.Load(id)
	mustOK(t, err)
	assert.True(t, n.Restore)
	assert.Equal(t, []Location{{ID: "lkloc"}}, n.Locations, "change made under the lock is kept")
}
