package node

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// naMem is the collection NodeArchives in memory.
type naMem struct {
	mu      sync.Mutex
	recs    map[string]*nodeArchive
	ensures int
	markErr error
	dues    int
}

func (m *naMem) ensureIndexes() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensures++
	return nil
}

func (m *naMem) markDirty(ids []string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.markErr != nil {
		return m.markErr
	}
	for _, id := range ids {
		r := m.recs[id]
		if r == nil {
			r = &nodeArchive{Id: id}
			m.recs[id] = r
		}
		if r.DirtySince == nil || now.Before(*r.DirtySince) {
			at := now
			r.DirtySince = &at
		}
		r.Saves++
	}
	return nil
}

func (m *naMem) due(cutoff time.Time, now time.Time, limit int, skip []string) (batch []nodeArchive, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dues++
	skipped := map[string]bool{}
	for _, id := range skip {
		skipped[id] = true
	}
	for _, r := range m.recs {
		if !skipped[r.Id] && r.DirtySince != nil && !r.DirtySince.After(cutoff) && (r.NextTry == nil || !r.NextTry.After(now)) {
			batch = append(batch, *r)
		}
	}
	sort.Slice(batch, func(i, j int) bool {
		if !batch[i].DirtySince.Equal(*batch[j].DirtySince) {
			return batch[i].DirtySince.Before(*batch[j].DirtySince)
		}
		return batch[i].Id < batch[j].Id
	})
	if len(batch) > limit {
		batch = batch[:limit]
	}
	return batch, nil
}

func (m *naMem) get(id string) (*nodeArchive, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[id]
	if r == nil {
		return nil, nil
	}
	c := *r
	return &c, nil
}

func (m *naMem) archived(id string, saves int64, up *nodeArchive) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[id]
	if r == nil {
		return false, nil
	}
	r.Tries, r.LastError, r.NextTry = 0, "", nil
	if up != nil {
		r.Location, r.Bucket, r.URL, r.Sha256, r.Size, r.ETag, r.UploadedAt = up.Location, up.Bucket, up.URL, up.Sha256, up.Size, up.ETag, up.UploadedAt
	}
	if r.Saves == saves {
		r.DirtySince = nil
	}
	return true, nil
}

func (m *naMem) failed(id string, msg string, next time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.recs[id]; r != nil {
		r.Tries++
		r.LastError = msg
		r.NextTry = &next
	}
	return nil
}

func (m *naMem) remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recs, id)
	return nil
}

// rec returns the record of id (zero and false if there is none).
func (m *naMem) rec(id string) (nodeArchive, bool) {
	r, _ := m.get(id)
	if r == nil {
		return nodeArchive{}, false
	}
	return *r, true
}

// naBucket stands in for the default location: s3UploadArchive stores the
// archive under its object name, unless err is set; during runs inside the
// upload (after the archive was read).
type naBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads []string
	err     error
	during  func()
}

func (b *naBucket) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.uploads)
}

func (b *naBucket) object(name string) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objects[name]
	return o, ok
}

// naT is the setup of a test: archives on (auto_upload, auto_upload_node_dir,
// default location "s3" of type S3 with a bucket and URL), the records in
// memory (m), the bucket stand-in (b), a node store that deletes nodes (ds),
// fresh data and cache directories, and the logs of the archive code.
type naT struct {
	ds   *delStore
	m    *naMem
	b    *naBucket
	mu   sync.Mutex
	errs []string
}

func naSetup(t *testing.T, ds *delStore) *naT {
	t.Helper()
	prevData, prevUp, prevDir, prevLoc := conf.PATH_DATA, conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION
	prevStore, prevUpload, prevInfo, prevErr, prevWake := arStore, s3UploadArchive, naInfof, naErrorf, archiveWake
	t.Cleanup(func() {
		conf.PATH_DATA, conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION = prevData, prevUp, prevDir, prevLoc
		arStore, s3UploadArchive, naInfof, naErrorf, archiveWake = prevStore, prevUpload, prevInfo, prevErr, prevWake
	})
	conf.PATH_DATA = t.TempDir()
	mustOK(t, os.MkdirAll(filepath.Join(conf.PATH_DATA, "temp"), 0700))
	conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION = true, true, "s3"
	conf.LocationsMap["s3"].Bucket, conf.LocationsMap["s3"].URL = "data", "http://s3a:9000"
	e := &naT{ds: ds, m: &naMem{recs: map[string]*nodeArchive{}}, b: &naBucket{objects: map[string][]byte{}}}
	arStore = e.m
	archiveWake = nil
	naInfof = func(string, ...interface{}) {}
	naErrorf = func(format string, a ...interface{}) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.errs = append(e.errs, fmt.Sprintf(format, a...))
	}
	s3UploadArchive = func(name string, path string, lc *conf.LocationConfig) (string, error) {
		body, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		e.b.mu.Lock()
		e.b.uploads = append(e.b.uploads, name+"@"+lc.ID)
		during, uerr := e.b.during, e.b.err
		e.b.mu.Unlock()
		if during != nil {
			during()
		}
		if uerr != nil {
			return "", uerr
		}
		e.b.mu.Lock()
		e.b.objects[name] = body
		e.b.mu.Unlock()
		return fmt.Sprintf("%x", md5.Sum(body)), nil
	}
	return e
}

