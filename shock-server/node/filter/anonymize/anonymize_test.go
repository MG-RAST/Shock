package anonymize_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/filter/anonymize"
	"github.com/MG-RAST/Shock/shock-server/test/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// makeFastq builds a FASTQ file with n records whose IDs are anonymized by
// the filter into 1..n. The byte count of the formatted output is:
//
//	36 bytes of fixed sequence/quality per record + len("@<i>\n").
func makeFastq(n int) []byte {
	var buf bytes.Buffer
	for i := 0; i < n; i++ {
		buf.WriteString(fmt.Sprintf("@seq%d\nACGTACGTACGTACGT\n+\nIIIIIIIIIIIIIIII\n", i))
	}
	return buf.Bytes()
}

// expectedAnonymizedFastq is the byte-for-byte result of anonymizing makeFastq(n).
func expectedAnonymizedFastq(n int) []byte {
	var buf bytes.Buffer
	for i := 1; i <= n; i++ {
		buf.WriteString(fmt.Sprintf("@%d\nACGTACGTACGTACGT\n+\nIIIIIIIIIIIIIIII\n", i))
	}
	return buf.Bytes()
}

// TestNewReader tests creating a new anonymize reader.
func TestNewReader(t *testing.T) {
	reader := util.NewInMemoryFile("input.fastq", makeFastq(2))
	anonymizeReader := anonymize.NewReader(reader)
	assert.NotNil(t, anonymizeReader, "Anonymize reader should not be nil")
}

// TestRead verifies the full-stream behavior: sequence IDs are replaced with
// sequential numbers while the sequence and quality lines are preserved.
func TestRead(t *testing.T) {
	testData := []byte("@seq1 description\nACGT\n+\nIIII\n@seq2 another description\nTGCA\n+\nHHHH\n")
	reader := util.NewInMemoryFile("input.fastq", testData)
	anonymizeReader := anonymize.NewReader(reader)

	output, err := io.ReadAll(anonymizeReader)
	require.NoError(t, err, "Reading from anonymize reader should not error")

	assert.NotContains(t, string(output), "seq1", "Output should not contain original sequence ID")
	assert.NotContains(t, string(output), "seq2", "Output should not contain original sequence ID")
	assert.Contains(t, string(output), "@1\n", "Output should contain numeric ID 1")
	assert.Contains(t, string(output), "@2\n", "Output should contain numeric ID 2")
	assert.Contains(t, string(output), "ACGT", "Output should contain sequence data")
	assert.Contains(t, string(output), "TGCA", "Output should contain sequence data")
}

// TestReadWithOverflow reads a large FASTQ through a small buffer, forcing the
// overflow path on every record. It asserts the streaming semantics: the
// concatenated chunks must be byte-for-byte identical to a single full read,
// every record must be present exactly once with its anonymized ID, and no
// chunk may exceed the caller's buffer. It deliberately avoids asserting an
// exact first-read size, which is an internal buffering detail.
func TestReadWithOverflow(t *testing.T) {
	const records = 100
	data := makeFastq(records)

	// Full read as the reference result.
	fullReader := anonymize.NewReader(util.NewInMemoryFile("large.fastq", data))
	full, err := io.ReadAll(fullReader)
	require.NoError(t, err)
	assert.Equal(t, expectedAnonymizedFastq(records), full, "Full stream should be anonymized in order")
	assert.Equal(t, records, strings.Count(string(full), "@"), "Every record should be present exactly once")

	// Chunked read with a buffer smaller than a single formatted record.
	chunkReader := anonymize.NewReader(util.NewInMemoryFile("large.fastq", data))
	small := make([]byte, 30)
	var collected bytes.Buffer
	for {
		n, err := chunkReader.Read(small)
		assert.LessOrEqual(t, n, len(small), "Read must not exceed the caller's buffer")
		collected.Write(small[:n])
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "Reading should not error")
	}

	assert.Equal(t, full, collected.Bytes(), "Chunked reads must be byte-identical to a full read")
}

