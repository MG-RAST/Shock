package node

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Server-side time limits (maxTimeMS, see runFind) of the queries of the
// cache reaper, the node reaper and Delete.
const (
	// refSnapshotMaxTime bounds the reference snapshot, one query per cache
	// reaper pass, read outside any node lock.
	refSnapshotMaxTime = 8 * time.Minute
	// refCheckMaxTime bounds the fresh check (exact file.path lookups,
	// normally milliseconds). The EvictionGuard holds the node lock meanwhile,
	// and lockCopySource gives up on a locked owner after copySourceLockWait.
	refCheckMaxTime = 10 * time.Second
	// findCopiesMaxTime bounds the copies query of Delete and deleteFiles; a
	// timeout fails the delete before anything is changed.
	findCopiesMaxTime = 5 * time.Minute
	// expiredNodesMaxTime bounds the expired-node query of the node reaper.
	expiredNodesMaxTime = 5 * time.Minute
)

// runFind runs the find command cmd on the database. Collection.Find never
// sends maxTimeMS (driver v2.10 omits it for user-managed cursors), so there
// a context deadline only stops the client while the query runs on in the
// server. RunCommandCursor sends the remaining time of the context deadline
// as maxTimeMS, which for a find bounds the server time of the whole cursor
// (the find and its getMores); do not put maxTimeMS into cmd as well.
// Replaced in tests.
var runFind = func(ctx context.Context, cmd bson.D) (*mongo.Cursor, error) {
	d := db.Database()
	if d == nil {
		return nil, db.ErrNotInitialized
	}
	return d.RunCommandCursor(ctx, cmd)
}

// queryNodes runs cmd (runFind) with the time limit maxTime, on the server
// and on the client, and hands the cursor to read.
func queryNodes(maxTime time.Duration, cmd bson.D, read func(ctx context.Context, cur *mongo.Cursor) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), maxTime)
	defer cancel()
	cur, err := runFind(ctx, cmd)
	if err != nil {
		return err
	}
	defer cur.Close(context.Background())
	return read(ctx, cur)
}

// onMongo reports whether the node store is MongoDB. The in-memory stores of
// the unit tests answer the filters of the queries below through Store.Find
// instead (no hint, no time limit).
func onMongo() bool {
	_, ok := store.(mongoStore)
	return ok
}

// fileIndexHint selects the file.path_1 index.
var fileIndexHint = bson.D{{Key: "file.path", Value: 1}}

// refSnapshotFilter selects the nodes whose file.path ends in ".data". The
// regex is not anchored and gives the file.path_1 index no bounds; $gt ""
// (true for every path the regex matches) does: the index scan starts after
// the empty and missing paths (every node owning its data file stores "").
func refSnapshotFilter() db.M {
	return db.M{"file.path": db.M{"$gt": "", "$regex": `\.data$`}}
}

// refSnapshotCmd is the one query of the snapshot: covered by file.path_1
// (filter and projection use file.path only, _id is excluded, file.path is a
// single string), so the server answers from the index keys and fetches no
// document. The hint keeps the planner on that index.
func refSnapshotCmd() bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: refSnapshotFilter()},
		{Key: "projection", Value: bson.D{{Key: "file.path", Value: 1}, {Key: "_id", Value: 0}}},
		{Key: "hint", Value: fileIndexHint},
	}
}

// refCheckFilter finds the nodes other than id whose file.path is one of
// paths.
func refCheckFilter(id string, paths []string) db.M {
	return db.M{"file.path": db.M{"$in": paths}, "id": db.M{"$ne": id}}
}

// refCheckCmd is the fresh check: exact point lookups in file.path_1 (hinted,
// so the $ne on id never makes the planner scan id_1), one id at most.
func refCheckCmd(id string, paths []string) bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: refCheckFilter(id, paths)},
		{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "_id", Value: 0}}},
		{Key: "hint", Value: fileIndexHint},
		{Key: "limit", Value: 1},
		{Key: "singleBatch", Value: true},
	}
}

// findCopiesCmd is the copies query: dataReferenceQuery hinted on
// file.path_1, an index scan of the non-empty file.path keys with the regex
// applied to the keys, then a fetch of the matching documents only. Without
// the hint the server may plan it on id_1 (for the $ne) and fetch every
// document. No sort: findCopies sorts the few results itself.
func findCopiesCmd(id string) bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: dataReferenceQuery(id)},
		{Key: "hint", Value: fileIndexHint},
	}
}