// naEnv is naSetup over the eviction configuration and an empty delStore.
func naEnv(t *testing.T) *naT {
	t.Helper()
	useEvictionConf(t)
	ds := &delStore{guardStore: &guardStore{memStore: &memStore{nodes: map[string]*Node{}}}, failSave: map[string]error{}, saveScript: map[string][]error{}}
	prev := store
	store = ds
	t.Cleanup(func() { store = prev })
	return naSetup(t, ds)
}

func (e *naT) logged() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.errs...)
}

// naNode creates node id with its directory and saves it (which writes
// <id>.bson); with data it also gets a data file and a parts directory.
func naNode(t *testing.T, id string, data bool) *Node {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	mustOK(t, n.Mkdir())
	if data {
		mustOK(t, os.WriteFile(filepath.Join(n.Path(), id+".data"), []byte("the data file"), 0600))
		mustOK(t, os.MkdirAll(filepath.Join(n.Path(), "parts"), 0700))
		mustOK(t, os.WriteFile(filepath.Join(n.Path(), "parts", "1"), []byte("part"), 0600))
		n.File.Size = 13
	}
	mustOK(t, n.Save())
	return n
}

// naWrite writes body to the file rel in the node directory of id.
func naWrite(t *testing.T, id string, rel string, body string) {
	t.Helper()
	p := filepath.Join(getPath(id), rel)
	mustOK(t, os.MkdirAll(filepath.Dir(p), 0700))
	mustOK(t, os.WriteFile(p, []byte(body), 0600))
}

// naZip returns the entries (name -> content) of a zip and their names in
// zip order; it checks every entry's modification time and method.
func naZip(t *testing.T, b []byte) (map[string]string, []string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	mustOK(t, err)
	files, names := map[string]string{}, []string{}
	for _, f := range zr.File {
		assert.True(t, f.Modified.Equal(archiveModTime), "%s modified %s", f.Name, f.Modified)
		assert.Equal(t, zip.Deflate, f.Method, f.Name)
		rc, err := f.Open()
		mustOK(t, err)
		body, err := io.ReadAll(rc)
		rc.Close()
		mustOK(t, err)
		files[f.Name] = string(body)
		names = append(names, f.Name)
	}
	return files, names
}

// naBuild builds the node archive of id and returns its bytes.
func naBuild(t *testing.T, id string) []byte {
	t.Helper()
	path, sum, size, err := buildNodeArchive(id)
	mustOK(t, err)
	defer os.Remove(path)
	b, err := os.ReadFile(path)
	mustOK(t, err)
	assert.Equal(t, int64(len(b)), size)
	assert.Equal(t, fmt.Sprintf("%x", sha256Sum(b)), sum)
	assert.Equal(t, filepath.Join(conf.PATH_DATA, "temp"), filepath.Dir(path))
	return b
}

// The archive of a plain node holds only <id>.bson: not the data file, not
// parts/, not a temporary index file. The same content gives the same bytes,
// also after the files' modification times changed, and the archive unpacks
// with Unzip (the unpacking of <id>.idx.zip downloads).
func TestNaArchivePlainNodeDeterministic(t *testing.T) {
	naEnv(t)
	id := uid("na-plain")
	naNode(t, id, true)
	naWrite(t, id, "idx/record.123456.tmp", "being built")

	first := naBuild(t, id)
	files, names := naZip(t, first)
	assert.Equal(t, []string{id + ".bson"}, names)
	sidecar, err := os.ReadFile(filepath.Join(getPath(id), id+".bson"))
	mustOK(t, err)
	assert.Equal(t, string(sidecar), files[id+".bson"])

	later := time.Now().Add(time.Hour)
	mustOK(t, os.Chtimes(filepath.Join(getPath(id), id+".bson"), later, later))
	assert.Equal(t, first, naBuild(t, id), "same content, same bytes")

	dest := t.TempDir()
	path, _, _, err := buildNodeArchive(id)
	mustOK(t, err)
	defer os.Remove(path)
	unpacked, err := Unzip(path, dest)
	mustOK(t, err)
	assert.Equal(t, []string{filepath.Join(dest, id+".bson")}, unpacked)
}

// A node with indexes: every regular file below idx/, also in a
// subdirectory, as idx/<path>, sorted by name; a changed index changes the
// bytes.
func TestNaArchiveIndexes(t *testing.T) {
	naEnv(t)
	id := uid("na-indexes")
	naNode(t, id, true)
	naWrite(t, id, "idx/record.idx", "record index")
	naWrite(t, id, "idx/column1.idx", "column index")
	naWrite(t, id, "idx/sub/a.idx", "nested")

	b := naBuild(t, id)
	files, names := naZip(t, b)
	assert.Equal(t, []string{id + ".bson", "idx/column1.idx", "idx/record.idx", "idx/sub/a.idx"}, names)
	assert.Equal(t, "record index", files["idx/record.idx"])
	assert.Equal(t, "nested", files["idx/sub/a.idx"])

	naWrite(t, id, "idx/record.idx", "record index, rebuilt")
	assert.NotEqual(t, b, naBuild(t, id))
}

// A subset node: <id>.subset.idx and its index in idx/ next to <id>.bson.
func TestNaArchiveSubsetNode(t *testing.T) {
	naEnv(t)
	id := uid("na-subset")
	naNode(t, id, false)
	naWrite(t, id, id+".subset.idx", "subset definition")
	naWrite(t, id, "idx/parent.idx", "subset index")

	files, names := naZip(t, naBuild(t, id))
	assert.Equal(t, []string{id + ".bson", id + ".subset.idx", "idx/parent.idx"}, names)
	assert.Equal(t, "subset definition", files[id+".subset.idx"])
}

