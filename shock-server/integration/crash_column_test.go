package integration_test

// A column index for a column that some line does not have used to index past
// the fields of that line in the background indexer, which killed the server.
// Now the build fails and the error is shown on the index; bad column numbers
// are refused by the handler.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// crashIndexLock polls node id until index name is no longer being built and
// returns its locked.error ("" once built), failing if the server goes away.
func crashIndexLock(t *testing.T, id, name string) (built bool, lockErr string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		status, b, err := crashDo(t, "GET", "/node/"+id, nil, "")
		if !assert.NoError(t, err, "server gone while building %s", name) || !assert.Equal(t, http.StatusOK, status, "%.300s", b) {
			t.FailNow()
		}
		var n struct {
			Indexes map[string]struct {
				Locked *struct {
					Error string `json:"error"`
				} `json:"locked"`
			} `json:"indexes"`
		}
		sr := standardResponse{}
		if jerr := json.Unmarshal(b, &sr); jerr != nil || json.Unmarshal(sr.Data, &n) != nil {
			t.Fatalf("decoding node from %.300s", b)
		}
		info, has := n.Indexes[name]
		if !has {
			continue
		}
		if info.Locked == nil {
			return true, ""
		}
		if info.Locked.Error != "" {
			return false, info.Locked.Error
		}
	}
	t.Fatalf("timeout waiting for index %s of node %s", name, id)
	return false, ""
}

func TestCrashColumnIndexMissingColumn(t *testing.T) {
	// the second line has two fields only
	id := crashUpload(t, "crash.tsv", []byte("a\t1\tx\nb\t2\nc\t3\tz\n"))

	status, b, err := crashDo(t, "PUT", "/node/"+id+"/index/column?number=3", nil, "")
	if !assert.NoError(t, err) || !assert.Equal(t, http.StatusOK, status, "%.300s", b) {
		return
	}
	built, lockErr := crashIndexLock(t, id, "column3")
	assert.False(t, built)
	assert.Equal(t, "Specified column does not exist for all lines in file.", lockErr)

	// a column every line has still builds, and the server is up
	status, b, err = crashDo(t, "PUT", "/node/"+id+"/index/column?number=2", nil, "")
	if assert.NoError(t, err) && assert.Equal(t, http.StatusOK, status, "%.300s", b) {
		built, lockErr = crashIndexLock(t, id, "column2")
		assert.True(t, built, lockErr)
	}
}

func TestCrashColumnIndexBadNumber(t *testing.T) {
	id := crashUpload(t, "crash2.tsv", []byte("a\t1\nb\t2\n"))
	for _, num := range []string{"0", "-1", "x", "", "1.5"} {
		status, b, err := crashDo(t, "PUT", "/node/"+id+"/index/column?number="+num, nil, "")
		if !assert.NoError(t, err, num) {
			continue
		}
		assert.Equal(t, http.StatusBadRequest, status, "number=%q: %.300s", num, b)
		assert.Equal(t, []string{"Index type column requires a number parameter in the url of an integer greater than zero."}, crashErrors(b), num)
	}
	status, b, err := crashDo(t, "PUT", "/node/"+id+"/index/column", nil, "")
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusBadRequest, status, "%.300s", b)
		assert.Equal(t, []string{"Index type column requires a number parameter in the url."}, crashErrors(b))
	}
}
