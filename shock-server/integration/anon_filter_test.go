package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// anonBases spells i with the letters ACGT, so that every record differs.
func anonBases(i int) string {
	b := make([]byte, 8)
	for k := range b {
		b[k] = "ACGT"[i%4]
		i /= 4
	}
	return string(b)
}

func anonDownload(t *testing.T, nodeID string) (int, []byte) {
	t.Helper()
	resp := doRequest(t, "GET", "/node/"+nodeID+"?download&filter=anonymize", user1Auth, nil, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the filtered download: %v", err)
	}
	return resp.StatusCode, body
}

// GET /node/<id>?download&filter=anonymize of a fastq file returns every
// record, in order, with the record number as ID. The file is larger than
// the buffers on the way, so records are split between reads.
func TestAnonymizeFilterFastq(t *testing.T) {
	var in, want bytes.Buffer
	for i := 1; i <= 5000; i++ {
		seq := "ACGTACGT" + anonBases(i)
		qual := strings.Repeat("I", len(seq))
		fmt.Fprintf(&in, "@read%d sample=secret\n%s\n+\n%s\n", i, seq, qual)
		fmt.Fprintf(&want, "@%d\n%s\n+\n%s\n", i, seq, qual)
	}
	nodeID := createNodeWithFile(t, user1Auth, "reads.fastq", in.Bytes())
	cleanupNode(t, user1Auth, nodeID)

	status, body := anonDownload(t, nodeID)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, want.Len(), len(body))
	assert.True(t, bytes.Equal(want.Bytes(), body), "filtered fastq differs from the expected output")
	assert.NotContains(t, string(body), "secret")
}

// The same for fasta, including the last record of the file.
func TestAnonymizeFilterFasta(t *testing.T) {
	var in, want bytes.Buffer
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&in, ">contig%d sample=secret\nACGTACGT\n%s\n", i, anonBases(i))
		fmt.Fprintf(&want, ">%d\nACGTACGT%s\n", i, anonBases(i))
	}
	nodeID := createNodeWithFile(t, user1Auth, "contigs.fasta", in.Bytes())
	cleanupNode(t, user1Auth, nodeID)

	status, body := anonDownload(t, nodeID)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, want.String(), string(body))
}

// Without the filter the file comes back unchanged.
func TestAnonymizeFilterNotApplied(t *testing.T) {
	content := []byte("@read1 sample=secret\nACGT\n+\nIIII\n")
	nodeID := createNodeWithFile(t, user1Auth, "reads.fastq", content)
	cleanupNode(t, user1Auth, nodeID)

	resp := doRequest(t, "GET", "/node/"+nodeID+"?download", user1Auth, nil, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, content, body)
}

// SAM cannot be anonymized (the read names are inside the alignment lines),
// so the filter refuses it. The error of the filter does not reach the
// client: the response is 200 with an empty body (request/streamer.go), and
// no read name is sent.
func TestAnonymizeFilterSamRefused(t *testing.T) {
	content := []byte("@HD\tVN:1.6\tSO:unsorted\n@SQ\tSN:ref\tLN:45\n" +
		"secret1\t0\tref\t1\t60\t4M\t*\t0\t0\tACGT\tIIII\n" +
		"secret2\t0\tref\t5\t60\t4M\t*\t0\t0\tTTGG\tIIII\n")
	nodeID := createNodeWithFile(t, user1Auth, "aln.sam", content)
	cleanupNode(t, user1Auth, nodeID)

	status, body := anonDownload(t, nodeID)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "", string(body))
}