// TestClose tests closing the anonymize reader.
func TestClose(t *testing.T) {
	reader := util.NewInMemoryFile("input.fastq", makeFastq(1))
	anonymizeReader := anonymize.NewReader(reader)
	err := anonymizeReader.(io.Closer).Close()
	assert.NoError(t, err, "Closing reader should not error")
}

// TestSequenceCounter tests that sequence IDs are properly incremented.
func TestSequenceCounter(t *testing.T) {
	testData := []byte("@seq1\nACGT\n+\nIIII\n@seq2\nTGCA\n+\nHHHH\n@seq3\nGGGG\n+\nJJJJ\n")
	reader := util.NewInMemoryFile("input.fastq", testData)
	anonymizeReader := anonymize.NewReader(reader)

	output, err := io.ReadAll(anonymizeReader)
	require.NoError(t, err)

	outputStr := string(output)
	assert.Contains(t, outputStr, "@1\n", "First numeric ID")
	assert.Contains(t, outputStr, "@2\n", "Second numeric ID")
	assert.Contains(t, outputStr, "@3\n", "Third numeric ID")

	pos1 := bytes.Index(output, []byte("@1\n"))
	pos2 := bytes.Index(output, []byte("@2\n"))
	pos3 := bytes.Index(output, []byte("@3\n"))
	assert.Less(t, pos1, pos2, "First ID should appear before second ID")
	assert.Less(t, pos2, pos3, "Second ID should appear before third ID")
}

// TestErrorHandling tests error handling in the anonymize reader.
func TestErrorHandling(t *testing.T) {
	testData := []byte("This is not a valid sequence file")
	reader := util.NewInMemoryFile("input.txt", testData)
	anonymizeReader := anonymize.NewReader(reader)

	_, err := io.ReadAll(anonymizeReader)
	assert.Error(t, err, "Reading invalid data should error")
}

// TestEmptyData tests the anonymize reader with empty data.
func TestEmptyData(t *testing.T) {
	reader := util.NewInMemoryFile("empty.fastq", []byte{})
	anonymizeReader := anonymize.NewReader(reader)

	output, err := io.ReadAll(anonymizeReader)
	assert.NoError(t, err, "Reading empty data should not error")
	assert.Empty(t, output, "Output should be empty for empty input")
}

// TestMultipleFormats tests the anonymize reader with different sequence formats.
func TestMultipleFormats(t *testing.T) {
	// FASTA format. The generic reader emits the first record with a numeric ID.
	fastaData := []byte(">seq1 description\nACGT\n>seq2 another description\nTGCA\n")
	fastaReader := util.NewInMemoryFile("input.fasta", fastaData)
	fastaOutput, err := io.ReadAll(anonymize.NewReader(fastaReader))
	assert.NoError(t, err, "Reading FASTA data should not error")
	assert.NotContains(t, string(fastaOutput), "seq1", "Output should not contain original sequence ID")
	assert.Contains(t, string(fastaOutput), ">1\n", "Output should contain numeric ID")

	// FASTQ format.
	fastqData := []byte("@seq1\nACGT\n+\nIIII\n@seq2\nTGCA\n+\nHHHH\n")
	fastqReader := util.NewInMemoryFile("input.fastq", fastqData)
	fastqOutput, err := io.ReadAll(anonymize.NewReader(fastqReader))
	assert.NoError(t, err, "Reading FASTQ data should not error")
	assert.NotContains(t, string(fastqOutput), "seq1", "Output should not contain original sequence ID")
	assert.NotContains(t, string(fastqOutput), "seq2", "Output should not contain original sequence ID")
	assert.Contains(t, string(fastqOutput), "@1\n", "Output should contain numeric ID 1")
	assert.Contains(t, string(fastqOutput), "@2\n", "Output should contain numeric ID 2")
}
