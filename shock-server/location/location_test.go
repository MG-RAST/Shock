package location

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
)

// dbReady is true when SHOCK_TEST_MONGO names a MongoDB host for the
// database-backed tests; otherwise those tests are skipped.
var dbReady bool

func TestMain(m *testing.M) {
	if host := os.Getenv("SHOCK_TEST_MONGO"); host != "" {
		conf.MONGODB_HOSTS = host
		conf.MONGODB_DATABASE = "shock_location_unit_test"
		if err := db.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "db.Initialize:", err)
			os.Exit(1)
		}
		dbReady = true
	}
	code := m.Run()
	if dbReady {
		db.Drop()
	}
	os.Exit(code)
}

// walkValues calls f for every leaf value in a query document.
func walkValues(v any, f func(any)) {
	switch x := v.(type) {
	case db.M:
		for _, e := range x {
			walkValues(e, f)
		}
	case []db.M:
		for _, e := range x {
			walkValues(e, f)
		}
	default:
		f(x)
	}
}

func TestQueriesUseBooleansAndLocationID(t *testing.T) {
	queries := map[string]db.M{
		"missing":  missingQuery("S3", 7),
		"present":  presentQuery("S3"),
		"inflight": inflightQuery("S3", 7),
		"restore":  restoreQuery(),
	}
	for name, q := range queries {
		walkValues(q, func(v any) {
			s, ok := v.(string)
			if !ok {
				return
			}
			if s == "true" || s == "false" {
				t.Errorf("%s: string %q used where a boolean is expected: %v", name, s, q)
			}
			if s != "S3" {
				t.Errorf("%s: unexpected string value %q (only the location id is expected): %v", name, s, q)
			}
		})
	}
}

func TestMissingQuery(t *testing.T) {
	want := db.M{"$and": []db.M{
		{"$or": []db.M{
			{"locations": db.M{"$elemMatch": db.M{"id": "tsm", "stored": db.M{"$ne": true}}}},
			{"locations.id": db.M{"$ne": "tsm"}},
			{"locations": db.M{"$exists": false}},
		}},
		{"priority": db.M{"$gte": 3}},
	}}
	if got := missingQuery("tsm", 3); !reflect.DeepEqual(got, want) {
		t.Errorf("missingQuery:\n got %v\nwant %v", got, want)
	}
}

func TestPresentQuery(t *testing.T) {
	want := db.M{"locations": db.M{"$elemMatch": db.M{"id": "tsm", "stored": true}}}
	if got := presentQuery("tsm"); !reflect.DeepEqual(got, want) {
		t.Errorf("presentQuery:\n got %v\nwant %v", got, want)
	}
}

func TestInflightQuery(t *testing.T) {
	want := db.M{"$and": []db.M{
		{"locations": db.M{"$elemMatch": db.M{"id": "tsm", "stored": db.M{"$ne": true}}}},
		{"priority": db.M{"$gte": 3}},
	}}
	if got := inflightQuery("tsm", 3); !reflect.DeepEqual(got, want) {
		t.Errorf("inflightQuery:\n got %v\nwant %v", got, want)
	}
}

func TestRestoreQuery(t *testing.T) {
	want := db.M{"restore": true}
	if got := restoreQuery(); !reflect.DeepEqual(got, want) {
		t.Errorf("restoreQuery:\n got %v\nwant %v", got, want)
	}
}

// TestLocationQueriesAgainstMongo runs the filters against raw node documents
// in the shapes the server writes (Location.Stored is omitted when false) and
// in the legacy shape with an explicit stored:false.
func TestLocationQueriesAgainstMongo(t *testing.T) {
	if !dbReady {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	const loc, other = "LOC", "OTHER"
	const prefix = "loc-query-"
	docs := []db.M{
		{"id": prefix + "none", "priority": 5},
		{"id": prefix + "null", "priority": 5, "locations": nil},
		{"id": prefix + "empty", "priority": 5, "locations": []db.M{}},
		{"id": prefix + "other", "priority": 5, "locations": []db.M{{"id": other, "stored": true}}},
		{"id": prefix + "anltsm", "priority": 5, "locations": []db.M{{"id": "anltsm"}}},
		{"id": prefix + "inflight", "priority": 5, "locations": []db.M{{"id": loc}}},
		{"id": prefix + "inflight-legacy", "priority": 5, "locations": []db.M{{"id": loc, "stored": false}}},
		{"id": prefix + "stored", "priority": 5, "locations": []db.M{{"id": loc, "stored": true}}},
		{"id": prefix + "stored-other-inflight", "priority": 5, "locations": []db.M{{"id": other}, {"id": loc, "stored": true}}},
		{"id": prefix + "lowprio", "priority": 1},
		{"id": prefix + "lowprio-inflight", "priority": 1, "locations": []db.M{{"id": loc}}},
		{"id": prefix + "restore", "priority": 5, "restore": true, "locations": []db.M{{"id": loc, "stored": true}}},
	}
	ctx, cancel := db.Ctx()
	defer cancel()
	coll := db.Collection("Nodes")
	cleanup := func() {
		coll.DeleteMany(ctx, db.M{"id": db.M{"$regex": "^" + prefix}})
	}
	cleanup()
	defer cleanup()
	for _, d := range docs {
		if _, err := coll.InsertOne(ctx, d); err != nil {
			t.Fatalf("insert %v: %v", d["id"], err)
		}
	}

	ids := func(q db.M) []string {
		t.Helper()
		nodes := node.Nodes{}
		if err := nodes.GetAll(db.M{"$and": []db.M{q, {"id": db.M{"$regex": "^" + prefix}}}}); err != nil {
			t.Fatalf("GetAll %v: %v", q, err)
		}
		out := []string{}
		for _, n := range nodes {
			out = append(out, strings.TrimPrefix(n.Id, prefix))
		}
		sort.Strings(out)
		return out
	}
	sorted := func(s ...string) []string { sort.Strings(s); return s }

	cases := []struct {
		name string
		q    db.M
		want []string
	}{
		{"missing", missingQuery(loc, 3), sorted("none", "null", "empty", "other", "anltsm", "inflight", "inflight-legacy")},
		{"present", presentQuery(loc), sorted("stored", "stored-other-inflight", "restore")},
		{"inflight", inflightQuery(loc, 3), sorted("inflight", "inflight-legacy")},
		{"restore", restoreQuery(), []string{"restore"}},
	}
	for _, c := range cases {
		if got := ids(c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.name, got, c.want)
		}
	}
}
