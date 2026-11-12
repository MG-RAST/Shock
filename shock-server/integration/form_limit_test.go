package integration_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Non-file form values are capped at 32 MiB in total per request.
func TestFormValuesTotalLimit(t *testing.T) {
	tag := nodesB4Tag(t)
	big := strings.Repeat("x", 12*1024*1024) // under the 16 MiB per-value limit
	fields := [][2]string{
		{"attributes_str", fmt.Sprintf(`{"b4q":%q}`, tag)},
		{"tags", big}, {"format", big}, {"file_name", big},
	}
	want := []string{"err@node_Create: unable to parse form: params are larger than the total limit of 33554432 bytes"}

	rep := nodesB4Do(t, "POST", "/node", user1Auth, fields, nil)
	assert.Equal(t, http.StatusBadRequest, rep.HTTP)
	assert.Equal(t, want, rep.Errors)
	assert.Equal(t, "0", nodesB4QueryCount(t, tag))

	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	before := nodesB4Get(t, id)
	p := nodesB4Do(t, "PUT", "/node/"+id, user1Auth, fields[1:], nil)
	assert.Equal(t, http.StatusBadRequest, p.HTTP)
	assert.Equal(t, []string{"err@node_Update: (ParseMultipartForm) id=" + id + ": params are larger than the total limit of 33554432 bytes"}, p.Errors)
	assert.Equal(t, before, nodesB4Get(t, id))
}
