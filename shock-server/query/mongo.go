package query

import (
	"fmt"
	"regexp"
)

// SortKey is one MongoDB sort key: Dir is 1 (ascending) or -1 (descending).
type SortKey struct {
	Field string
	Dir   int
}

// String gives the mgo-style sort string ("field" or "-field").
func (s SortKey) String() string {
	if s.Dir < 0 {
		return "-" + s.Field
	}
	return s.Field
}

// Render renders q as a MongoDB filter (plain maps and slices, no driver
// types) and an ordered sort spec. The filter corresponds to the qOpts part of
// ReadMany: {"$and": [...]} or an empty map when there are no filter params.
// Permission and ACL filters are combined by the caller.
func Render(q Query) (map[string]interface{}, []SortKey) {
	sortSpec := make([]SortKey, 0, len(q.Order))
	for _, o := range q.Order {
		dir := 1
		if o.Desc {
			dir = -1
		}
		sortSpec = append(sortSpec, SortKey{Field: o.Field, Dir: dir})
	}
	return RenderFilter(q.Filter), sortSpec
}

// RenderFilter renders a filter tree; nil renders as an empty map (match all).
// It panics on an unknown node or operator, which is a programming error.
func RenderFilter(f Filter) map[string]interface{} {
	switch f := f.(type) {
	case nil:
		return map[string]interface{}{}
	case And:
		return map[string]interface{}{"$and": renderList(f)}
	case Or:
		return map[string]interface{}{"$or": renderList(f)}
	case Cond:
		return renderCond(f)
	default:
		panic(fmt.Sprintf("query: unknown filter node %T", f))
	}
}

func renderList(fs []Filter) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(fs))
	for _, f := range fs {
		out = append(out, RenderFilter(f))
	}
	return out
}

func renderCond(c Cond) map[string]interface{} {
	op := func(name string, v interface{}) map[string]interface{} {
		return map[string]interface{}{c.Field: map[string]interface{}{name: v}}
	}
	switch c.Op {
	case OpEq:
		return map[string]interface{}{c.Field: c.Value}
	case OpNe:
		return op("$ne", c.Value)
	case OpGt:
		return op("$gt", c.Value)
	case OpGte:
		return op("$gte", c.Value)
	case OpLt:
		return op("$lt", c.Value)
	case OpLte:
		return op("$lte", c.Value)
	case OpExists:
		return op("$exists", c.Value)
	case OpIn:
		vals := c.Values
		if vals == nil {
			vals = []interface{}{}
		}
		return op("$in", vals)
	case OpLike, OpNotLike:
		return op("$regex", likeRegex(c.Like, c.Op == OpNotLike))
	default:
		panic(fmt.Sprintf("query: unknown operator %q", c.Op))
	}
}

// likeRegex builds the same regular expressions as parseOption, but with the
// literal escaped. The negated forms are parseOption's lookaround regexes, so
// (unlike $ne) they never match non-string or missing fields, and '.' does not
// match a newline.
func likeRegex(l Like, not bool) string {
	lit := regexp.QuoteMeta(l.Literal)
	switch l.Match {
	case MatchPrefix:
		if not {
			return "^(?!" + lit + ").*$"
		}
		return "^" + lit
	case MatchSuffix:
		if not {
			return "^.*(?<!" + lit + ")$"
		}
		return lit + "$"
	case MatchContains:
		if not {
			return "^((?!" + lit + ").)*$"
		}
		return lit
	default:
		panic(fmt.Sprintf("query: unknown like match %d", l.Match))
	}
}