// idx as a symlink to the idx directory of the node's cache directory (as
// handleIdxZipFile makes it) is followed; a symlink idx to any other
// directory is not.
func TestNaArchiveIdxSymlinkIntoCache(t *testing.T) {
	naEnv(t)
	id := uid("na-idx-cache")
	naNode(t, id, false)
	cacheIdx := filepath.Join(uuid2CachePath(id), "idx")
	mustOK(t, os.MkdirAll(cacheIdx, 0700))
	mustOK(t, os.WriteFile(filepath.Join(cacheIdx, "record.idx"), []byte("cached index"), 0600))
	mustOK(t, os.RemoveAll(filepath.Join(getPath(id), "idx")))
	mustOK(t, os.Symlink(cacheIdx, filepath.Join(getPath(id), "idx")))

	files, names := naZip(t, naBuild(t, id))
	assert.Equal(t, []string{id + ".bson", "idx/record.idx"}, names)
	assert.Equal(t, "cached index", files["idx/record.idx"])

	other := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(other, "foreign.idx"), []byte("FOREIGN"), 0600))
	mustOK(t, os.Remove(filepath.Join(getPath(id), "idx")))
	mustOK(t, os.Symlink(other, filepath.Join(getPath(id), "idx")))
	_, names = naZip(t, naBuild(t, id))
	assert.Equal(t, []string{id + ".bson"}, names, "symlink idx to another directory skipped")
}

// Any other symlink is skipped (in idx/, to a file or a directory, and
// <id>.subset.idx), and nothing is read through it; a node directory with
// nothing to archive is an error; a file replaced by a symlink after it was
// listed is an error, not read.
func TestNaArchiveForeignSymlinksSkipped(t *testing.T) {
	naEnv(t)
	id := uid("na-foreign")
	naNode(t, id, false)
	other := t.TempDir()
	secret := filepath.Join(other, "secret")
	mustOK(t, os.WriteFile(secret, []byte("SECRET"), 0600))
	mustOK(t, os.MkdirAll(filepath.Join(other, "dir"), 0700))
	mustOK(t, os.WriteFile(filepath.Join(other, "dir", "x.idx"), []byte("SECRET"), 0600))
	naWrite(t, id, "idx/record.idx", "record index")
	mustOK(t, os.Symlink(secret, filepath.Join(getPath(id), "idx", "link.idx")))
	mustOK(t, os.Symlink(filepath.Join(other, "dir"), filepath.Join(getPath(id), "idx", "dirlink")))
	mustOK(t, os.Symlink(secret, filepath.Join(getPath(id), id+".subset.idx")))

	files, names := naZip(t, naBuild(t, id))
	assert.Equal(t, []string{id + ".bson", "idx/record.idx"}, names)
	for name, body := range files {
		assert.NotContains(t, body, "SECRET", name)
	}

	entries, err := nodeArchiveEntries(id)
	mustOK(t, err)
	mustOK(t, os.Remove(filepath.Join(getPath(id), "idx", "record.idx")))
	mustOK(t, os.Symlink(secret, filepath.Join(getPath(id), "idx", "record.idx")))
	var out bytes.Buffer
	err = writeNodeArchive(&out, entries)
	assert.ErrorContains(t, err, "changed while the archive was built")
	assert.NotContains(t, out.String(), "SECRET")

	bare := uid("na-foreign-bare")
	mustOK(t, os.MkdirAll(getPath(bare), 0700))
	mustOK(t, os.Symlink(secret, filepath.Join(getPath(bare), bare+".bson")))
	_, _, _, err = buildNodeArchive(bare)
	assert.ErrorContains(t, err, "no file to archive")
}

