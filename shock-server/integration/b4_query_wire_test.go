package integration_test

// Tests for GET /node after wiring the query compiler (shock-server/query)
// into controller/node/multi.go: field allowlist for querynode keys and order,
// literal wildcards, and ACL parameters with both mode flags. Uses the qaclB4
// helpers from b4_query_acl_test.go.

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// wireB4Status runs GET /node?<mode>&<v> as auth and returns status and error text.
func wireB4Status(t *testing.T, auth, mode string, v url.Values) (int, string) {
	t.Helper()
	pr, _ := qaclB4List(t, auth, mode, v)
	return pr.Status, strings.Join(pr.Error, "; ")
}

// Operator keys and hidden node fields are rejected as querynode keys, with
// and without a value (an empty value means "$exists").
func TestWireB4QuerynodeForbiddenKeys(t *testing.T) {
	tag := qaclB4Tag(t)
	qaclB4Attrs(t, user1Auth, tag, nil)
	for _, key := range []string{"$where", "file.path", "acl.owner", "revisions.x", "acl.read", "subset.parent.id", "_id", "$or"} {
		for _, val := range []string{"x", "", "*x*"} {
			for _, auth := range []string{user1Auth, adminAuth, ""} {
				st, msg := wireB4Status(t, auth, "querynode", url.Values{"attributes.qtag": {tag}, key: {val}})
				assert.Equal(t, http.StatusBadRequest, st, "key %q value %q", key, val)
				assert.Contains(t, msg, "invalid query", "key %q value %q", key, val)
				assert.Contains(t, msg, key, "key %q value %q: message should name the field", key, val)
			}
		}
	}
	// "$where" in query mode is an attribute name, and invalid as well
	st, msg := wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "$where": {"1"}})
	assert.Equal(t, http.StatusBadRequest, st)
	assert.Contains(t, msg, "invalid field name")
	// without a mode flag, unknown params stay ignored (no filters at all)
	st, _ = wireB4Status(t, user1Auth, "", url.Values{"$where": {"1"}, "file.path": {"x"}, "limit": {"1"}})
	assert.Equal(t, http.StatusOK, st)
}

// A '.' in a wildcard value matches a literal dot, not any character.
func TestWireB4WildcardDotIsLiteral(t *testing.T) {
	tag := qaclB4Tag(t)
	aDotC := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "a.c"})
	abc := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "abc"})
	xDotTxt := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "x.txt"})
	xtxt := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "xtxt"})

	for _, mode := range []string{"query", "querynode"} {
		q := func(val string) []string {
			t.Helper()
			if mode == "query" {
				return qaclB4Q(t, tag, "name", val)
			}
			return qaclB4QN(t, user1Auth, tag, "attributes.name", val)
		}
		assert.ElementsMatch(t, []string{aDotC}, q("a.c*"), mode)
		assert.ElementsMatch(t, []string{xDotTxt}, q("*.txt"), mode)
		assert.ElementsMatch(t, []string{aDotC, xDotTxt}, q("*.*"), mode)
		assert.ElementsMatch(t, []string{aDotC, abc, xtxt}, q("!*.txt"), mode)
		assert.ElementsMatch(t, []string{abc, xtxt}, q("!*.*"), mode)
		// ".*" is not a regex either: no name contains the literal ".*"
		assert.Empty(t, q("*.**"), mode)
	}
}

// Wildcard values that cannot be rendered as a valid regular expression are a
// client error.
func TestWireB4WildcardInvalidBytes(t *testing.T) {
	tag := qaclB4Tag(t)
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"name": "abc"})
	for _, val := range []string{"a\x00b*", "*\xffab", "!ab\xc3*"} {
		st, msg := wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "name": {val}})
		assert.Equal(t, http.StatusBadRequest, st, "value %q", val)
		assert.Contains(t, msg, "UTF-8", "value %q", val)
	}
	// long wildcards are rejected, long plain values are not
	st, _ := wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "name": {strings.Repeat("a", 300) + "*"}})
	assert.Equal(t, http.StatusBadRequest, st)
	st, _ = wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "name": {strings.Repeat("a", 300)}})
	assert.Equal(t, http.StatusOK, st)
}

