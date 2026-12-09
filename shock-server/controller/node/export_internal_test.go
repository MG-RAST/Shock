package node

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

const expTestID = "0a1b2c3d-0000-4000-8000-00000000e001"

// expTestWrite creates dir/rel with content.
func expTestWrite(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	if !assert.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700)) || !assert.NoError(t, os.WriteFile(p, []byte(content), 0o600)) {
		t.FailNow()
	}
	return p
}

// expTestZip runs writeExportZip on nodeDir and returns the raw output, the
// error and the log lines.
func expTestZip(t *testing.T, w io.Writer, nodeDir string, roots []string) (error, []string) {
	t.Helper()
	data, err := openExportFile(filepath.Join(nodeDir, expTestID+".data"), roots)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	defer data.Close()
	var logs []string
	err = writeExportZip(w, expTestID, data, nodeDir, roots, true, func(m string) { logs = append(logs, m) })
	return err, logs
}

func expTestEntries(t *testing.T, b []byte) (map[string]string, []*zip.File) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		c, err := io.ReadAll(rc)
		rc.Close()
		assert.NoError(t, err)
		out[f.Name] = string(c)
	}
	return out, zr.File
}

// The zip holds the data file, the sidecar and the regular files directly in
// idx/; symlinks only if they stay in the node's data or cache dir.
func TestWriteExportZipEntries(t *testing.T) {
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	cacheDir := filepath.Join(t.TempDir(), expTestID)
	outside := t.TempDir()
	roots := []string{nodeDir, cacheDir}

	// cache mode: the data file is a link into the cache dir
	cached := expTestWrite(t, cacheDir, expTestID+".data", "the data")
	assert.NoError(t, os.MkdirAll(nodeDir, 0o700))
	assert.NoError(t, os.Symlink(cached, filepath.Join(nodeDir, expTestID+".data")))
	expTestWrite(t, nodeDir, expTestID+".bson", "the sidecar")
	real := expTestWrite(t, nodeDir, "idx/line.idx", "line index")
	expTestWrite(t, nodeDir, "idx/sub/deep.idx", "not exported: below a directory")
	expTestWrite(t, nodeDir, "parts/1", "not exported: parts")
	expTestWrite(t, nodeDir, "other.txt", "not exported: unknown file")
	secret := expTestWrite(t, outside, "secret", "not exported: outside")
	assert.NoError(t, os.Symlink(real, filepath.Join(nodeDir, "idx/inside.idx")))
	assert.NoError(t, os.Symlink(secret, filepath.Join(nodeDir, "idx/outside.idx")))
	assert.NoError(t, os.Symlink(filepath.Join(nodeDir, "missing"), filepath.Join(nodeDir, "idx/dangling.idx")))
	assert.NoError(t, os.Symlink(filepath.Join(nodeDir, "parts"), filepath.Join(nodeDir, "idx/dirlink")))

	var buf bytes.Buffer
	err, logs := expTestZip(t, &buf, nodeDir, roots)
	if !assert.NoError(t, err) {
		return
	}
	got, files := expTestEntries(t, buf.Bytes())
	assert.Equal(t, map[string]string{
		expTestID + ".data": "the data",
		expTestID + ".bson": "the sidecar",
		"idx/line.idx":      "line index",
		"idx/inside.idx":    "line index",
	}, got)
	assert.Equal(t, expTestID+".data", files[0].Name)
	assert.Equal(t, zip.Store, files[0].Method, "the data file is stored, not compressed")
	sort.Strings(logs)
	if assert.Len(t, logs, 4, "%v", logs) {
		assert.Contains(t, logs[0], "skipping idx/dangling.idx")
		assert.Contains(t, logs[1], "skipping idx/dirlink")
		assert.Contains(t, logs[2], "skipping idx/outside.idx")
		assert.Contains(t, logs[3], "skipping idx/sub")
	}
}

// For a reader that is neither admin nor owner (sidecar false) the sidecar is
// left out, silently; the data file and the index files are exported as ever.
func TestWriteExportZipWithoutSidecar(t *testing.T) {
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	roots := []string{nodeDir}
	expTestWrite(t, nodeDir, expTestID+".data", "the data")
	expTestWrite(t, nodeDir, expTestID+".bson", "the sidecar")
	expTestWrite(t, nodeDir, "idx/line.idx", "line index")
	// not the sidecar by another name either
	expTestWrite(t, nodeDir, "idx/"+expTestID+".bson", "an index file")

	for _, sidecar := range []bool{true, false} {
		data, err := openExportFile(filepath.Join(nodeDir, expTestID+".data"), roots)
		if !assert.NoError(t, err) {
			return
		}
		var buf bytes.Buffer
		var logs []string
		err = writeExportZip(&buf, expTestID, data, nodeDir, roots, sidecar, func(m string) { logs = append(logs, m) })
		data.Close()
		assert.NoError(t, err)
		assert.Empty(t, logs)
		want := map[string]string{
			expTestID + ".data":          "the data",
			"idx/line.idx":               "line index",
			"idx/" + expTestID + ".bson": "an index file",
		}
		if sidecar {
			want[expTestID+".bson"] = "the sidecar"
		}
		got, files := expTestEntries(t, buf.Bytes())
		assert.Equal(t, want, got, "sidecar=%v", sidecar)
		assert.Equal(t, expTestID+".data", files[0].Name)
		if !sidecar {
			assert.NotContains(t, buf.String(), "the sidecar")
		}
	}
}

