package integration_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// queryLocation returns the ids of the nodes listed by GET /location/{loc}/{function}.
func queryLocation(t *testing.T, loc, function string) map[string]bool {
	t.Helper()
	resp := doRequest(t, "GET", "/location/"+loc+"/"+function, adminAuth, nil, "")
	sr := parseStandardResponse(t, resp)
	if sr.Status != http.StatusOK {
		t.Fatalf("GET /location/%s/%s: status %d, errors %v", loc, function, sr.Status, sr.Error)
	}
	var nodes []nodeData
	if err := json.Unmarshal(sr.Data, &nodes); err != nil {
		t.Fatalf("decoding /location/%s/%s: %v", loc, function, err)
	}
	ids := map[string]bool{}
	for _, n := range nodes {
		ids[n.Id] = true
	}
	return ids
}

// TestLocationQueries checks /location/{loc}/{missing,present,inflight,restore}
// against nodes in each state for one configured location.
func TestLocationQueries(t *testing.T) {
	loc := ""
	for _, id := range []string{"tsm", "S3"} {
		resp := doRequest(t, "GET", "/location/"+id+"/info", adminAuth, nil, "")
		if sr := parseStandardResponse(t, resp); sr.Status == http.StatusOK {
			loc = id
			break
		}
	}
	if loc == "" {
		t.Skip("skipping: server has no tsm or S3 location configured")
	}

	setLocation := func(nid, body string) {
		t.Helper()
		resp := doRequest(t, "POST", "/node/"+nid+"/locations/", adminAuth, strings.NewReader(body), "application/json")
		if sr := parseStandardResponse(t, resp); sr.Status != http.StatusOK {
			t.Fatalf("POST location %s on %s: status %d, errors %v", body, nid, sr.Status, sr.Error)
		}
	}

	none := createEmptyNode(t, user1Auth)
	stored := createEmptyNode(t, user1Auth)
	setLocation(stored, `{"id":"`+loc+`","stored":true}`)
	inflight := createEmptyNode(t, user1Auth)
	setLocation(inflight, `{"id":"`+loc+`","stored":false}`)
	other := createEmptyNode(t, user1Auth)
	setLocation(other, `{"id":"other_location","stored":true}`)
	restore := createEmptyNode(t, user1Auth)
	resp := doRequest(t, "POST", "/node/"+restore+"/restore/true", adminAuth, nil, "")
	if sr := parseStandardResponse(t, resp); sr.Status != http.StatusOK {
		t.Fatalf("POST restore on %s: status %d, errors %v", restore, sr.Status, sr.Error)
	}

	names := map[string]string{none: "none", stored: "stored", inflight: "inflight", other: "other", restore: "restore"}
	cases := []struct {
		function string
		want     map[string]bool // node -> expected in result
	}{
		{"missing", map[string]bool{none: true, stored: false, inflight: true, other: true}},
		{"present", map[string]bool{none: false, stored: true, inflight: false, other: false}},
		{"inflight", map[string]bool{none: false, stored: false, inflight: true, other: false}},
		{"restore", map[string]bool{none: false, stored: false, restore: true}},
	}
	for _, c := range cases {
		got := queryLocation(t, loc, c.function)
		for nid, want := range c.want {
			if got[nid] != want {
				t.Errorf("/location/%s/%s: node %q listed=%v, want %v", loc, c.function, names[nid], got[nid], want)
			}
		}
	}
}