// order must name an allowlisted field (querynode / no mode) or a valid
// attribute name (query mode).
func TestWireB4OrderNotAllowlisted(t *testing.T) {
	tag := qaclB4Tag(t)
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"rank": 1})
	for _, c := range []struct {
		mode, filterKey, order string
	}{
		{"querynode", "attributes.qtag", "file.path"},
		{"querynode", "attributes.qtag", "acl.owner"},
		{"querynode", "attributes.qtag", "revisions.x"},
		{"querynode", "attributes.qtag", "color"},
		{"querynode", "attributes.qtag", "$natural"},
		{"", "qtag", "file.path"},
		{"", "qtag", "$natural"},
		{"query", "qtag", "$natural"},
		{"query", "qtag", "a b"},
		{"query", "qtag", ""},
	} {
		st, msg := wireB4Status(t, user1Auth, c.mode, url.Values{c.filterKey: {tag}, "order": {c.order}})
		assert.Equal(t, http.StatusBadRequest, st, "mode %q order %q", c.mode, c.order)
		assert.Contains(t, msg, "order", "mode %q order %q", c.mode, c.order)
	}
	// allowlisted orders still work
	for _, c := range []struct{ mode, filterKey, order string }{
		{"querynode", "attributes.qtag", "attributes.rank"},
		{"querynode", "attributes.qtag", "file.size"},
		{"", "qtag", "created_on"},
		{"query", "qtag", "rank"},
	} {
		st, msg := wireB4Status(t, user1Auth, c.mode, url.Values{c.filterKey: {tag}, "order": {c.order}})
		assert.Equal(t, http.StatusOK, st, "mode %q order %q: %s", c.mode, c.order, msg)
	}
}

// With both flags "query" wins the mode, but (as before the compiler) the ACL
// parameters are still applied: owner=... is an attribute filter AND an ACL
// filter at the same time ("querynode" itself is attributes.querynode $exists).
func TestWireB4QueryAndQuerynodeAclParams(t *testing.T) {
	tag := qaclB4Tag(t)
	attrs := map[string]interface{}{"owner": "test_user1", "querynode": "x"}
	mine := qaclB4Attrs(t, user1Auth, tag, attrs)
	qaclB4Attrs(t, user2Auth, tag, attrs)                                         // owned by user2
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"querynode": "x"})      // no owner attribute
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"owner": "test_user1"}) // no querynode attribute

	pr, ids := qaclB4ListRaw(t, adminAuth, "query&querynode&limit=1000&qtag="+tag+"&owner=test_user1")
	assert.Equal(t, http.StatusOK, pr.Status)
	assert.ElementsMatch(t, []string{mine}, ids)
}

// Attribute names may contain combining marks after the first character:
// vowel signs ("नाम") and decomposed accents ("größe" as o + U+0308).
func TestWireB4AttributeNamesWithCombiningMarks(t *testing.T) {
	tag := qaclB4Tag(t)
	const hindi, decomposed = "नाम", "gro\u0308ße"
	hi := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{hindi: "x"})
	de := qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{decomposed: "y"})
	qaclB4Attrs(t, user1Auth, tag, map[string]interface{}{"gr\u00f6\u00dfe": "y"}) // composed form is a different key

	assert.ElementsMatch(t, []string{hi}, qaclB4Q(t, tag, hindi, "x"))
	assert.ElementsMatch(t, []string{de}, qaclB4Q(t, tag, decomposed, "y"))
	assert.ElementsMatch(t, []string{hi}, qaclB4QN(t, user1Auth, tag, "attributes."+hindi, "x"))
	assert.ElementsMatch(t, []string{de}, qaclB4QN(t, user1Auth, tag, "attributes."+decomposed, ""))
	st, msg := wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "order": {decomposed}})
	assert.Equal(t, http.StatusOK, st, msg)

	// a name cannot start with a mark
	st, msg = wireB4Status(t, user1Auth, "query", url.Values{"qtag": {tag}, "\u0308a": {"x"}})
	assert.Equal(t, http.StatusBadRequest, st)
	assert.Contains(t, msg, "invalid field name")
}

// download_url builds its archive from one page of results; when more nodes
// match than the page holds, the request fails and names count and limit.
func TestWireB4DownloadURLMoreMatchesThanPage(t *testing.T) {
	tag := prB4Tag(t)
	attrs := map[string]interface{}{"b4tag": tag}
	for _, name := range []string{"p1.txt", "p2.txt", "p3.txt"} {
		prB4Create(t, user1Auth, name, []byte("content of "+name), attrs, nil)
	}
	q := "/node?query&b4tag=" + tag + "&download_url"

	for _, c := range []struct{ params, want string }{
		{"&limit=2", "3 nodes match the query but the requested page (limit=2, offset=0) holds 2"},
		{"&limit=3&offset=1", "3 nodes match the query but the requested page (limit=3, offset=1) holds 2"},
		{"&limit=3&offset=5", "3 nodes match the query but the requested page (limit=3, offset=5) holds 0"},
	} {
		r := prB4Req(t, "GET", q+c.params, user1Auth, nil, "")
		assert.Equal(t, http.StatusBadRequest, r.Status, c.params)
		assert.Equal(t, []string{"err@node_ReadMany: (download_url) " + c.want + "; narrow the query or raise limit (max 1000)"},
			r.std(t).Error, c.params)
	}

	// all matches fit on the page: the archive holds every file
	for _, params := range []string{"", "&limit=3", "&limit=0"} {
		p, _, _ := prB4PreauthGet(t, user1Auth, q+params)
		assert.Equal(t, 3, p.Files, params)
	}
}
