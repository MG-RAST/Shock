package integration_test

// POST /node unpack_node=<id> creates nodes from the files of an archive node;
// the caller must be able to read the archive node.

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// unpackTar returns a tar archive holding the given files.
func unpackTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		qaclB4R.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		qaclB4R.NoError(t, err)
	}
	qaclB4R.NoError(t, tw.Close())
	return buf.Bytes()
}

// unpackArchive creates a private tar archive node owned by auth.
func unpackArchive(t *testing.T, auth string) string {
	t.Helper()
	data := unpackTar(t, map[string]string{"a.txt": "file a\n", "b.txt": "file b\n"})
	rep := nodesB4Do(t, "POST", "/node", auth, nil, []nodesB4File{{Field: "upload", Filename: "arch.tar", Content: data}})
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	id := nodesB4ID(t, rep)
	cleanupNode(t, adminAuth, id)
	return id
}

// unpack posts unpack_node for archiveId with extra fields and returns the
// reply and the ids of the created nodes (registered for cleanup).
func unpack(t *testing.T, auth, archiveId string, extra ...[2]string) (nodesB4Reply, []string) {
	t.Helper()
	fields := append([][2]string{{"unpack_node", archiveId}, {"archive_format", "tar"}}, extra...)
	rep := nodesB4Do(t, "POST", "/node", auth, fields, nil)
	var ids []string
	if rep.Status == http.StatusOK {
		var nodes []struct {
			Id string `json:"id"`
		}
		qaclB4R.NoError(t, json.Unmarshal(rep.Raw, &nodes))
		for _, n := range nodes {
			cleanupNode(t, adminAuth, n.Id)
			ids = append(ids, n.Id)
		}
	}
	return rep, ids
}

func TestUnpackRequiresArchiveRead(t *testing.T) {
	archive := unpackArchive(t, user1Auth)

	// another user cannot unpack a private archive
	attr, tag := delegateTag(t)
	rep, _ := unpack(t, user2Auth, archive, attr)
	assert.Equal(t, http.StatusUnauthorized, rep.Status, rep.Errors)
	assert.Equal(t, int64(0), delegateCountTagged(t, tag))

	// the owner can
	attr, tag = delegateTag(t)
	rep, ids := unpack(t, user1Auth, archive, attr)
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Len(t, ids, 2)
	assert.Equal(t, int64(2), delegateCountTagged(t, tag))
	for _, id := range ids {
		assert.Equal(t, user1UUID, delegateAcl(t, id, user1Auth).Owner)
	}

	// so can an admin
	attr, tag = delegateTag(t)
	rep, ids = unpack(t, adminAuth, archive, attr)
	assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Len(t, ids, 2)

	// a user in the read ACL can
	sr := parseStandardResponse(t, doRequest(t, "PUT", "/node/"+archive+"/acl/read?users=test_user2", user1Auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	rep, ids = unpack(t, user2Auth, archive)
	assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	for _, id := range ids {
		assert.Equal(t, user2UUID, delegateAcl(t, id, user2Auth).Owner)
	}
	sr = parseStandardResponse(t, doRequest(t, "DELETE", "/node/"+archive+"/acl/read?users=test_user2", user1Auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	rep, _ = unpack(t, user2Auth, archive)
	assert.Equal(t, http.StatusUnauthorized, rep.Status, rep.Errors)

	// a publicly readable archive can be unpacked by anyone allowed to create nodes
	sr = parseStandardResponse(t, doRequest(t, "PUT", "/node/"+archive+"/acl/public_read", user1Auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	rep, ids = unpack(t, user2Auth, archive)
	assert.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Len(t, ids, 2)
}

func TestUnpackDelegateNeedsArchiveRead(t *testing.T) {
	delUUID, delAuth := delegateUser(t)
	archive := unpackArchive(t, user1Auth)

	// naming the archive owner as owner does not give the delegate read access
	attr, tag := delegateTag(t)
	rep, _ := unpack(t, delAuth, archive, [2]string{"owner", "test_user1"}, attr)
	assert.Equal(t, http.StatusUnauthorized, rep.Status, rep.Errors)
	assert.Equal(t, int64(0), delegateCountTagged(t, tag))

	// with read on the archive the delegate can unpack it for the owner
	sr := parseStandardResponse(t, doRequest(t, "PUT", "/node/"+archive+"/acl/read?users="+delegateName, user1Auth, nil, ""))
	qaclB4R.Equal(t, http.StatusOK, sr.Status, sr.Error)
	rep, ids := unpack(t, delAuth, archive, [2]string{"owner", "test_user1"})
	qaclB4R.Equal(t, http.StatusOK, rep.Status, rep.Errors)
	assert.Len(t, ids, 2)
	for _, id := range ids {
		delegateAssertOwned(t, id, user1UUID, user1Auth, delUUID, delAuth)
	}
}