// A successful save marks the node: dirty_since is the time of the first
// save, saves counts them. Nothing is marked with auto_upload or
// auto_upload_node_dir off or a default location not of type S3, nor by a
// failed save; a failed mark does not fail the save.
func TestNaSaveMarks(t *testing.T) {
	e := naEnv(t)
	id := uid("na-mark")
	before := time.Now()
	n := naNode(t, id, false)
	r, ok := e.m.rec(id)
	if assert.True(t, ok, "marked") {
		assert.Equal(t, int64(1), r.Saves)
		assert.False(t, r.DirtySince.Before(before))
	}
	first := *r.DirtySince
	mustOK(t, n.Save())
	r, _ = e.m.rec(id)
	assert.Equal(t, int64(2), r.Saves)
	assert.True(t, r.DirtySince.Equal(first), "dirty_since kept")

	for name, set := range map[string]func(){
		"auto_upload off":          func() { conf.AUTO_UPLOAD = false },
		"auto_upload_node_dir off": func() { conf.AUTO_UPLOAD_NODE_DIR = false },
		"default location azure":   func() { conf.DEFAULT_LOCATION = "azure" },
		"default location unknown": func() { conf.DEFAULT_LOCATION = "gone" },
	} {
		conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION = true, true, "s3"
		set()
		other := uid("na-mark-off-" + name)
		naNode(t, other, false)
		_, ok := e.m.rec(other)
		assert.False(t, ok, name)
	}
	conf.AUTO_UPLOAD, conf.AUTO_UPLOAD_NODE_DIR, conf.DEFAULT_LOCATION = true, true, "s3"

	failing := uid("na-mark-failed-save")
	e.ds.failSave[failing] = errors.New("write failed")
	f := &Node{Id: failing, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	assert.Error(t, f.Save())
	_, ok = e.m.rec(failing)
	assert.False(t, ok, "failed save not marked")

	e.m.markErr = errors.New("connection refused")
	assert.NoError(t, n.Save(), "a failed mark does not fail the save")
	assert.Len(t, e.logged(), 1)
	assert.Contains(t, e.logged()[0], "cannot mark node "+id)
}

// A pass takes records marked more than archiveMinAge ago only; it uploads
// the archive as <id>.node.zip to the default location and records it
// (location, bucket, URL, sha256, size, ETag, time), clearing the mark. An
// unchanged archive is not uploaded again, only the mark is cleared; a
// changed one is uploaded again.
func TestNaPassUploadsChangedOnly(t *testing.T) {
	e := naEnv(t)
	useLogger()
	id := uid("na-pass")
	naNode(t, id, true)
	naWrite(t, id, "idx/record.idx", "record index")
	now := time.Now()

	done, err := RunNodeArchives(now.Add(30 * time.Second))
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.Zero(t, e.b.count(), "marked less than a minute ago")

	done, err = RunNodeArchives(now.Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{id + ".node.zip@s3"}, e.b.uploads)
	obj, ok := e.b.object(id + ".node.zip")
	if assert.True(t, ok) {
		_, names := naZip(t, obj)
		assert.Equal(t, []string{id + ".bson", "idx/record.idx"}, names)
	}
	r, _ := e.m.rec(id)
	assert.Nil(t, r.DirtySince, "mark cleared")
	assert.Equal(t, "s3", r.Location)
	assert.Equal(t, "data", r.Bucket)
	assert.Equal(t, "http://s3a:9000", r.URL)
	assert.Equal(t, fmt.Sprintf("%x", sha256Sum(obj)), r.Sha256)
	assert.Equal(t, int64(len(obj)), r.Size)
	assert.Equal(t, fmt.Sprintf("%x", md5.Sum(obj)), r.ETag)
	assert.NotNil(t, r.UploadedAt)

	// marked again, nothing changed: no upload
	mustOK(t, e.m.markDirty([]string{id}, now))
	done, err = RunNodeArchives(now.Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, 1, e.b.count(), "unchanged archive not uploaded")
	r, _ = e.m.rec(id)
	assert.Nil(t, r.DirtySince, "mark cleared")

	// an index changed: uploaded again
	naWrite(t, id, "idx/record.idx", "record index, rebuilt")
	mustOK(t, e.m.markDirty([]string{id}, now))
	_, err = RunNodeArchives(now.Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 2, e.b.count())
	obj, _ = e.b.object(id + ".node.zip")
	files, _ := naZip(t, obj)
	assert.Equal(t, "record index, rebuilt", files["idx/record.idx"])
	r2, _ := e.m.rec(id)
	assert.NotEqual(t, r.Sha256, r2.Sha256)

	// the default location now has another bucket: uploaded again
	conf.LocationsMap["s3"].Bucket = "other"
	mustOK(t, e.m.markDirty([]string{id}, now))
	_, err = RunNodeArchives(now.Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 3, e.b.count())
	r, _ = e.m.rec(id)
	assert.Equal(t, "other", r.Bucket)
}

// Every node type has an archive: virtual, subset, copy, kept-file and empty
// nodes are uploaded like a node with a data file of its own.
func TestNaPassAllNodeTypes(t *testing.T) {
	e := naEnv(t)
	useLogger()
	ids := map[string]string{}
	for _, kind := range []string{"virtual", "subset", "copy", "kept", "empty"} {
		id := uid("na-type-" + kind)
		ids[kind] = id
		n := naNode(t, id, false)
		switch kind {
		case "virtual":
			n.File.Virtual, n.File.VirtualParts = true, []string{uid("na-type-src")}
		case "subset":
			n.Type = "subset"
			naWrite(t, id, id+".subset.idx", "subset")
		case "copy":
			n.Type, n.File.Path = "copy", dataPath(uid("na-type-src"))
		case "kept":
			n.File.Path = "/local/import/file"
		}
		mustOK(t, n.Save())
	}
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 5, done)
	for kind, id := range ids {
		_, ok := e.b.object(id + ".node.zip")
		assert.True(t, ok, kind)
	}
}

