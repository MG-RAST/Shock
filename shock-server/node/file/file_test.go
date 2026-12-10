package file_test

import (
	"io"
	"io/ioutil"
	"os"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// TestFormFile tests the FormFile struct and its methods
func TestFormFile(t *testing.T) {
	// Create a temporary file for testing
	tempDir, err := ioutil.TempDir("", "shock-test")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	defer os.RemoveAll(tempDir)

	// Create a test file
	testContent := []byte("test file content")
	testFilePath := tempDir + "/test_file.txt"
	err = ioutil.WriteFile(testFilePath, testContent, 0644)
	if err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}

	// Create a FormFile
	formFile := file.FormFile{
		Name: "test_file.txt",
		Path: testFilePath,
		Checksum: map[string]string{
			"md5": "test_checksum",
		},
	}

	// Verify FormFile properties
	assert.Equal(t, "test_file.txt", formFile.Name, "FormFile name should match")
	assert.Equal(t, testFilePath, formFile.Path, "FormFile path should match")
	assert.Equal(t, "test_checksum", formFile.Checksum["md5"], "FormFile checksum should match")

	// Test Remove method
	formFile.Remove()
	_, err = os.Stat(testFilePath)
	assert.True(t, os.IsNotExist(err), "File should be removed")
}

// TestFormFiles tests the FormFiles map and its methods
func TestFormFiles(t *testing.T) {
	// Create temporary files for testing
	tempDir, err := ioutil.TempDir("", "shock-test")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	defer os.RemoveAll(tempDir)

	// Create test files
	testFile1Path := tempDir + "/test_file1.txt"
	testFile2Path := tempDir + "/test_file2.txt"
	err = ioutil.WriteFile(testFile1Path, []byte("test file 1 content"), 0644)
	if err != nil {
		t.Fatalf("Failed to write test file 1: %v", err)
	}
	err = ioutil.WriteFile(testFile2Path, []byte("test file 2 content"), 0644)
	if err != nil {
		t.Fatalf("Failed to write test file 2: %v", err)
	}

	// Create FormFiles
	formFiles := file.FormFiles{
		"file1": file.FormFile{
			Name: "test_file1.txt",
			Path: testFile1Path,
		},
		"file2": file.FormFile{
			Name: "test_file2.txt",
			Path: testFile2Path,
		},
	}

	// Verify FormFiles
	assert.Equal(t, 2, len(formFiles), "FormFiles should have 2 entries")
	assert.Equal(t, "test_file1.txt", formFiles["file1"].Name, "FormFile 1 name should match")
	assert.Equal(t, "test_file2.txt", formFiles["file2"].Name, "FormFile 2 name should match")

	// Test RemoveAllFormFiles
	file.RemoveAllFormFiles(formFiles)
	_, err = os.Stat(testFile1Path)
	assert.True(t, os.IsNotExist(err), "File 1 should be removed")
	_, err = os.Stat(testFile2Path)
	assert.True(t, os.IsNotExist(err), "File 2 should be removed")
}

// TestMultiReaderAt tests the MultiReaderAt implementation
func TestMultiReaderAt(t *testing.T) {
	// Create test data
	data1 := []byte("first part of data")
	data2 := []byte("second part of data")
	data3 := []byte("third part of data")
	allData := append(append(append([]byte{}, data1...), data2...), data3...)

	// Test Read method - reads sequentially through all readers via io.ReadAll
	// Note: Read() consumes readers, so we create a separate MultiReaderAt for this
	t.Run("ReadAll", func(t *testing.T) {
		r1 := file.NewTestReaderAt("file1.txt", data1)
		r2 := file.NewTestReaderAt("file2.txt", data2)
		r3 := file.NewTestReaderAt("file3.txt", data3)
		mr, err := file.MultiReaderAt(r1, r2, r3)
		assert.NoError(t, err)

		allBytes, err := io.ReadAll(mr)
		assert.NoError(t, err, "ReadAll should not error")
		assert.Equal(t, allData, allBytes, "ReadAll should return all concatenated data")
	})

	// Test ReadAt method (does not consume readers like Read does)
	t.Run("ReadAt", func(t *testing.T) {
		r1 := file.NewTestReaderAt("file1.txt", data1)
		r2 := file.NewTestReaderAt("file2.txt", data2)
		r3 := file.NewTestReaderAt("file3.txt", data3)
		mr, err := file.MultiReaderAt(r1, r2, r3)
		assert.NoError(t, err)

		// Read from the beginning
		buffer := make([]byte, 10)
		n, err := mr.ReadAt(buffer, 0)
		assert.NoError(t, err, "ReadAt should not error")
		assert.Equal(t, 10, n, "ReadAt should return requested amount")
		assert.Equal(t, data1[:10], buffer, "ReadAt data should match")

		// Read across boundaries
		buffer = make([]byte, 10)
		n, err = mr.ReadAt(buffer, int64(len(data1)-5))
		assert.NoError(t, err, "ReadAt should not error")
		assert.Equal(t, 10, n, "ReadAt should return requested amount")
		expected := append(append([]byte{}, data1[len(data1)-5:]...), data2[:5]...)
		assert.Equal(t, expected, buffer, "ReadAt data should match")

		// Read from the end
		buffer = make([]byte, 5)
		n, err = mr.ReadAt(buffer, int64(len(data1)+len(data2)+len(data3)-5))
		assert.NoError(t, err, "ReadAt should not error")
		assert.Equal(t, 5, n, "ReadAt should return requested amount")
		assert.Equal(t, data3[len(data3)-5:], buffer, "ReadAt data should match")

		// Read beyond the end
		buffer = make([]byte, 10)
		n, err = mr.ReadAt(buffer, int64(len(data1)+len(data2)+len(data3)))
		assert.Equal(t, io.EOF, err, "ReadAt beyond end should return EOF")
		assert.Equal(t, 0, n, "ReadAt beyond end should return 0 bytes")
	})
}

