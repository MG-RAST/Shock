package node

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseCopyFlag(t *testing.T) {
	for _, c := range []struct {
		params map[string]string
		want   bool
	}{
		{map[string]string{}, false},
		{map[string]string{"copy_attributes": "1"}, true},
		{map[string]string{"copy_attributes": "true"}, true},
		{map[string]string{"copy_attributes": "TRUE"}, true},
		{map[string]string{"copy_attributes": "0"}, false},
		{map[string]string{"copy_attributes": "false"}, false},
		{map[string]string{"copy_indexes": "1"}, false},
	} {
		got, err := parseCopyFlag(c.params, "copy_attributes")
		assert.NoError(t, err, "%v", c.params)
		assert.Equal(t, c.want, got, "%v", c.params)
	}
	for _, bad := range []string{"", "yes", "2", "no"} {
		got, err := parseCopyFlag(map[string]string{"copy_indexes": bad}, "copy_indexes")
		assert.False(t, got)
		if assert.Error(t, err, "%q", bad) {
			assert.Equal(t, "invalid copy_indexes value \""+bad+"\": must be a boolean (1, true, 0 or false)", err.Error())
		}
	}
}