// A failed upload keeps the mark, counts the try with its error and is not
// tried again before the back-off (5 minutes, doubling); it ends the pass
// (the records started with it, up to archiveParallel, are finished). The
// next successful upload clears tries and error.
func TestNaPassFailureBacksOff(t *testing.T) {
	e := naEnv(t)
	useLogger()
	a, b := uid("na-fail-a"), uid("na-fail-b")
	naNode(t, a, false)
	time.Sleep(2 * time.Millisecond)
	naNode(t, b, false)
	e.b.err = errors.New("exit status 1: Could not connect")
	now := time.Now().Add(2 * time.Minute)

	done, err := RunNodeArchives(now)
	assert.Error(t, err, "pass stopped")
	assert.Zero(t, done)
	assert.ElementsMatch(t, []string{a + ".node.zip@s3", b + ".node.zip@s3"}, e.b.uploads, "both started together")
	for _, id := range []string{a, b} {
		r, _ := e.m.rec(id)
		assert.NotNil(t, r.DirtySince, "still marked")
		assert.Equal(t, 1, r.Tries)
		assert.Contains(t, r.LastError, "Could not connect")
		assert.True(t, r.NextTry.Equal(now.Add(5*time.Minute)), "next try %s", r.NextTry)
	}

	// not due before their next try
	done, err = RunNodeArchives(now.Add(time.Minute))
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.Equal(t, 2, e.b.count())

	_, err = RunNodeArchives(now.Add(6 * time.Minute))
	assert.Error(t, err)
	r, _ := e.m.rec(a)
	assert.Equal(t, 2, r.Tries)
	assert.True(t, r.NextTry.Equal(now.Add(6*time.Minute+10*time.Minute)), "doubled: %s", r.NextTry)

	e.b.err = nil
	done, err = RunNodeArchives(now.Add(time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 2, done)
	r, _ = e.m.rec(a)
	assert.Nil(t, r.DirtySince)
	assert.Zero(t, r.Tries)
	assert.Empty(t, r.LastError)
	assert.Nil(t, r.NextTry)
}

// A save during the upload keeps the node marked (the archive uploaded is
// recorded); the next pass uploads the new archive and clears the mark.
func TestNaPassSaveDuringUploadStaysMarked(t *testing.T) {
	e := naEnv(t)
	useLogger()
	id := uid("na-save-during")
	n := naNode(t, id, false)
	e.b.during = func() {
		e.b.during = nil
		n.Attributes = map[string]interface{}{"changed": true}
		mustOK(t, n.Save())
	}
	now := time.Now().Add(2 * time.Minute)
	done, err := RunNodeArchives(now)
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	r, _ := e.m.rec(id)
	assert.NotNil(t, r.DirtySince, "saved during the upload: still marked")
	assert.NotNil(t, r.UploadedAt, "the upload is recorded")
	first := r.Sha256

	_, err = RunNodeArchives(now.Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 2, e.b.count())
	r, _ = e.m.rec(id)
	assert.Nil(t, r.DirtySince)
	assert.NotEqual(t, first, r.Sha256)
	obj, _ := e.b.object(id + ".node.zip")
	files, _ := naZip(t, obj)
	assert.Contains(t, files[id+".bson"], "changed")
}

// The record of a node that is gone is removed by the pass, nothing is
// uploaded; nothing is done while archives are off.
func TestNaPassNodeGoneAndOff(t *testing.T) {
	e := naEnv(t)
	useLogger()
	gone := uid("na-gone")
	mustOK(t, e.m.markDirty([]string{gone}, time.Now()))
	conf.AUTO_UPLOAD_NODE_DIR = false
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Zero(t, done)
	_, ok := e.m.rec(gone)
	assert.True(t, ok, "off: nothing done")

	conf.AUTO_UPLOAD_NODE_DIR = true
	done, err = RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	_, ok = e.m.rec(gone)
	assert.False(t, ok, "record removed")
	assert.Zero(t, e.b.count())
}

// The dueArchivesCmd query: marked at or before the cutoff, next try due,
// oldest mark first from the sparse index dirty_since_1, one batch.
func TestNaDueCommand(t *testing.T) {
	cutoff, now := time.Unix(1000, 0), time.Unix(1060, 0)
	m := map[string]any{}
	for _, e := range dueArchivesCmd(cutoff, now, 100, nil) {
		m[e.Key] = e.Value
	}
	assert.Equal(t, nodeArchivesCollection, m["find"])
	f := m["filter"].(db.M)
	assert.Equal(t, db.M{"$lte": cutoff}, f["dirty_since"])
	assert.Equal(t, []db.M{{"next_try": db.M{"$exists": false}}, {"next_try": db.M{"$lte": now}}}, f["$or"])
	_, hasID := f["id"]
	assert.False(t, hasID, "nothing to leave out")
	for _, e := range dueArchivesCmd(cutoff, now, 100, []string{"a", "b"}) {
		if e.Key == "filter" {
			assert.Equal(t, db.M{"$nin": []string{"a", "b"}}, e.Value.(db.M)["id"], "handled ids left out")
		}
	}
	assert.Equal(t, dirtySinceHint, m["hint"])
	assert.Equal(t, dirtySinceHint, m["sort"])
	assert.Equal(t, 100, m["limit"])
	assert.Equal(t, 100, m["batchSize"])
	assert.Equal(t, true, m["singleBatch"])
	u := archiveMarkUpdate(now)
	assert.Equal(t, db.M{"dirty_since": now}, u["$min"])
	assert.Equal(t, db.M{"saves": 1}, u["$inc"])
}

// MarkAllNodeArchives marks every node, markAllBatch ids at a time in id
// order, also with archives off; existing marks keep their time.
func TestNaMarkAll(t *testing.T) {
	e := naEnv(t)
	prevList, prevBatch := listNodeIds, markAllBatch
	t.Cleanup(func() { listNodeIds, markAllBatch = prevList, prevBatch })
	all := []string{}
	for i := 0; i < 5; i++ {
		all = append(all, uid(fmt.Sprintf("na-all-%d", i)))
	}
	sort.Strings(all)
	calls := []string{}
	listNodeIds = func(after string, limit int) (ids []string, err error) {
		calls = append(calls, fmt.Sprintf("%q/%d", after, limit))
		for _, id := range all {
			if id > after && len(ids) < limit {
				ids = append(ids, id)
			}
		}
		return ids, nil
	}
	markAllBatch = 2
	early := time.Now().Add(-time.Hour)
	mustOK(t, e.m.markDirty([]string{all[0]}, early))
	conf.AUTO_UPLOAD = false

	marked, err := MarkAllNodeArchives(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 5, marked)
	assert.Equal(t, []string{`""/2`, fmt.Sprintf("%q/2", all[1]), fmt.Sprintf("%q/2", all[3])}, calls)
	for i, id := range all {
		r, ok := e.m.rec(id)
		if assert.True(t, ok, id) && i == 0 {
			assert.True(t, r.DirtySince.Equal(early), "earlier mark kept")
			assert.Equal(t, int64(2), r.Saves)
		}
	}
	assert.Equal(t, 1, e.m.ensures)

	listNodeIds = func(string, int) ([]string, error) { return nil, errors.New("time limit") }
	_, err = MarkAllNodeArchives(time.Now())
	assert.ErrorContains(t, err, "time limit")
}

// Installing (also uploading or replacing) and deleting an index wake the
// worker for the node, without waiting; a full wake queue drops the request.
func TestNaIndexChangesWake(t *testing.T) {
	naEnv(t)
	id := uid("na-wake-index")
	n := naNode(t, id, true)
	archiveWake = make(chan string, 1)

	woken := func(what string) string {
		t.Helper()
		select {
		case got := <-archiveWake:
			return got
		case <-time.After(time.Second):
			t.Errorf("no wake after %s", what)
			return ""
		}
	}

	tmp, err := n.IndexTempPath("record")
	mustOK(t, err)
	mustOK(t, n.InstallIndex("record", tmp, &IdxInfo{Type: "record"}))
	assert.Equal(t, id, woken("InstallIndex"))

	mustOK(t, n.DeleteIndex("record"))
	assert.Equal(t, id, woken("DeleteIndex"))

	WakeNodeArchive("first")
	WakeNodeArchive("second") // dropped: the queue holds one
	assert.Equal(t, "first", woken("WakeNodeArchive"))
	assert.Empty(t, archiveWake)
}

// A built index wakes the worker once it is recorded (AsyncIndexer).
func TestNaIndexBuildWakes(t *testing.T) {
	naEnv(t)
	useLogger()
	id := uid("na-wake-build")
	n := naNode(t, id, true)
	n.Indexes["line"] = &IdxInfo{Type: "line", Locked: locker.IndexLockMgr.Add(id, "line")}
	t.Cleanup(func() { locker.IndexLockMgr.Remove(id, "line") })
	mustOK(t, n.Save())
	archiveWake = make(chan string, 1)
	AsyncIndexer("line", id, 0, nil)
	select {
	case got := <-archiveWake:
		assert.Equal(t, id, got)
	default:
		t.Fatalf("no wake after the index build (lock %+v)", locker.IndexLockMgr.Get(id, "line"))
	}
	_, err := os.Stat(filepath.Join(getPath(id), "idx", "line.idx"))
	assert.NoError(t, err)
}

// Creating a virtual node wakes the worker for it.
func TestNaVirtualNodeCreationWakes(t *testing.T) {
	naEnv(t)
	src := New("")
	src.Id = uid("na-wake-src")
	src.File.Size = 4
	src.File.Checksum = map[string]string{"md5": md5Of("data")}
	src.Acl.SetOwner("owner")
	mustOK(t, src.Mkdir())
	mustOK(t, os.WriteFile(dataPath(src.Id), []byte("data"), 0600))
	useIDStore(t, src)
	archiveWake = make(chan string, 1)
	n, err := CreateNodeUploadFor(&user.User{Uuid: "owner"}, nil, map[string]string{"type": "virtual", "source": src.Id}, nil)
	mustOK(t, err)
	t.Cleanup(func() { os.RemoveAll(n.Path()) })
	assert.True(t, n.File.Virtual)
	select {
	case got := <-archiveWake:
		assert.Equal(t, n.Id, got)
	default:
		t.Fatal("no wake after the virtual node was created")
	}
}

// The worker starts once the cache is initialized, creates the indexes, and
// handles a woken node at once, also one marked less than archiveMinAge
// ago; stop ends it. InitNodeArchives starts nothing while archives are off.
func TestNaWorkerWake(t *testing.T) {
	e := naEnv(t)
	useLogger()
	prevInit, prevInterval := cacheInitialized, archiveInterval
	t.Cleanup(func() { cacheInitialized, archiveInterval = prevInit, prevInterval })
	ready := make(chan struct{})
	close(ready)
	cacheInitialized = func() <-chan struct{} { return ready }
	archiveInterval = time.Hour

	conf.AUTO_UPLOAD_NODE_DIR = false
	assert.Nil(t, InitNodeArchives())
	assert.Nil(t, archiveWake)
	conf.AUTO_UPLOAD_NODE_DIR = true

	stop := InitNodeArchives()
	if !assert.NotNil(t, stop) {
		return
	}
	defer stop()
	id := uid("na-worker")
	naNode(t, id, false)
	WakeNodeArchive(id)
	deadline := time.Now().Add(5 * time.Second)
	for e.b.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.Equal(t, []string{id + ".node.zip@s3"}, e.b.uploads)
	stop()
	e.m.mu.Lock()
	assert.Equal(t, 1, e.m.ensures)
	e.m.mu.Unlock()
}

// naRdelEnv is the remote delete setup (rdelEnv) with archives on, the
// records in memory and s3DeleteObject recording its object names.
func naRdelEnv(t *testing.T) (*rdelT, *naT, func() []string) {
	t.Helper()
	r := rdelEnv(t)
	e := naSetup(t, r.ds)
	var mu sync.Mutex
	var deleted []string
	prev := s3DeleteObject
	t.Cleanup(func() { s3DeleteObject = prev })
	s3DeleteObject = func(name string, lc *conf.LocationConfig) error {
		mu.Lock()
		defer mu.Unlock()
		deleted = append(deleted, name+"@"+lc.ID)
		return nil
	}
	return r, e, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), deleted...)
	}
}

