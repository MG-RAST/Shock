package integration_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// pullSetFilePath sets file.path of node id directly in MongoDB, as nodes
// written by the 2021 servers have it.
func pullSetFilePath(t *testing.T, id, p string) {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := db.Collection("Nodes").UpdateOne(ctx, db.M{"id": id}, db.M{"$set": db.M{"file.path": p}})
	if !assert.NoError(t, err) || !assert.EqualValues(t, 1, res.MatchedCount) {
		t.FailNow()
	}
}

// pullStoredFilePath reads file.path of node id from MongoDB.
func pullStoredFilePath(t *testing.T, id string) string {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	var doc struct {
		File struct {
			Path string `bson:"path"`
		} `bson:"file"`
	}
	if !assert.NoError(t, db.Collection("Nodes").FindOne(ctx, db.M{"id": id}).Decode(&doc)) {
		t.FailNow()
	}
	return doc.File.Path
}

// A copy node whose stored file.path is an absolute path under an old data
// root (/dpool/..., /boristore/...) ending in aa/bb/cc/<owner>/<owner>.data
// downloads the owner's data file (it was a 500). The stored value stays.
func TestPullLegacyAbsolutePathDownloads(t *testing.T) {
	content := []byte(fmt.Sprintf("legacy copy content for %s", t.Name()))
	owner := createNodeWithFile(t, user1Auth, "owner.txt", content)
	cleanupNode(t, user1Auth, owner)

	for _, root := range []string{"/dpool/mgrast/shock/data", "/boristore/shock/data"} {
		t.Run(root, func(t *testing.T) {
			sr := nioForm(t, "POST", "/node", user1Auth, map[string]string{"copy_data": owner})
			if !assert.Equal(t, http.StatusOK, sr.Status, "POST copy_data: %v", sr.Error) {
				t.FailNow()
			}
			cp := parseNodeData(t, sr).Id
			cleanupNode(t, user1Auth, cp)

			legacy := fmt.Sprintf("%s/%s/%s/%s/%s/%s.data", root, owner[0:2], owner[2:4], owner[4:6], owner, owner)
			pullSetFilePath(t, cp, legacy)

			code, body := download(t, user1Auth, cp)
			assert.Equal(t, http.StatusOK, code, "body: %s", body)
			assert.Equal(t, content, body)
			assert.Equal(t, legacy, pullStoredFilePath(t, cp), "file.path not rewritten")

			// the owner is unaffected
			code, body = download(t, user1Auth, owner)
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, content, body)
		})
	}
}
