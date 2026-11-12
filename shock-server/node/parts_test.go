package node

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// TestUpdatePartNumberOutOfRange checks that part numbers outside 1..count are
// rejected before anything is added to the node (no database needed: the
// request fails before the node is saved).
func TestUpdatePartNumberOutOfRange(t *testing.T) {
	for _, c := range []struct {
		varLen bool
		key    string
	}{
		{false, "3"},
		{false, "0"},
		{false, "-1"},
		{true, "0"},
		{true, "-2"},
	} {
		n := &Node{Id: "00000000-0000-0000-0000-00000000part", Type: "parts"}
		n.Parts = &PartsList{Count: 2, VarLen: c.varLen, Parts: make([]partsFile, 2)}
		files := file.FormFiles{
			"1":   {Name: "p1", Path: "/nonexistent/p1", Checksum: map[string]string{}},
			c.key: {Name: "px", Path: "/nonexistent/px", Checksum: map[string]string{}},
		}
		err := n.Update(map[string]string{}, files, true)
		if assert.Error(t, err, "varlen=%t key=%s", c.varLen, c.key) {
			assert.Equal(t, "part number out of range: "+c.key, err.Error(), "varlen=%t key=%s", c.varLen, c.key)
		}
		// part 1 was valid but must not have been added
		assert.Equal(t, 0, n.Parts.Length, "varlen=%t key=%s", c.varLen, c.key)
		assert.Equal(t, 2, n.Parts.Count, "varlen=%t key=%s", c.varLen, c.key)
		assert.Equal(t, []partsFile{nil, nil}, n.Parts.Parts, "varlen=%t key=%s", c.varLen, c.key)
	}
}

func TestAddPartNegative(t *testing.T) {
	for _, varLen := range []bool{false, true} {
		n := &Node{Id: "00000000-0000-0000-0000-00000000part", Type: "parts"}
		n.Parts = &PartsList{Count: 1, VarLen: varLen, Parts: make([]partsFile, 1)}
		err := n.addPart(-1, &file.FormFile{Name: "p0", Path: "/nonexistent/p0", Checksum: map[string]string{}})
		if assert.Error(t, err, "varlen=%t", varLen) {
			assert.Equal(t, "part number out of range: 0", err.Error())
		}
		assert.Equal(t, 0, n.Parts.Length)
	}
}
