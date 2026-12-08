package node

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// sentFind is a find command as runFind got it, with the time left until the
// deadline of its context.
type sentFind struct {
	cmd  bson.D
	left time.Duration
}

// useFakeFind puts the MongoDB store back (so the queries take the MongoDB
// path) and replaces runFind: it records each command and answers with docs
// (or err).
func useFakeFind(t *testing.T, docs func(cmd bson.D) []any, err error) *[]sentFind {
	t.Helper()
	prevStore, prevRun := store, runFind
	t.Cleanup(func() { store, runFind = prevStore, prevRun })
	store = mongoStore{}
	sent := &[]sentFind{}
	runFind = func(ctx context.Context, cmd bson.D) (*mongo.Cursor, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Errorf("%v sent without a deadline", cmd)
		}
		*sent = append(*sent, sentFind{cmd, time.Until(dl)})
		if err != nil {
			return nil, err
		}
		return mongo.NewCursorFromDocuments(docs(cmd), nil, nil)
	}
	return sent
}

// The queries as sent: the find command (filter, projection, hint, limit; no
// sort, no maxTimeMS of their own) and the context deadline, which
// RunCommandCursor sends as maxTimeMS (proven against mongod by the
// integration test TestCsnReferenceQueriesSendMaxTimeMS).
func TestRefQueryCommands(t *testing.T) {
	id := uid("query")
	paths := []string{"/a/" + id + ".data", "/b/" + id + ".data"}
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	sent := useFakeFind(t, func(cmd bson.D) []any {
		switch {
		case len(cmd) > 2 && cmd[2].Key == "projection" && cmd[1].Value.(db.M)["id"] == nil: // snapshot
			return []any{bson.D{{Key: "file", Value: bson.D{{Key: "path", Value: layout(dpoolRoot, id)}}}}}
		case len(cmd) > 2 && cmd[2].Key == "projection": // fresh check
			return []any{bson.D{{Key: "id", Value: uid("query-copy")}}}
		}
		return []any{ // copies, expired nodes: returned newest first
			bson.D{{Key: "id", Value: "n2"}, {Key: "created_on", Value: t0.Add(time.Hour)}},
			bson.D{{Key: "id", Value: "n1"}, {Key: "created_on", Value: t0}},
		}
	}, nil)

	var seen []string
	assert.NoError(t, dbScanDataFileRefs(func(p string) { seen = append(seen, p) }))
	assert.Equal(t, []string{layout(dpoolRoot, id)}, seen)
	found, err := dbFindDataFileRef(id, paths)
	assert.True(t, found)
	assert.NoError(t, err)
	copies, err := findCopies(id)
	assert.NoError(t, err)
	assert.Equal(t, "n1,n2", copyIDs(copies), "oldest first")
	expiredFilter := (&NodeReaper{}).getQuery()
	expired, err := findExpiredNodes(expiredFilter)
	assert.NoError(t, err)
	assert.Equal(t, "n1,n2", copyIDs(expired), "oldest first")

	fileHint := bson.D{{Key: "file.path", Value: 1}}
	want := []struct {
		name string
		cmd  bson.D
		max  time.Duration
	}{
		// covered: only file.path is read, _id excluded, hinted on file.path_1
		{"snapshot", bson.D{{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: db.M{"file.path": db.M{"$gt": "", "$regex": `\.data$`}}},
			{Key: "projection", Value: bson.D{{Key: "file.path", Value: 1}, {Key: "_id", Value: 0}}},
			{Key: "hint", Value: fileHint}}, refSnapshotMaxTime},
		{"fresh check", bson.D{{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: db.M{"file.path": db.M{"$in": paths}, "id": db.M{"$ne": id}}},
			{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "_id", Value: 0}}},
			{Key: "hint", Value: fileHint}, {Key: "limit", Value: 1}, {Key: "singleBatch", Value: true}}, refCheckMaxTime},
		// whole nodes (the hand-over uses them), sorted by findCopies, not by the server
		{"copies", bson.D{{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: db.M{"file.path": db.M{"$gt": "", "$regex": "/" + regexp.QuoteMeta(id+".data") + "$"}, "id": db.M{"$ne": id}}},
			{Key: "hint", Value: fileHint}}, findCopiesMaxTime},
		{"expired nodes", bson.D{{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: expiredFilter},
			{Key: "hint", Value: bson.D{{Key: "expiration", Value: 1}}}}, expiredNodesMaxTime},
	}
	if assert.Len(t, *sent, len(want)) {
		for i, w := range want {
			got := (*sent)[i]
			assert.Equal(t, w.cmd, got.cmd, w.name)
			assert.InDelta(t, float64(w.max), float64(got.left), float64(5*time.Second), "%s: deadline %s, want %s", w.name, got.left, w.max)
		}
	}
	assert.Equal(t, 8*time.Minute, refSnapshotMaxTime)
	assert.Equal(t, 10*time.Second, refCheckMaxTime)
	assert.Equal(t, 5*time.Minute, findCopiesMaxTime)
	assert.Equal(t, 5*time.Minute, expiredNodesMaxTime)

	// the copies regex: a suffix "/<id>.data"; every path it matches is > ""
	// (the $gt bound loses none)
	rx := regexp.MustCompile(dataReferenceQuery(id)["file.path"].(db.M)["$regex"].(string))
	for p, want := range map[string]bool{layout(dpoolRoot, id): true, "/x/" + id + ".data": true, "/" + id + ".data": true,
		id + ".data": false, "/x/x" + id + ".data": false, layout(dpoolRoot, id) + ".bak": false, layout(dpoolRoot, uid("query-other")): false} {
		assert.Equal(t, want, rx.MatchString(p), p)
	}
	rx = regexp.MustCompile(refSnapshotFilter()["file.path"].(db.M)["$regex"].(string))
	for p, want := range map[string]bool{layout(dpoolRoot, id): true, "/x/sample.data": true, "/x/a.data.bak": false, "/x/adata": false} {
		assert.Equal(t, want, rx.MatchString(p), p)
	}
}

