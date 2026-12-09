// Package query compiles the URL query parameters of GET /node into a small,
// driver-neutral filter AST plus sort/paging options.
//
// The AST (Filter: Cond, And, Or) knows nothing about MongoDB; mongo.go renders
// it to a plain-map MongoDB filter, and a later backend (e.g. Postgres) can
// render the same tree to SQL.
//
// Compile reproduces the semantics of controller/node/multi.go (ReadMany,
// parseOption, parseTypedValue) for valid input, with these intended changes:
//
//   - field names are validated against an allowlist (see ValidateField);
//     operator-like keys ("$where"), hidden fields (file.path, acl.*,
//     revisions.*, subset.*) and malformed names are rejected;
//   - wildcard values match their literal text: the parts around the leading /
//     trailing '*' are kept as literals (Like.Literal) and escaped with
//     regexp.QuoteMeta when rendered as a regular expression; wildcard values
//     longer than MaxWildcardLen bytes, or with NUL bytes or invalid UTF-8,
//     are rejected;
//   - "!" and "*" / "!*" on their own (which panic in parseOption) are rejected;
//   - an empty range bound is an open end ("[2020;]" is >= 2020 only, "[;2020]"
//     is <= 2020 only); a range with both bounds empty ("[;]") is rejected;
//   - order must pass the allowlist, direction must be "asc" or "desc",
//     limit must be an integer >= 0 and is clamped to MaxLimit (0, which meant
//     "no limit" before, now means MaxLimit), offset must be an integer >= 0.
//
// ACL parameters (owner, read, write, delete, public_*) need a user lookup
// (username -> uuid), so they are only parsed here (Query.ACL); the caller
// resolves the names and builds the filter with ACLParams.Filter. Like
// multi.go they are parsed whenever the "querynode" parameter is present, i.e.
// in querynode mode and in query mode when both flags are given.
package query

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Modes accepted by Compile.
const (
	ModeNone      = ""          // neither "query" nor "querynode": no filters
	ModeQuery     = "query"     // keys are attribute names (under "attributes.")
	ModeQueryNode = "querynode" // keys are node fields
)

// Paging and size limits.
const (
	DefaultLimit   = 25
	MaxLimit       = 1000
	MaxWildcardLen = 256 // bytes of the raw parameter value, including '!' and '*'
	DefaultOrder   = "created_on"
)

// Date layouts accepted in range bounds (same as multi.go).
const (
	longDateForm  = "2006-01-02T15:04:05-07:00"
	shortDateForm = "2006-01-02"
)

// ErrInvalid is wrapped by every error returned from Compile; callers should
// answer with 400 Bad Request.
var ErrInvalid = errors.New("invalid query")

