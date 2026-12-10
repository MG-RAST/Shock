package node

import (
	"reflect"
	"testing"

	"gopkg.in/mgo.v2/bson"
)

// parseOption must not panic on values made of only "!" and "*"
func TestParseOptionWildcardOnly(t *testing.T) {
	for _, c := range []struct {
		value string
		want  bson.M
	}{
		{"*", bson.M{"k": bson.M{"$regex": ""}}},
		{"**", bson.M{"k": bson.M{"$regex": ""}}},
		{"!", bson.M{"k": bson.M{"$ne": ""}}},
		{"!*", bson.M{"k": bson.M{"$regex": "^((?!).)*$"}}},
		{"!**", bson.M{"k": bson.M{"$regex": "^((?!).)*$"}}},
		{"abc*", bson.M{"k": bson.M{"$regex": "^abc"}}},
		{"*abc", bson.M{"k": bson.M{"$regex": "abc$"}}},
		{"*abc*", bson.M{"k": bson.M{"$regex": "abc"}}},
		{"abc", bson.M{"k": "abc"}},
		{"!abc", bson.M{"k": bson.M{"$ne": "abc"}}},
	} {
		got := parseOption("k", c.value)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseOption(k, %q) = %v, want %v", c.value, got, c.want)
		}
	}
}