// A fresh check without a match finds nothing; failed queries return their
// error, and Delete's copies lookup says that nothing was changed.
func TestRefQueryErrors(t *testing.T) {
	useFakeFind(t, func(bson.D) []any { return nil }, nil)
	found, err := dbFindDataFileRef(uid("q"), []string{"/x"})
	assert.False(t, found)
	assert.NoError(t, err)

	useFakeFind(t, nil, errors.New("operation exceeded time limit"))
	assert.ErrorContains(t, dbScanDataFileRefs(func(string) { t.Error("path added") }), "operation exceeded time limit")
	found, err = dbFindDataFileRef(uid("q"), []string{"/x"})
	assert.False(t, found)
	assert.Error(t, err)
	_, err = findExpiredNodes((&NodeReaper{}).getQuery())
	assert.Error(t, err)
	n := &Node{Id: uid("q")}
	refs, err := n.dataReferences("Delete")
	assert.Nil(t, refs)
	assert.EqualError(t, err, "(Node->Delete) node "+n.Id+" left unchanged: cannot look up the nodes that use its data file: operation exceeded time limit")
}

// findCopies returns the copies oldest first (created_on; a missing one
// first; ties in the order the query returned them, also more of them than
// sort.Slice's insertion-sort cutoff of 12, where an unstable sort reorders)
func TestFindCopiesCreatedOnOrder(t *testing.T) {
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	var docs []any
	at := func(id string, created time.Time) {
		d := bson.D{{Key: "id", Value: id}}
		if !created.IsZero() {
			d = append(d, bson.E{Key: "created_on", Value: created})
		}
		docs = append(docs, d)
	}
	at("late", t0.Add(2*time.Hour))
	at("first-tie", t0)
	at("none", time.Time{}) // no created_on
	at("second-tie", t0)
	var tied []string
	for i := 0; i < 20; i++ {
		id := "tied-" + string(rune('a'+i))
		at(id, t0.Add(time.Hour))
		tied = append(tied, id)
	}
	useFakeFind(t, func(bson.D) []any { return docs }, nil)
	copies, err := findCopies(uid("order"))
	assert.NoError(t, err)
	want := append(append([]string{"none", "first-tie", "second-tie"}, tied...), "late")
	assert.Equal(t, strings.Join(want, ","), copyIDs(copies))
}

// copyIDs lists the ids of nodes, comma separated.
func copyIDs(nodes Nodes) string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.Id)
	}
	return strings.Join(ids, ",")
}