// Note: testReaderAt was moved to file.go as an exported function NewTestReaderAt.
// Tests above use file.NewTestReaderAt directly.

// statReader is a ReaderAt with a given Stat result that counts its Close calls.
type statReader struct {
	file.ReaderAt
	fi     os.FileInfo
	err    error
	closed int
}

func (r *statReader) Stat() (os.FileInfo, error) { return r.fi, r.err }
func (r *statReader) Close() error               { r.closed++; return nil }

// closeCounter wraps a ReaderAt and counts its Close calls.
type closeCounter struct {
	file.ReaderAt
	closed int
}

func (r *closeCounter) Close() error { r.closed++; return r.ReaderAt.Close() }

// A MultiReaderAt can be a reader of another one (a virtual node with a
// virtual source): it used to panic on the nil FileInfo of the inner one.
func TestMultiReaderAtNested(t *testing.T) {
	d1, d2, d3, d4 := []byte("first\n"), []byte(""), []byte("third part\n"), []byte("4\n")
	all := string(d1) + string(d2) + string(d3) + string(d4)
	newOuter := func(t *testing.T) (file.ReaderAt, []*closeCounter) {
		t.Helper()
		cs := []*closeCounter{}
		for i, d := range [][]byte{d1, d2, d3, d4} {
			cs = append(cs, &closeCounter{ReaderAt: file.NewTestReaderAt(string(rune('a'+i)), d)})
		}
		inner, err := file.MultiReaderAt(cs[0], cs[1])
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		middle, err := file.MultiReaderAt(inner, cs[2])
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		outer, err := file.MultiReaderAt(middle, cs[3])
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		return outer, cs
	}

	outer, cs := newOuter(t)
	fi, err := outer.Stat()
	if assert.NoError(t, err) && assert.NotNil(t, fi) {
		assert.Equal(t, int64(len(all)), fi.Size())
	}
	// every range, also past the end
	for off := 0; off <= len(all)+1; off++ {
		for l := 0; l <= len(all)+2-off; l++ {
			p := make([]byte, l)
			n, err := outer.ReadAt(p, int64(off))
			want := ""
			if off < len(all) {
				want = all[off:]
			}
			if len(want) > l {
				want = want[:l]
			}
			assert.Equal(t, want, string(p[:n]), "off %d len %d", off, l)
			if n < l {
				assert.Equal(t, io.EOF, err, "off %d len %d", off, l)
			} else {
				assert.True(t, err == nil || err == io.EOF, "off %d len %d: %v", off, l, err)
			}
		}
	}
	_, err = outer.ReadAt(make([]byte, 3), -1)
	assert.Error(t, err, "negative offset")

	// as io.SectionReader in the download handlers
	b, err := io.ReadAll(io.NewSectionReader(outer, 3, 10))
	assert.NoError(t, err)
	assert.Equal(t, all[3:13], string(b))

	// Close closes the readers at every depth
	assert.NoError(t, outer.Close())
	for i, c := range cs {
		assert.Equal(t, 1, c.closed, "reader %d", i)
	}

	// Read, on a fresh one: Read consumes the readers
	outer, cs = newOuter(t)
	b, err = io.ReadAll(outer)
	assert.NoError(t, err)
	assert.Equal(t, all, string(b))
	// the consumed readers are closed as well
	assert.NoError(t, outer.Close())
	for i, c := range cs {
		assert.Equal(t, 1, c.closed, "reader %d", i)
	}
}

// No readers (a virtual node without sources): an empty file instead of a panic.
func TestMultiReaderAtEmpty(t *testing.T) {
	mr, err := file.MultiReaderAt()
	if !assert.NoError(t, err) {
		return
	}
	fi, err := mr.Stat()
	assert.NoError(t, err)
	assert.Equal(t, int64(0), fi.Size())
	n, err := mr.ReadAt(make([]byte, 4), 0)
	assert.Equal(t, 0, n)
	assert.Equal(t, io.EOF, err)
	b, err := io.ReadAll(mr)
	assert.NoError(t, err)
	assert.Empty(t, b)
	assert.NoError(t, mr.Close())

	// nested
	outer, err := file.MultiReaderAt(mr, file.NewTestReaderAt("x", []byte("xy")))
	if assert.NoError(t, err) {
		b, err = io.ReadAll(io.NewSectionReader(outer, 0, 2))
		assert.NoError(t, err)
		assert.Equal(t, "xy", string(b))
	}
}

// A reader that cannot be stat'ed is an error, not a panic on a nil FileInfo.
func TestMultiReaderAtStatError(t *testing.T) {
	ok := file.NewTestReaderAt("ok", []byte("ok"))
	for _, bad := range []*statReader{{err: os.ErrClosed}, {}} {
		mr, err := file.MultiReaderAt(ok, bad)
		assert.Error(t, err)
		assert.Nil(t, mr)
		// the caller closes the readers
		assert.Equal(t, 0, bad.closed)
	}
}