func invalidf(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// rangeRegex is controller/node.RangeRegex: "[a;b]", "]a;b[", ... Greedy, so
// the split happens at the last ';'.
var rangeRegex = regexp.MustCompile(`^([\[\]]{1})(.*);(.*)([\]\[]{1})$`)

// ---------------------------------------------------------------------------
// AST

// Op is a comparison operator of a Cond.
type Op string

const (
	OpEq      Op = "eq"      // Field == Value
	OpNe      Op = "ne"      // Field != Value (also matches documents without Field)
	OpGt      Op = "gt"      // Field >  Value
	OpGte     Op = "gte"     // Field >= Value
	OpLt      Op = "lt"      // Field <  Value
	OpLte     Op = "lte"     // Field <= Value
	OpExists  Op = "exists"  // Field present (Value true) or absent (Value false)
	OpIn      Op = "in"      // Field equals one of Values
	OpLike    Op = "like"    // string Field matches Like
	OpNotLike Op = "notlike" // string Field does not match Like (non-strings never match)
)

// Match says where the literal of a Like pattern must occur.
type Match int

const (
	MatchPrefix   Match = iota + 1 // "abc*"
	MatchSuffix                    // "*abc"
	MatchContains                  // "*abc*"
)

// Like is a wildcard pattern: Literal is plain text (never a regex).
type Like struct {
	Literal string
	Match   Match
}

// Filter is one of Cond, And, Or.
type Filter interface{ isFilter() }

// Cond compares one field.
//
// Value holds string, int, time.Time or nil for eq/ne/gt/gte/lt/lte and a bool
// for exists; Values is used by in; Like by like/notlike.
type Cond struct {
	Field  string
	Op     Op
	Value  interface{}
	Values []interface{}
	Like   Like
}

// And matches when all children match.
type And []Filter

// Or matches when any child matches.
type Or []Filter

func (Cond) isFilter() {}
func (And) isFilter()  {}
func (Or) isFilter()   {}

// OrderBy is one sort key.
type OrderBy struct {
	Field string
	Desc  bool
}

// ACLParams are the ACL query parameters of querynode mode, unresolved.
//
// Each list is the first value of the parameter split on ',' (exactly as
// multi.go does; empty elements are kept). Public* are set when public_<type>
// is present, whatever its value.
type ACLParams struct {
	Owner, Read, Write, Delete                         []string
	PublicOwner, PublicRead, PublicWrite, PublicDelete bool
}

// Empty reports whether no ACL parameter was given.
func (a ACLParams) Empty() bool {
	return a.Owner == nil && a.Read == nil && a.Write == nil && a.Delete == nil &&
		!a.PublicOwner && !a.PublicRead && !a.PublicWrite && !a.PublicDelete
}

// Filter builds the ACL filter in the same order as multi.go: owner, read,
// write, delete users (each resolved with resolve, which maps a username or
// uuid to a uuid), then the public_* conditions. It returns nil when no ACL
// parameter was given.
func (a ACLParams) Filter(resolve func(nameOrUUID string) (string, error)) (Filter, error) {
	var out And
	for _, l := range []struct {
		typ   string
		names []string
	}{{"owner", a.Owner}, {"read", a.Read}, {"write", a.Write}, {"delete", a.Delete}} {
		for _, name := range l.names {
			uuid, err := resolve(name)
			if err != nil {
				return nil, err
			}
			out = append(out, Cond{Field: "acl." + l.typ, Op: OpEq, Value: uuid})
		}
	}
	for _, p := range []struct {
		typ string
		set bool
	}{{"owner", a.PublicOwner}, {"read", a.PublicRead}, {"write", a.PublicWrite}, {"delete", a.PublicDelete}} {
		if p.set {
			out = append(out, Cond{Field: "acl." + p.typ, Op: OpEq, Value: "public"})
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// Query is the compiled form of the GET /node parameters.
type Query struct {
	Mode   string
	Filter Filter // nil when there are no filter parameters; otherwise an And
	ACL    ACLParams
	Order  []OrderBy
	Limit  int
	Offset int
}

// ---------------------------------------------------------------------------
// Compile

// reserved parameters are never filters.
var (
	reservedQuery = map[string]bool{
		"query": true, "limit": true, "offset": true, "order": true, "direction": true,
		"distinct": true, "download_url": true, "file_name": true, "archive": true,
	}
	reservedQueryNode = map[string]bool{
		"querynode": true, "limit": true, "offset": true, "order": true, "direction": true,
		"distinct": true, "download_url": true, "file_name": true, "archive": true,
		"owner": true, "read": true, "write": true, "delete": true,
		"public_owner": true, "public_read": true, "public_write": true, "public_delete": true,
	}
)

// ModeFromParams picks the mode the way ReadMany does: "query" wins over
// "querynode"; neither gives ModeNone.
func ModeFromParams(params url.Values) string {
	if _, ok := params[ModeQuery]; ok {
		return ModeQuery
	}
	if _, ok := params[ModeQueryNode]; ok {
		return ModeQueryNode
	}
	return ModeNone
}

// Compile turns GET /node parameters into a Query. Filter conditions are
// emitted in sorted key order (multi.go uses map order; $and is commutative),
// values of one key in the order given.
func Compile(mode string, params url.Values) (Query, error) {
	q := Query{Mode: mode, Limit: DefaultLimit}

	var reserved map[string]bool
	switch mode {
	case ModeQuery:
		reserved = reservedQuery
	case ModeQueryNode:
		reserved = reservedQueryNode
	case ModeNone:
	default:
		return Query{}, invalidf("unknown mode %q", mode)
	}

	if reserved != nil {
		keys := make([]string, 0, len(params))
		for k := range params {
			if !reserved[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		var and And
		for _, key := range keys {
			field, err := filterField(mode, key)
			if err != nil {
				return Query{}, err
			}
			for _, value := range params[key] {
				f, err := compileValue(field, value)
				if err != nil {
					return Query{}, err
				}
				and = append(and, f)
			}
		}
		if len(and) > 0 {
			q.Filter = and
		}
	}

	// multi.go parses the ACL parameters whenever "querynode" is present, also
	// when "query" wins the mode (then owner, read, ... are attribute filters
	// AND ACL filters at the same time).
	if _, hasQN := params[ModeQueryNode]; mode == ModeQueryNode || (mode == ModeQuery && hasQN) {
		split := func(name string) []string {
			if _, ok := params[name]; !ok {
				return nil
			}
			return strings.Split(params.Get(name), ",")
		}
		has := func(name string) bool { _, ok := params[name]; return ok }
		q.ACL = ACLParams{
			Owner: split("owner"), Read: split("read"), Write: split("write"), Delete: split("delete"),
			PublicOwner: has("public_owner"), PublicRead: has("public_read"),
			PublicWrite: has("public_write"), PublicDelete: has("public_delete"),
		}
	}

	order, err := compileOrder(mode, params)
	if err != nil {
		return Query{}, err
	}
	q.Order = order

	if _, ok := params["limit"]; ok {
		n, err := strconv.Atoi(params.Get("limit"))
		if err != nil || n < 0 {
			return Query{}, invalidf("limit must be an integer >= 0, got %q", params.Get("limit"))
		}
		if n == 0 || n > MaxLimit {
			n = MaxLimit
		}
		q.Limit = n
	}
	if _, ok := params["offset"]; ok {
		n, err := strconv.Atoi(params.Get("offset"))
		if err != nil || n < 0 {
			return Query{}, invalidf("offset must be an integer >= 0, got %q", params.Get("offset"))
		}
		q.Offset = n
	}
	return q, nil
}

func compileOrder(mode string, params url.Values) ([]OrderBy, error) {
	field := DefaultOrder
	if _, ok := params["order"]; ok {
		var err error
		if field, err = filterField(mode, params.Get("order")); err != nil {
			return nil, fmt.Errorf("order: %w", err)
		}
	}
	desc := true
	if _, ok := params["direction"]; ok {
		switch d := params.Get("direction"); d {
		case "asc":
			desc = false
		case "desc":
		default:
			return nil, invalidf("direction must be asc or desc, got %q", d)
		}
	}
	return []OrderBy{{Field: field, Desc: desc}}, nil
}

// filterField maps a parameter key (or order value) to a validated field.
func filterField(mode, key string) (string, error) {
	if mode == ModeQuery {
		if err := checkName(key); err != nil {
			return "", err
		}
		return "attributes." + key, nil
	}
	if err := ValidateField(key); err != nil {
		return "", err
	}
	return key, nil
}

// nameRegex allows Unicode letters and digits (attribute names such as "名前"
// are legitimate), and combining marks after the first character (vowel signs
// as in "नाम", accents in decomposed "größe"), but no "$", spaces, slashes or
// control characters.
var nameRegex = regexp.MustCompile(`^[\p{L}\p{N}_][\p{L}\p{M}\p{N}_.-]*$`)

func checkName(name string) error {
	if !nameRegex.MatchString(name) {
		return invalidf("invalid field name %q", name)
	}
	for _, seg := range strings.Split(name, ".") {
		if seg == "" {
			return invalidf("invalid field name %q (empty path segment)", name)
		}
	}
	return nil
}

var (
	exactFields = map[string]bool{
		"id": true, "version": true, "type": true, "tags": true, "priority": true,
		"created_on": true, "last_modified": true, "expiration": true,
		"file.name": true, "file.size": true, "file.format": true, "file.virtual": true,
		"file.created_on": true,
	}
	// prefixes that must be followed by at least one more path segment
	subtreeFields = []string{"attributes.", "file.checksum.", "linkage.", "locations."}
)

// ValidateField checks a node field name for querynode mode (and order).
func ValidateField(field string) error {
	if err := checkName(field); err != nil {
		return err
	}
	if exactFields[field] {
		return nil
	}
	for _, p := range subtreeFields {
		if strings.HasPrefix(field, p) {
			return nil // checkName guarantees a non-empty segment after p
		}
	}
	return invalidf("field %q is not queryable", field)
}

// compileValue is parseOption plus the empty-value exists case.
func compileValue(key, value string) (Filter, error) {
	if value == "" {
		return Cond{Field: key, Op: OpExists, Value: true}, nil
	}
	raw := value
	not := false
	if value[0] == '!' {
		value = value[1:]
		not = true
	}
	if value == "" {
		// parseOption panics (index out of range) on "!"
		return nil, invalidf("%s: negation without a value", key)
	}

	if num, err := strconv.Atoi(value); err == nil {
		if not {
			return And{Cond{Field: key, Op: OpNe, Value: value}, Cond{Field: key, Op: OpNe, Value: num}}, nil
		}
		return Or{Cond{Field: key, Op: OpEq, Value: value}, Cond{Field: key, Op: OpEq, Value: num}}, nil
	}

	if value == "null" {
		if not {
			return And{Cond{Field: key, Op: OpNe, Value: value}, Cond{Field: key, Op: OpNe, Value: nil}}, nil
		}
		return Or{Cond{Field: key, Op: OpEq, Value: value}, Cond{Field: key, Op: OpEq, Value: nil}}, nil
	}

	if m := rangeRegex.FindStringSubmatch(value); m != nil {
		// an empty bound is an open end; at least one bound is required
		if m[2] == "" && m[3] == "" {
			return nil, invalidf("%s: range without bounds", key)
		}
		lo, hi := typedValue(m[2]), typedValue(m[3])
		inclLo, inclHi := m[1] == "[", m[4] == "]"
		var loOp, hiOp Op
		if not {
			loOp, hiOp = OpLte, OpGte
			if inclLo {
				loOp = OpLt
			}
			if inclHi {
				hiOp = OpGt
			}
		} else {
			loOp, hiOp = OpGt, OpLt
			if inclLo {
				loOp = OpGte
			}
			if inclHi {
				hiOp = OpLte
			}
		}
		loCond, hiCond := Cond{Field: key, Op: loOp, Value: lo}, Cond{Field: key, Op: hiOp, Value: hi}
		switch {
		case m[2] == "":
			return hiCond, nil
		case m[3] == "":
			return loCond, nil
		case not:
			return Or{loCond, hiCond}, nil
		}
		return And{loCond, hiCond}, nil
	}

	lead, trail := value[0] == '*', value[len(value)-1] == '*'
	if lead || trail {
		if len(raw) > MaxWildcardLen {
			return nil, invalidf("%s: wildcard value longer than %d bytes", key, MaxWildcardLen)
		}
		// the literal ends up in a regular expression: MongoDB rejects patterns
		// with a NUL byte or invalid UTF-8, so refuse them here with a clear error.
		if strings.IndexByte(value, 0) >= 0 || !utf8.ValidString(value) {
			return nil, invalidf("%s: wildcard value must be valid UTF-8 without NUL bytes", key)
		}
		var like Like
		switch {
		case !lead:
			like = Like{Literal: value[:len(value)-1], Match: MatchPrefix}
		case !trail:
			like = Like{Literal: value[1:], Match: MatchSuffix}
		default:
			if len(value) < 2 {
				// parseOption panics (slice bounds out of range) on "*" and "!*"
				return nil, invalidf("%s: wildcard without a value", key)
			}
			like = Like{Literal: value[1 : len(value)-1], Match: MatchContains}
		}
		op := OpLike
		if not {
			op = OpNotLike
		}
		return Cond{Field: key, Op: op, Like: like}, nil
	}

	if not {
		return Cond{Field: key, Op: OpNe, Value: value}, nil
	}
	return Cond{Field: key, Op: OpEq, Value: value}, nil
}

// typedValue is parseTypedValue: int, then long date, then short date, else
// the string unchanged.
func typedValue(s string) interface{} {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	if t, err := time.Parse(longDateForm, s); err == nil {
		return t
	}
	if t, err := time.Parse(shortDateForm, s); err == nil {
		return t
	}
	return s
}