// Deleting a node with an uploaded archive queues <id>.node.zip with its
// data file in one record; the worker deletes both. The node's archive
// record is removed with the node.
func TestNaDeleteQueuesArchive(t *testing.T) {
	r, e, deletedObjects := naRdelEnv(t)
	id := uid("na-del")
	r.rdelStored(t, id)
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
	if _, ok := e.b.object(id + ".node.zip"); !assert.True(t, ok) {
		return
	}

	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	rec, ok := r.m.get(id, "s3")
	if assert.True(t, ok) {
		assert.Equal(t, []string{id + ".data", id + ".node.zip"}, rec.Objects)
	}
	_, ok = e.m.rec(id)
	assert.False(t, ok, "archive record removed")

	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{id + "@s3"}, r.deleted(), "data file")
	assert.Equal(t, []string{id + ".node.zip@s3"}, deletedObjects(), "archive")
	assert.Zero(t, r.m.count())
}

// The archive belongs to the node id alone: a copy node's delete queues its
// archive only. A node kept as data holder keeps its archive record (the
// archive is uploaded again without the user's metadata); archive and data
// file object are queued when the holder goes with its last copy node.
func TestNaDeleteCopyAndHandOverQueueArchiveOnly(t *testing.T) {
	r, _, deletedObjects := naRdelEnv(t)
	src, cp := uid("na-del-src"), uid("na-del-copy")
	r.rdelStored(t, src)
	c := &Node{Id: cp, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
	c.File.Size = int64(len(s3pContent))
	mustOK(t, c.Mkdir())
	t.Cleanup(func() { os.RemoveAll(getPath(cp)) })
	mustOK(t, c.Save())
	cp2 := uid("na-del-copy2")
	c2 := &Node{Id: cp2, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
	c2.File.Size = int64(len(s3pContent))
	mustOK(t, c2.Mkdir())
	t.Cleanup(func() { os.RemoveAll(getPath(cp2)) })
	mustOK(t, c2.Save())
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)

	_, err = deleteNode(t, cp2)
	assert.NoError(t, err)
	rec, ok := r.m.get(cp2, "s3")
	if assert.True(t, ok, "copy node: archive queued") {
		assert.Equal(t, []string{cp2 + ".node.zip"}, rec.Objects)
	}

	_, err = deleteNode(t, src)
	assert.NoError(t, err)
	assert.True(t, isDataHolder(src))
	assert.Equal(t, dataPath(src), r.ds.path(cp), "copy node unchanged")
	_, ok = r.m.get(src, "s3")
	assert.False(t, ok, "data holder: nothing queued")

	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Empty(t, r.deleted(), "no data file object deleted")
	assert.True(t, r.hasObject(src), "data file object kept")
	assert.Equal(t, []string{cp2 + ".node.zip@s3"}, deletedObjects())

	_, err = deleteNode(t, cp)
	assert.NoError(t, err)
	assert.False(t, r.ds.has(src), "holder removed with its last copy node")
	_, err = RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, []string{src + "@s3"}, r.deleted(), "data file object of the holder")
	got := deletedObjects()
	sort.Strings(got)
	want := []string{cp + ".node.zip@s3", cp2 + ".node.zip@s3", src + ".node.zip@s3"}
	sort.Strings(want)
	assert.Equal(t, want, got)
}

