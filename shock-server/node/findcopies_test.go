package node

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"gopkg.in/mgo.v2"
)

// findCopies returns the copies oldest first (created_on, a missing one first, ties in the order the
// query returned them), as dbFind's server-side sort did; and nothing but an error if the query fails
func TestFindCopiesCreatedOnOrder(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	own := Node{Id: testUUID}
	own.File.Path = layout(dpoolRoot, testUUID) // the node's own legacy path: not a copy ($ne)
	a := f.add(own)
	at := func(id string, created time.Time) {
		n := copyOf(id, testUUID)
		n.CreatedOn = created
		f.add(n)
	}
	at(refID(1), t0.Add(2*time.Hour))
	at(refID(2), t0)
	at(refID(3), time.Time{}) // no created_on
	at(refID(4), t0)          // same created_on as refID(2), returned after it
	f.add(Node{Id: refID(5)}) // owns its data file: file.path ""
	copies, err := a.findCopies("test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := copyIDs(copies), strings.Join([]string{refID(3), refID(2), refID(4), refID(1)}, ","); got != want {
		t.Errorf("copies %s, want %s", got, want)
	}

	// many ties: more than sort.Slice's insertion-sort cutoff (12), so an unstable sort would reorder them
	var tied []string
	for i := 10; i < 30; i++ {
		at(refID(i), t0.Add(time.Hour))
		tied = append(tied, refID(i))
	}
	copies, err = a.findCopies("test")
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{refID(3), refID(2), refID(4)}, tied...), refID(1))
	if got := copyIDs(copies); got != strings.Join(want, ",") {
		t.Errorf("copies %s, want %s", got, strings.Join(want, ","))
	}

	f.findErr = errors.New("operation exceeded time limit")
	copies, err = a.findCopies("Node->Delete")
	if copies != nil {
		t.Errorf("copies %v returned with the error", copyIDs(copies))
	}
	wantErr(t, "findCopies", err, "(Node->Delete) cannot check which nodes use the data file of "+testUUID+" (file.path query): operation exceeded time limit; nothing was changed")
}

// the hand-over gives the data file to the oldest copy with a file (created_on), not the first one
// the query returns
func TestDeleteHandsOverToOldestCopy(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	masterLayout(t, testUUID, "a data")
	newer := withFile(copyOf(copyUUID, testUUID))
	newer.CreatedOn = time.Now()
	f.add(newer) // returned first
	older := withFile(copyOf(copy2UUID, testUUID))
	older.CreatedOn = newer.CreatedOn.Add(-time.Hour)
	f.add(older)
	deleted, err := a.Delete()
	if err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	if n, _ := f.node(copy2UUID); n.File.Path != "" {
		t.Errorf("older copy %s: file.path %q, want it the new owner", copy2UUID, n.File.Path)
	}
	if n, _ := f.node(copyUUID); n.File.Path != dataFile(copy2UUID) {
		t.Errorf("newer copy %s: file.path %q, want %q", copyUUID, n.File.Path, dataFile(copy2UUID))
	}
	if content(dataFile(copy2UUID)) != "a data" {
		t.Errorf("data file of %s: %q", copy2UUID, content(dataFile(copy2UUID)))
	}
}

// a node that is a part of a virtual node is not deleted (NodeReferenced), before the copies query
// and without any change; an error of the virtual-parts query is reported the same way
func TestDeleteRefusedWhenVirtualPart(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	f := newFakeDB(t)
	a := f.add(Node{Id: testUUID})
	f.add(copyOf(copyUUID, testUUID))
	masterLayout(t, testUUID, "a data")
	copiesQueries := 0
	f.findHook = func() { copiesQueries++ }
	var asked []string
	findVirtualRefs = func(id string) (bool, error) { asked = append(asked, id); return true, nil }
	deleted, err := a.Delete()
	if deleted || err == nil || err.Error() != e.NodeReferenced {
		t.Fatalf("Delete = %v, %v; want false, %q", deleted, err, e.NodeReferenced)
	}
	findVirtualRefs = func(id string) (bool, error) {
		asked = append(asked, id)
		return false, errors.New("operation exceeded time limit")
	}
	deleted, err = a.Delete()
	if deleted {
		t.Fatal("deleted")
	}
	wantErr(t, "Delete", err, "(Node->Delete) cannot check which virtual nodes use "+testUUID+": operation exceeded time limit; nothing was changed")
	if strings.Join(asked, ",") != testUUID+","+testUUID || copiesQueries != 0 {
		t.Errorf("virtual-parts checks %v, %d copies queries; want 2 for %s, none", asked, copiesQueries, testUUID)
	}
	if len(f.opened)+len(f.saves)+len(f.deleted) != 0 {
		t.Errorf("opened %v saves %v deleted %v", f.opened, f.saves, f.deleted)
	}
	if _, ok := f.node(testUUID); !ok || content(dataFile(testUUID)) != "a data" {
		t.Error("node or data file changed")
	}
}

// dbFindVirtualRefs maps the result of its One query: found, mgo.ErrNotFound (none, no error), or
// another error (unknown)
func TestOneFound(t *testing.T) {
	timeout := errors.New("operation exceeded time limit")
	for _, c := range []struct {
		in    error
		found bool
		err   error
	}{{nil, true, nil}, {mgo.ErrNotFound, false, nil}, {timeout, false, timeout}} {
		if found, err := oneFound(c.in); found != c.found || err != c.err {
			t.Errorf("oneFound(%v) = %v, %v; want %v, %v", c.in, found, err, c.found, c.err)
		}
	}
}