// expiredNodesCmd selects the expired nodes (filter: NodeReaper.getQuery),
// hinted on expiration_1, whose bounds the filter gives; without a server-side
// sort the planner has no reason to walk created_on_1 and fetch every node.
func expiredNodesCmd(filter db.M) bson.D {
	return bson.D{
		{Key: "find", Value: "Nodes"},
		{Key: "filter", Value: filter},
		{Key: "hint", Value: bson.D{{Key: "expiration", Value: 1}}},
	}
}

// dataFileRef is the part of a node the reference queries read.
type dataFileRef struct {
	Id   string `bson:"id"`
	File struct {
		Path string `bson:"path"`
	} `bson:"file"`
}

// dbScanDataFileRefs calls add with the file.path of every node
// refSnapshotFilter selects.
func dbScanDataFileRefs(add func(path string)) error {
	if !onMongo() {
		nodes := Nodes{}
		if _, err := dbFind(refSnapshotFilter(), &nodes, "", nil); err != nil {
			return err
		}
		for _, n := range nodes {
			add(n.File.Path)
		}
		return nil
	}
	return queryNodes(refSnapshotMaxTime, refSnapshotCmd(), func(ctx context.Context, cur *mongo.Cursor) error {
		for cur.Next(ctx) {
			var d dataFileRef
			if err := cur.Decode(&d); err != nil {
				return err
			}
			add(d.File.Path)
		}
		return cur.Err()
	})
}

// dbFindDataFileRef reports whether a node other than id has one of paths as
// its file.path.
func dbFindDataFileRef(id string, paths []string) (found bool, err error) {
	if !onMongo() {
		nodes := Nodes{}
		_, err = dbFind(refCheckFilter(id, paths), &nodes, "", nil)
		return len(nodes) != 0, err
	}
	err = queryNodes(refCheckMaxTime, refCheckCmd(id, paths), func(ctx context.Context, cur *mongo.Cursor) error {
		found = cur.Next(ctx)
		return cur.Err()
	})
	return found && err == nil, err
}

// Seams for the unit tests: the two queries of the reference snapshot.
var (
	scanDataFileRefs = dbScanDataFileRefs
	findDataFileRef  = dbFindDataFileRef
)

// sortByCreated sorts nodes by created_on, oldest first, as the server-side
// sort of dbFind did (a missing created_on decodes as the zero time and sorts
// first, as MongoDB sorts a missing field first). Nodes with the same
// created_on keep the order the server returned them in.
func sortByCreated(nodes Nodes) {
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].CreatedOn.Before(nodes[j].CreatedOn) })
}

// findCopies returns the nodes other than id whose file.path names the data
// file of id (findCopiesCmd), oldest first (sortByCreated); nothing but an
// error if the query fails or runs out of findCopiesMaxTime.
func findCopies(id string) (copies Nodes, err error) {
	copies = Nodes{}
	if !onMongo() {
		_, err = dbFind(dataReferenceQuery(id), &copies, "", nil)
	} else {
		err = queryNodes(findCopiesMaxTime, findCopiesCmd(id), func(ctx context.Context, cur *mongo.Cursor) error {
			return cur.All(ctx, &copies)
		})
		copies.DBInit()
	}
	if err != nil {
		return nil, err
	}
	sortByCreated(copies)
	return copies, nil
}

// findExpiredNodes returns the nodes filter (NodeReaper.getQuery) selects,
// with expiredNodesCmd, oldest first (sortByCreated).
func findExpiredNodes(filter db.M) (nodes Nodes, err error) {
	nodes = Nodes{}
	if !onMongo() {
		_, err = dbFind(filter, &nodes, "", nil)
	} else {
		err = queryNodes(expiredNodesMaxTime, expiredNodesCmd(filter), func(ctx context.Context, cur *mongo.Cursor) error {
			return cur.All(ctx, &nodes)
		})
		nodes.DBInit()
	}
	if err != nil {
		return nil, err
	}
	sortByCreated(nodes)
	return nodes, nil
}

// dataReferences returns the other nodes whose file.path names the data file
// of node (copy and subset nodes), oldest first (findCopies). When the query
// fails, also on a timeout, the error says that nothing was changed.
func (node *Node) dataReferences(fn string) (refs Nodes, err error) {
	if refs, err = findCopies(node.Id); err != nil {
		return nil, fmt.Errorf("(Node->%s) node %s left unchanged: cannot look up the nodes that use its data file: %s", fn, node.Id, err.Error())
	}
	return refs, nil
}