// Nothing is queued for the archive if none was uploaded, with
// delete_remote off, or at a kept location; the archive record is removed
// in every case.
func TestNaDeleteArchiveNotQueued(t *testing.T) {
	r, e, _ := naRdelEnv(t)
	notUploaded := uid("na-del-none")
	naNode(t, notUploaded, false)
	// no upload recorded, node archives off: nothing can be there
	conf.AUTO_UPLOAD_NODE_DIR = false
	_, err := deleteNode(t, notUploaded)
	assert.NoError(t, err)
	assert.Zero(t, r.m.count())
	_, ok := e.m.rec(notUploaded)
	assert.False(t, ok)
	conf.AUTO_UPLOAD_NODE_DIR = true

	// no upload recorded, node archives on: the object may exist all the same
	// (the record is new after a reload), so it is queued at the default location
	noRecord := uid("na-del-norec")
	naNode(t, noRecord, false)
	_, err = deleteNode(t, noRecord)
	assert.NoError(t, err)
	if rec, queued := r.m.get(noRecord, "s3"); assert.True(t, queued, "queued without an upload record") {
		assert.Contains(t, fmt.Sprint(rec), archiveObjectName(noRecord))
		mustOK(t, r.m.remove(noRecord, "s3"))
	}
	assert.Zero(t, r.m.count())

	off, kept := uid("na-del-off"), uid("na-del-kept")
	naNode(t, off, false)
	naNode(t, kept, false)
	_, err = RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
	conf.DELETE_REMOTE = false
	_, err = deleteNode(t, off)
	assert.NoError(t, err)
	assert.Zero(t, r.m.count(), "delete_remote off")
	_, ok = e.m.rec(off)
	assert.False(t, ok)

	conf.DELETE_REMOTE = true
	conf.LocationsMap["s3"].KeepOnNodeDelete = true
	_, err = deleteNode(t, kept)
	assert.NoError(t, err)
	assert.Zero(t, r.m.count(), "KeepOnNodeDelete")
	_, ok = e.m.rec(kept)
	assert.False(t, ok)
}

