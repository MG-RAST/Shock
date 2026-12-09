package integration_test

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

// virtualACLCreate POSTs /node as the given user and registers cleanup if a node was created.
func virtualACLCreate(t *testing.T, auth string, fields [][2]string) nodesB4Reply {
	t.Helper()
	rep := nodesB4Do(t, "POST", "/node", auth, fields, nil)
	if rep.Status == http.StatusOK {
		cleanupNode(t, auth, nodesB4ID(t, rep))
	}
	return rep
}

// virtualACLCount counts the nodes tagged with tag that auth can see.
func virtualACLCount(t *testing.T, auth, tag string) string {
	t.Helper()
	rep := nodesB4Do(t, "GET", "/node?query&b4q="+url.QueryEscape(tag), auth, nil, nil)
	assert.Equal(t, http.StatusOK, rep.Status)
	var env map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(rep.Body, &env))
	return string(env["total_count"])
}

func virtualACLDownload(t *testing.T, auth, id string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+id+"?download", auth, nil, "")
	defer resp.Body.Close()
	b, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading download: %v", err)
	}
	return resp.StatusCode, b
}

func virtualACLSetRead(t *testing.T, method, id, users string) {
	t.Helper()
	rep := nodesB4Do(t, method, "/node/"+id+"/acl/read?users="+users, user1Auth, nil, nil)
	if rep.Status != http.StatusOK {
		t.Fatalf("%s read acl on %s: status %d errors %v", method, id, rep.Status, rep.Errors)
	}
}

// A virtual node may only be built from sources the caller may read.
func TestVirtualNodeSourceReadRights(t *testing.T) {
	private := []byte("user1 private data\n")
	src := nodesB4Upload(t, "private.txt", private) // owned by user1, read ACL = user1 only
	own := createNodeWithFile(t, user2Auth, "own.txt", []byte("user2 data\n"))
	cleanupNode(t, user2Auth, own)

	// precondition: user2 and anonymous cannot read the source
	assert.Equal(t, http.StatusUnauthorized, nodesB4Do(t, "GET", "/node/"+src, user2Auth, nil, nil).Status)
	assert.Equal(t, http.StatusUnauthorized, nodesB4Do(t, "GET", "/node/"+src, "", nil, nil).Status)

	t.Run("create_over_unreadable_source", func(t *testing.T) {
		for _, source := range []string{src, own + "," + src} {
			tag := nodesB4Tag(t)
			rep := virtualACLCreate(t, user2Auth, [][2]string{{"type", "virtual"}, {"source", source}, {"attributes_str", fmt.Sprintf(`{"b4q":%q}`, tag)}})
			assert.Equal(t, http.StatusUnauthorized, rep.HTTP, source)
			assert.Equal(t, http.StatusUnauthorized, rep.Status, source)
			assert.Equal(t, []string{"User Unauthorized"}, rep.Errors, source)
			// nothing is stored
			assert.Equal(t, "0", virtualACLCount(t, user2Auth, tag), source)
			assert.Equal(t, "0", virtualACLCount(t, adminAuth, tag), source)
		}
	})

	t.Run("put_over_unreadable_source", func(t *testing.T) {
		id := createEmptyNode(t, user2Auth)
		cleanupNode(t, user2Auth, id)
		before := nodesB4Do(t, "GET", "/node/"+id, user2Auth, nil, nil)
		p := nodesB4Do(t, "PUT", "/node/"+id, user2Auth, [][2]string{{"type", "virtual"}, {"source", src}}, nil)
		assert.Equal(t, http.StatusUnauthorized, p.HTTP)
		assert.Equal(t, http.StatusUnauthorized, p.Status)
		assert.Equal(t, []string{"User Unauthorized"}, p.Errors)
		after := nodesB4Do(t, "GET", "/node/"+id, user2Auth, nil, nil)
		assert.Equal(t, string(before.Raw), string(after.Raw))
	})

	t.Run("own_sources", func(t *testing.T) {
		rep := virtualACLCreate(t, user2Auth, [][2]string{{"type", "virtual"}, {"source", own}})
		assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	})

	t.Run("admin", func(t *testing.T) {
		rep := virtualACLCreate(t, adminAuth, [][2]string{{"type", "virtual"}, {"source", src}})
		assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	})

	t.Run("public_read_source", func(t *testing.T) {
		pub := nodesB4Upload(t, "public.txt", []byte("public data\n"))
		assert.Equal(t, http.StatusOK, nodesB4Do(t, "PUT", "/node/"+pub+"/acl/public_read", user1Auth, nil, nil).Status)
		rep := virtualACLCreate(t, user2Auth, [][2]string{{"type", "virtual"}, {"source", pub}})
		assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
		code, body := virtualACLDownload(t, user2Auth, nodesB4ID(t, rep))
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, []byte("public data\n"), body)
	})

	t.Run("granted_then_revoked", func(t *testing.T) {
		shared := nodesB4Upload(t, "shared.txt", private)
		virtualACLSetRead(t, "PUT", shared, user2UUID)

		rep := virtualACLCreate(t, user2Auth, [][2]string{{"type", "virtual"}, {"source", own + "," + shared}})
		if !assert.Equal(t, http.StatusOK, rep.Status, rep.Errors) {
			return
		}
		vid := nodesB4ID(t, rep)
		code, body := virtualACLDownload(t, user2Auth, vid)
		assert.Equal(t, http.StatusOK, code)
		assert.Contains(t, string(body), string(private))

		// once user2 loses read access to a source, the virtual node's data is no longer served
		virtualACLSetRead(t, "DELETE", shared, user2UUID)
		code, body = virtualACLDownload(t, user2Auth, vid)
		assert.Equal(t, http.StatusUnauthorized, code)
		assert.NotContains(t, string(body), string(private))
		for _, q := range []string{"?download_raw", "?download_url"} {
			r := nodesB4Do(t, "GET", "/node/"+vid+q, user2Auth, nil, nil)
			assert.Equal(t, http.StatusUnauthorized, r.Status, q)
		}
		r := nodesB4Do(t, "POST", "/node", user2Auth, [][2]string{{"download_url", "1"}, {"ids", vid}}, nil)
		assert.Equal(t, http.StatusUnauthorized, r.Status)
		// the node's metadata is still visible to its owner
		assert.Equal(t, http.StatusOK, nodesB4Do(t, "GET", "/node/"+vid, user2Auth, nil, nil).Status)
		// the admin can still download it
		code, _ = virtualACLDownload(t, adminAuth, vid)
		assert.Equal(t, http.StatusOK, code)
	})
}