// Without sidecar and idx/ the zip has the data file only; an idx that is a
// symlink to a directory elsewhere is not followed.
func TestWriteExportZipDataOnly(t *testing.T) {
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	outside := t.TempDir()
	expTestWrite(t, nodeDir, expTestID+".data", "the data")
	expTestWrite(t, outside, "x.idx", "not exported")

	var buf bytes.Buffer
	err, logs := expTestZip(t, &buf, nodeDir, []string{nodeDir})
	assert.NoError(t, err)
	assert.Empty(t, logs)
	got, _ := expTestEntries(t, buf.Bytes())
	assert.Equal(t, map[string]string{expTestID + ".data": "the data"}, got)

	assert.NoError(t, os.Symlink(outside, filepath.Join(nodeDir, "idx")))
	buf.Reset()
	err, logs = expTestZip(t, &buf, nodeDir, []string{nodeDir})
	assert.NoError(t, err)
	assert.Len(t, logs, 1)
	got, _ = expTestEntries(t, buf.Bytes())
	assert.Equal(t, map[string]string{expTestID + ".data": "the data"}, got)
}

// expTestFailWriter fails every write after the first limit bytes.
type expTestFailWriter struct {
	buf   bytes.Buffer
	limit int
}

func (w *expTestFailWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		return 0, errors.New("client gone")
	}
	return w.buf.Write(p)
}

// After a write error the zip is not finished: what was sent is not a valid
// archive.
func TestWriteExportZipBrokenOnError(t *testing.T) {
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	expTestWrite(t, nodeDir, expTestID+".data", string(bytes.Repeat([]byte("d"), 1<<20)))
	expTestWrite(t, nodeDir, expTestID+".bson", string(bytes.Repeat([]byte("b"), 1<<20)))

	// fails within the sidecar, after the data file went out completely
	w := &expTestFailWriter{limit: 1<<20 + 4096}
	err, _ := expTestZip(t, w, nodeDir, []string{nodeDir})
	assert.Error(t, err)
	assert.Greater(t, w.buf.Len(), 1<<19)
	_, zerr := zip.NewReader(bytes.NewReader(w.buf.Bytes()), int64(w.buf.Len()))
	assert.Error(t, zerr, "a truncated export must not read as a zip")
}

// expTestHookWriter calls hook before its first write and then keeps
// writing.
type expTestHookWriter struct {
	buf  bytes.Buffer
	hook func()
}

func (w *expTestHookWriter) Write(p []byte) (int, error) {
	if w.hook != nil {
		w.hook()
		w.hook = nil
	}
	return w.buf.Write(p)
}

// A data file that changes size during the copy, while the client keeps
// receiving, gives an error and an output that is not a valid zip.
func TestWriteExportZipBrokenOnSizeChange(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(p string) error
	}{
		{"grows", func(p string) error {
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.Write(bytes.Repeat([]byte("g"), 1000))
			return err
		}},
		{"shrinks", func(p string) error { return os.Truncate(p, 1<<19) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			nodeDir := filepath.Join(t.TempDir(), expTestID)
			data := expTestWrite(t, nodeDir, expTestID+".data", string(bytes.Repeat([]byte("d"), 1<<20)))
			expTestWrite(t, nodeDir, expTestID+".bson", "the sidecar")
			w := &expTestHookWriter{hook: func() { assert.NoError(t, c.change(data)) }}
			err, _ := expTestZip(t, w, nodeDir, []string{nodeDir})
			assert.ErrorContains(t, err, "changed during the export")
			assert.Nil(t, w.hook, "changed during the copy")
			_, zerr := zip.NewReader(bytes.NewReader(w.buf.Bytes()), int64(w.buf.Len()))
			assert.Error(t, zerr, "an export with a changed file must not read as a zip")
		})
	}
}