// The worker deletes the archive of a record that also names the data file
// while a node refers to that data file: the data file object is kept.
func TestNaRemoteDeleteKeepsReferencedDataOnly(t *testing.T) {
	r, _, deletedObjects := naRdelEnv(t)
	gone, ref := uid("na-rdel-gone"), uid("na-rdel-ref")
	c := &Node{Id: ref, Indexes: Indexes{}, File: fileWith(map[string]string{}, dataPath(gone))}
	mustOK(t, r.gs.memStore.Upsert(c))
	mustOK(t, r.m.add(gone, rdelTarget("s3"), time.Now()))
	target := rdelTarget("s3")
	target.Object = gone + ".node.zip"
	mustOK(t, r.m.add(gone, target, time.Now()))

	done, err := RunRemoteDeletes(time.Now())
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Empty(t, r.deleted(), "data file object kept")
	assert.Equal(t, []string{gone + ".node.zip@s3"}, deletedObjects())
	assert.Zero(t, r.m.count())
}

// A node deleted while its archive is uploaded: the pass finds the record
// gone and queues the uploaded object for deletion itself, also when the
// record that the delete queued was handled before the upload ended.
func TestNaDeleteDuringUploadQueuesArchive(t *testing.T) {
	r, e, _ := naRdelEnv(t)
	id := uid("na-del-during")
	naNode(t, id, false)
	e.b.during = func() {
		e.b.during = nil
		deleted, err := deleteNode(t, id)
		mustOK(t, err)
		assert.True(t, deleted)
		// the delete queues the object although no upload is recorded; the
		// delete worker may handle that record before the upload ends
		_, queued := r.m.get(id, "s3")
		assert.True(t, queued, "queued by the delete")
		mustOK(t, r.m.remove(id, "s3"))
	}
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	rec, ok := r.m.get(id, "s3")
	if assert.True(t, ok, "queued by the pass") {
		assert.Equal(t, []string{id + ".node.zip"}, rec.Objects)
	}
	_, ok = e.m.rec(id)
	assert.False(t, ok, "no record left")
}

// sha256Sum is the sha256 of b.
func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// S3UploadObject hands the file and the object name to boto-s3-upload.py
// and confirms the upload as for a data file: size and ETag with
// auto_upload_release (an ETag of the right form but another value: one more
// upload, then not confirmed), the size alone without it. S3DeleteObject
// hands the object name to boto-s3-delete.py.
func TestNaS3UploadObjectAndDeleteObject(t *testing.T) {
	useLogger()
	prevRel := conf.AUTO_UPLOAD_RELEASE
	t.Cleanup(func() { conf.AUTO_UPLOAD_RELEASE = prevRel })
	dir := t.TempDir()
	path := filepath.Join(dir, "a.node.zip")
	body := "archive bytes"
	mustOK(t, os.WriteFile(path, []byte(body), 0600))
	runs := filepath.Join(dir, "runs")
	t.Setenv("NA_RUNS", runs)
	t.Setenv("NA_ETAG", "")
	fakeTool(t, "boto-s3-upload.py", `[ "$AWS_ACCESS_KEY_ID" = AKIAEXAMPLE ] || exit 9
echo "$@" >> "$NA_RUNS"
for a in "$@"; do case "$a" in --filepath=*) f="${a#--filepath=}";; esac; done
size=$(wc -c < "$f" | tr -d ' ')
etag=${NA_ETAG:-$(md5sum "$f" | cut -d' ' -f1)}
if [ -n "$NA_SIZE_ONLY" ]; then echo "$size"; else echo "$size $etag"; fi
`)
	lines := func() []string {
		b, _ := os.ReadFile(runs)
		os.Remove(runs)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	conf.AUTO_UPLOAD_RELEASE = true
	etag, err := S3UploadObject("a.node.zip", path, s3pLocation)
	assert.NoError(t, err)
	assert.Equal(t, md5Of(body), etag)
	assert.Equal(t, []string{fmt.Sprintf("--bucket=b --region=r --filepath=%s --objectname=a.node.zip --s3endpoint=http://127.0.0.1:1 --multipart-threshold=8388608 --multipart-chunksize=8388608", path)}, lines())

	t.Setenv("NA_ETAG", md5Of("other content"))
	_, err = S3UploadObject("a.node.zip", path, s3pLocation)
	assert.ErrorIs(t, err, errS3Unverifiable)
	assert.Len(t, lines(), 2, "uploaded once more")

	conf.AUTO_UPLOAD_RELEASE = false
	t.Setenv("NA_SIZE_ONLY", "1")
	etag, err = S3UploadObject("a.node.zip", path, s3pLocation)
	assert.NoError(t, err, "size confirms without auto_upload_release")
	assert.Empty(t, etag)
	lines()
	mustOK(t, os.WriteFile(path, []byte(body+" and more"), 0600))
	fakeTool(t, "boto-s3-upload.py", "echo 3\n")
	_, err = S3UploadObject("a.node.zip", path, s3pLocation)
	assert.ErrorContains(t, err, "not confirmed")

	args := filepath.Join(dir, "delete-args")
	t.Setenv("RDEL_ARGS", args)
	fakeTool(t, "boto-s3-delete.py", `echo "$@" > "$RDEL_ARGS"
`)
	mustOK(t, S3DeleteObject("a.node.zip", s3pLocation))
	b, err := os.ReadFile(args)
	mustOK(t, err)
	assert.Equal(t, "--bucket=b --region=r --objectname=a.node.zip --s3endpoint=http://127.0.0.1:1\n", string(b))
}
