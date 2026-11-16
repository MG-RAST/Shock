package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// raceReply is the outcome of a request sent from a goroutine of the race
// test (no t.Fatal there).
type raceReply struct {
	code   int
	id     string
	errors []string
	err    error
}

func raceRequest(method, path string, fields map[string]string) raceReply {
	var body io.Reader
	ct := ""
	if fields != nil {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := w.WriteField(k, v); err != nil {
				return raceReply{err: err}
			}
		}
		if err := w.Close(); err != nil {
			return raceReply{err: err}
		}
		body, ct = &buf, w.FormDataContentType()
	}
	req, err := http.NewRequest(method, serverURL+path, body)
	if err != nil {
		return raceReply{err: err}
	}
	req.Header.Set("Authorization", user1Auth)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return raceReply{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return raceReply{err: err}
	}
	var env struct {
		Data struct {
			Id string `json:"id"`
		} `json:"data"`
		Error []string `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return raceReply{code: resp.StatusCode, err: fmt.Errorf("decoding %q: %w", raw, err)}
	}
	return raceReply{code: resp.StatusCode, id: env.Data.Id, errors: env.Error}
}

// POST copy_data=A and DELETE A at the same time, 50 times. Every round ends
// in a consistent state within the timeout: the copy node exists and serves
// A's bytes (Delete handed the data file over), or no copy node exists (the
// copy found A gone: 404, or 400 "not found" when A was gone before the
// request looked it up). The delete always succeeds.
func TestCopyDataDeleteRace(t *testing.T) {
	outcomes := map[string]int{}
	for round := 0; round < 50; round++ {
		content := []byte(fmt.Sprintf("race round %d\n", round))
		src := createNodeWithFile(t, user1Auth, "race.txt", content)
		tag := nodesB4Tag(t)

		// the start offset varies by round so that both orders occur: the
		// copy ahead of the delete in even rounds, the delete ahead in odd ones
		offset := time.Duration(round/2%5) * time.Millisecond
		copyWait, delWait := time.Duration(0), offset
		if round%2 == 1 {
			copyWait, delWait = offset, 0
		}
		var cp, del raceReply
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(copyWait)
			cp = raceRequest("POST", "/node", map[string]string{"copy_data": src, "attributes_str": `{"b4q":"` + tag + `"}`})
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(delWait)
			del = raceRequest("DELETE", "/node/"+src, nil)
		}()
		close(start)
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(90 * time.Second):
			t.Fatalf("round %d: requests stalled", round)
		}

		if !assert.NoError(t, cp.err, "round %d copy", round) || !assert.NoError(t, del.err, "round %d delete", round) {
			continue
		}
		if !assert.Equal(t, http.StatusOK, del.code, "round %d: delete %v", round, del.errors) {
			cleanupNode(t, user1Auth, src)
		}
		switch {
		case cp.code == http.StatusOK:
			outcomes["copied"]++
			cleanupNode(t, user1Auth, cp.id)
			code, body := nodesB4Download(t, cp.id)
			assert.Equal(t, http.StatusOK, code, "round %d: copy node readable", round)
			assert.Equal(t, content, body, "round %d: copy node holds the source bytes", round)
			assert.Equal(t, "1", nodesB4QueryCount(t, tag), "round %d", round)
		case cp.code == http.StatusNotFound:
			outcomes["source gone (404)"]++
			assert.Equal(t, "0", nodesB4QueryCount(t, tag), "round %d: no copy node left", round)
		case cp.code == http.StatusBadRequest && len(cp.errors) == 1 && strings.HasSuffix(cp.errors[0], "not found"):
			outcomes["source gone before lookup (400)"]++
			assert.Equal(t, "0", nodesB4QueryCount(t, tag), "round %d: no copy node left", round)
		default:
			t.Errorf("round %d: unexpected copy reply %d %v", round, cp.code, cp.errors)
		}
	}
	t.Logf("outcomes: %v", outcomes)
}

// PUT copy_data or parent_node naming a node that does not exist answers 404
// with an error, not an empty 200.
func TestPutUnknownSourceNotFound(t *testing.T) {
	id := createEmptyNode(t, user1Auth)
	cleanupNode(t, user1Auth, id)
	missing := "00000000-0000-4000-8000-00000000dead"
	for _, fields := range []map[string]string{
		{"copy_data": missing},
		{"parent_node": missing, "parent_index": "record"},
	} {
		r := raceRequest("PUT", "/node/"+id, fields)
		if assert.NoError(t, r.err, "%v", fields) {
			assert.Equal(t, http.StatusNotFound, r.code, "%v", fields)
			if assert.Len(t, r.errors, 1, "%v", fields) {
				assert.Contains(t, r.errors[0], missing, "%v", fields)
			}
		}
	}
}