// After Node.Delete handed a cached data file over (cache mode), the new
// owner's data file links to <uuid>.data in the deleted node's cache dir: it
// is exported. No other file in PATH_CACHE is, nor such a link for an index
// file.
func TestOpenExportDataFileHandOver(t *testing.T) {
	prevCache := conf.PATH_CACHE
	t.Cleanup(func() { conf.PATH_CACHE = prevCache })
	conf.PATH_CACHE = t.TempDir()
	deleted := "0a1b2c3d-0000-4000-8000-00000000e0de"
	other := "0a1b2c3d-0000-4000-8000-00000000e0df"
	deletedDir := filepath.Join(conf.PATH_CACHE, "0a", "1b", "2c", deleted)
	handed := expTestWrite(t, deletedDir, deleted+".data", "handed over")
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	roots := []string{nodeDir, filepath.Join(conf.PATH_CACHE, "0a", "1b", "2c", expTestID)}
	assert.NoError(t, os.MkdirAll(nodeDir, 0o700))
	link := func(target, name string) string {
		p := filepath.Join(nodeDir, name)
		assert.NoError(t, os.Symlink(target, p))
		return p
	}

	dataLink := link(handed, expTestID+".data")
	f, err := openExportDataFile(dataLink, roots)
	if assert.NoError(t, err) {
		b, _ := io.ReadAll(f)
		f.Close()
		assert.Equal(t, "handed over", string(b))
	}
	var buf bytes.Buffer
	err, _ = expTestZipData(t, &buf, nodeDir, roots)
	assert.NoError(t, err)
	got, _ := expTestEntries(t, buf.Bytes())
	assert.Equal(t, map[string]string{expTestID + ".data": "handed over"}, got)

	// openExportFile (sidecar, index files) does not accept it
	_, err = openExportFile(dataLink, roots)
	assert.ErrorIs(t, err, errExportSkip)

	outside := t.TempDir()
	for _, c := range []struct{ name, target string }{
		{"index file", expTestWrite(t, deletedDir, "idx/record.idx", "x")},
		{"other name", expTestWrite(t, deletedDir, other+".data", "x")},
		{"wrong prefix dirs", expTestWrite(t, filepath.Join(conf.PATH_CACHE, "ff", "1b", "2c", deleted), deleted+".data", "x")},
		{"too deep", expTestWrite(t, filepath.Join(deletedDir, "0a", "1b", "2c", deleted), deleted+".data", "x")},
		{"outside", expTestWrite(t, filepath.Join(outside, "0a", "1b", "2c", deleted), deleted+".data", "x")},
	} {
		_, err = openExportDataFile(link(c.target, c.name), roots)
		assert.ErrorIs(t, err, errExportSkip, c.name)
	}
	assert.NoError(t, os.MkdirAll(filepath.Join(conf.PATH_CACHE, "0a", "1b", "2c", other, other+".data"), 0o700))
	_, err = openExportDataFile(link(filepath.Join(conf.PATH_CACHE, "0a", "1b", "2c", other, other+".data"), "dir"), roots)
	assert.ErrorIs(t, err, errExportSkip, "a directory")

	conf.PATH_CACHE = ""
	_, err = openExportDataFile(dataLink, roots[:1])
	assert.ErrorIs(t, err, errExportSkip, "no cache_path")
}

// expTestZipData is expTestZip with the data file opened as exportNode does.
func expTestZipData(t *testing.T, w io.Writer, nodeDir string, roots []string) (error, []string) {
	t.Helper()
	data, err := openExportDataFile(filepath.Join(nodeDir, expTestID+".data"), roots)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	defer data.Close()
	var logs []string
	err = writeExportZip(w, expTestID, data, nodeDir, roots, true, func(m string) { logs = append(logs, m) })
	return err, logs
}

func TestOpenExportFile(t *testing.T) {
	nodeDir := filepath.Join(t.TempDir(), expTestID)
	outside := t.TempDir()
	roots := []string{nodeDir}
	file := expTestWrite(t, nodeDir, "f", "x")
	secret := expTestWrite(t, outside, "secret", "x")
	link := func(target, name string) string {
		p := filepath.Join(nodeDir, name)
		assert.NoError(t, os.Symlink(target, p))
		return p
	}

	f, err := openExportFile(file, roots)
	if assert.NoError(t, err) {
		f.Close()
	}
	f, err = openExportFile(link(file, "in"), roots)
	if assert.NoError(t, err) {
		f.Close()
	}
	// a relative link through .. that ends outside
	_, err = openExportFile(link("../"+filepath.Base(nodeDir)+"/../../"+filepath.Base(outside)+"/secret", "rel"), roots)
	assert.Error(t, err)
	_, err = openExportFile(link(secret, "out"), roots)
	assert.ErrorIs(t, err, errExportSkip)
	// a directory next to the node dir whose name starts with the node dir's
	sibling := expTestWrite(t, nodeDir+"-other", "f", "x")
	_, err = openExportFile(link(sibling, "sibling"), roots)
	assert.ErrorIs(t, err, errExportSkip)
	_, err = openExportFile(nodeDir, roots)
	assert.ErrorIs(t, err, errExportSkip, "a directory")
	_, err = openExportFile(link(nodeDir, "dir"), roots)
	assert.Error(t, err)
	_, err = openExportFile(filepath.Join(nodeDir, "none"), roots)
	assert.True(t, os.IsNotExist(err))
	_, err = openExportFile(link(filepath.Join(nodeDir, "none"), "dangling"), roots)
	assert.True(t, os.IsNotExist(err), "%v", err)
}
