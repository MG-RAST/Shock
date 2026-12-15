package node

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// na2R is the setup of a restore test: archives on (naEnv), and
// s3DownloadArchive copying the object from the bucket stand-in and
// recording the downloads. With hold set, a download signals started and
// waits for hold to be closed before it copies.
type na2R struct {
	*naT
	dmu       sync.Mutex
	downloads []string
	hold      chan struct{}
	started   chan struct{}
}

func na2Env(t *testing.T) *na2R {
	t.Helper()
	r := &na2R{naT: naEnv(t)}
	prevDownload, prevRetry := s3DownloadArchive, restoreRetryAfter
	// no pause after a restore that left files missing, unless a test sets one
	restoreRetryAfter = 0
	restoreMu.Lock()
	restoredArchives = map[string]restoredArchive{}
	restoreNotBefore = map[string]time.Time{}
	restoreMu.Unlock()
	t.Cleanup(func() {
		s3DownloadArchive, restoreRetryAfter = prevDownload, prevRetry
		restoreMu.Lock()
		restoredArchives = map[string]restoredArchive{}
		restoreNotBefore = map[string]time.Time{}
		restoreMu.Unlock()
	})
	s3DownloadArchive = func(name string, path string, lc *conf.LocationConfig, _ time.Duration) (string, error) {
		r.dmu.Lock()
		r.downloads = append(r.downloads, name+"@"+lc.ID)
		hold, started := r.hold, r.started
		r.dmu.Unlock()
		if hold != nil {
			started <- struct{}{}
			<-hold
		}
		body, ok := r.b.object(name)
		if !ok {
			return "", errors.New("exit status 1: NoSuchKey")
		}
		return fmt.Sprintf("%x", md5.Sum(body)), os.WriteFile(path, body, 0600)
	}
	return r
}

func (r *na2R) downloadCount() int {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	return len(r.downloads)
}

// na2Entry is an index entry (offset, length) of a record index file.
func na2Entries(recs ...[2]int64) []byte {
	var b bytes.Buffer
	for _, rec := range recs {
		binary.Write(&b, binary.LittleEndian, rec[0])
		binary.Write(&b, binary.LittleEndian, rec[1])
	}
	return b.Bytes()
}

// na2Indexed creates node id with the data file "the data file" and its
// record index idx/record.idx of 2 records ("the ", "data file"), saved.
func na2Indexed(t *testing.T, id string) *Node {
	t.Helper()
	n := naNode(t, id, true)
	naWrite(t, id, "idx/record.idx", string(na2Entries([2]int64{0, 4}, [2]int64{4, 9})))
	n.Indexes["record"] = &IdxInfo{Type: "record", TotalUnits: 2, Format: "array"}
	mustOK(t, n.Save())
	return n
}

// na2Upload runs a pass that uploads the archives of all marked nodes.
func na2Upload(t *testing.T) {
	t.Helper()
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
}

// na2TempEmpty checks that PATH_DATA/temp holds nothing.
func na2TempEmpty(t *testing.T) {
	t.Helper()
	left, err := os.ReadDir(filepath.Join(conf.PATH_DATA, "temp"))
	mustOK(t, err)
	assert.Empty(t, left, "temporary download removed")
}

// A missing index file is restored from the archive before it is read: the
// read gets the entries; the archive is downloaded once into PATH_DATA/temp
// and removed. <id>.bson, missing as well, is not restored. A present file
// downloads nothing. The subset index of a subset node is restored the same
// way.
func TestNaRestoreMissingIndexFile(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-restore")
	n := na2Indexed(t, id)
	sub := uid("na2-restore-subset")
	sn := naNode(t, sub, false)
	sn.Type = "subset"
	naWrite(t, sub, sub+".subset.idx", string(na2Entries([2]int64{4, 9})))
	mustOK(t, sn.Save())
	na2Upload(t)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	mustOK(t, os.Remove(filepath.Join(n.Path(), id+".bson")))
	mustOK(t, os.Remove(filepath.Join(sn.Path(), sub+".subset.idx")))

	pos, length, err := index.New().Part("2", n.IndexFile("record"), 2)
	assert.NoError(t, err)
	assert.Equal(t, [2]int64{4, 9}, [2]int64{pos, length})
	assert.Equal(t, []string{id + ".node.zip@s3"}, r.downloads)
	fi, err := os.Stat(filepath.Join(n.IndexPath(), "record.idx"))
	if assert.NoError(t, err) {
		assert.Equal(t, fs.FileMode(0600), fi.Mode().Perm())
	}
	_, err = os.Lstat(filepath.Join(n.Path(), id+".bson"))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "<id>.bson is not restored")
	na2TempEmpty(t)

	n.IndexFile("record")
	assert.Equal(t, 1, r.downloadCount(), "present: nothing downloaded")

	recs, err := index.New().Range("1-1", sn.SubsetIndexFile(), 1)
	assert.NoError(t, err)
	assert.Equal(t, [][]int64{{4, 9}}, recs)
	assert.Equal(t, 2, r.downloadCount())
	na2TempEmpty(t)
	assert.Empty(t, r.logged())
}

// A local file is never replaced: the archive's copy of an index file that
// exists locally is not written, while a missing one is.
func TestNaRestoreNeverOverwrites(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-keep")
	n := na2Indexed(t, id)
	naWrite(t, id, "idx/line.idx", "archived line index")
	n.Indexes["line"] = &IdxInfo{Type: "line", TotalUnits: 1}
	mustOK(t, n.Save())
	na2Upload(t)
	naWrite(t, id, "idx/record.idx", "local record index")
	mustOK(t, os.Remove(filepath.Join(n.IndexPath(), "line.idx")))

	p := n.IndexFile("line")
	b, err := os.ReadFile(p)
	mustOK(t, err)
	assert.Equal(t, "archived line index", string(b))
	b, err = os.ReadFile(filepath.Join(n.IndexPath(), "record.idx"))
	mustOK(t, err)
	assert.Equal(t, "local record index", string(b), "local file kept")
	assert.Equal(t, 1, r.downloadCount())

	// restoreEntry: a target that exists is left alone
	zr := na2ZipReader(t, map[string]string{"idx/record.idx": "from the archive"})
	n2, put, err := restoreEntry(zr.File[0], filepath.Join(n.IndexPath(), "record.idx"), -1)
	assert.NoError(t, err)
	assert.False(t, put)
	assert.Zero(t, n2)
	b, _ = os.ReadFile(filepath.Join(n.IndexPath(), "record.idx"))
	assert.Equal(t, "local record index", string(b))
}

// An archive whose sha256 or size is not the recorded one is not unpacked:
// the read gets the error of a missing index file as before, the failure is
// logged, the download is removed.
func TestNaRestoreChecksumMismatch(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-sha")
	n := na2Indexed(t, id)
	na2Upload(t)
	obj, _ := r.b.object(id + ".node.zip")
	changed := append([]byte(nil), obj...)
	changed[len(changed)/2] ^= 0xff
	r.b.objects[id+".node.zip"] = changed
	mustOK(t, os.RemoveAll(n.IndexPath()))

	_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
	assert.EqualError(t, err, e.IndexNoFile, "the error of a missing index file, as before")
	assert.Equal(t, 1, r.downloadCount())
	if assert.Len(t, r.logged(), 1) {
		assert.Contains(t, r.logged()[0], "is not the one recorded")
		assert.Contains(t, r.logged()[0], "nothing unpacked")
	}
	_, err = os.Lstat(n.IndexPath())
	assert.True(t, errors.Is(err, fs.ErrNotExist), "nothing unpacked")
	na2TempEmpty(t)

	// another size
	r.b.objects[id+".node.zip"] = append(obj, 0)
	n.IndexFile("record")
	assert.Equal(t, 2, r.downloadCount())
	_, err = os.Lstat(n.IndexPath())
	assert.True(t, errors.Is(err, fs.ErrNotExist), "nothing unpacked")
	na2TempEmpty(t)
}

// na2Zip returns a zip of the entries name -> content; a name ending in "/"
// is a directory entry, content "->target" makes a symlink entry.
func na2Zip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	names := []string{}
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, name := range names {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		body := entries[name]
		switch {
		case strings.HasSuffix(name, "/"):
			hdr.SetMode(fs.ModeDir | 0700)
		case strings.HasPrefix(body, "->"):
			hdr.SetMode(fs.ModeSymlink | 0777)
			body = strings.TrimPrefix(body, "->")
		default:
			hdr.SetMode(0600)
		}
		w, err := zw.CreateHeader(hdr)
		mustOK(t, err)
		_, err = w.Write([]byte(body))
		mustOK(t, err)
	}
	mustOK(t, zw.Close())
	return b.Bytes()
}

func na2ZipReader(t *testing.T, entries map[string]string) *zip.Reader {
	t.Helper()
	b := na2Zip(t, entries)
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	mustOK(t, err)
	return zr
}

// na2Record puts body as the uploaded archive of id at the location s3 and
// records it.
func na2Record(t *testing.T, r *na2R, id string, body []byte) {
	t.Helper()
	at := time.Now()
	r.b.mu.Lock()
	r.b.objects[id+".node.zip"] = body
	r.b.mu.Unlock()
	r.m.mu.Lock()
	r.m.recs[id] = &nodeArchive{Id: id, Location: "s3", Bucket: "data", URL: "http://s3a:9000",
		Sha256: fmt.Sprintf("%x", sha256Sum(body)), Size: int64(len(body)), UploadedAt: &at}
	r.m.mu.Unlock()
}

// na2Files lists the files and symlinks below root, relative, sorted.
func na2Files(t *testing.T, root string) []string {
	t.Helper()
	files := []string{}
	mustOK(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	}))
	sort.Strings(files)
	return files
}

// Only regular-file entries named idx/<relative path> and <id>.subset.idx
// are unpacked: "..", absolute names, empty and "." components, backslashes,
// <id>.bson, the files of another node, symlink and directory entries are
// skipped, and an entry below a directory of idx/ that is a symlink is
// refused. Nothing is written outside idx/ and the subset index path.
func TestNaRestoreEntryNames(t *testing.T) {
	r := na2Env(t)
	id, other := uid("na2-names"), uid("na2-names-other")
	n := naNode(t, id, false)
	n.Indexes["ok"] = &IdxInfo{Type: "ok", TotalUnits: 1}
	mustOK(t, n.Save())
	outside := filepath.Join(filepath.Dir(conf.PATH_DATA), "outside-"+id[:8])
	mustOK(t, os.MkdirAll(outside, 0700))
	t.Cleanup(func() { os.RemoveAll(outside) })
	mustOK(t, os.WriteFile(filepath.Join(outside, "keep"), []byte("outside"), 0600))
	mustOK(t, os.MkdirAll(n.IndexPath(), 0700))
	mustOK(t, os.Symlink(outside, filepath.Join(n.IndexPath(), "esc")))
	mustOK(t, os.Remove(filepath.Join(n.Path(), id+".bson")))

	na2Record(t, r, id, na2Zip(t, map[string]string{
		"../x":                      "X",
		"/abs":                      "X",
		"idx/../x":                  "X",
		"idx/./y":                   "X",
		"idx//z":                    "X",
		"idx\\w":                    "X",
		"idx/a\\b":                  "X",
		"idx/":                      "",
		"idx/dir/":                  "",
		"idx/link":                  "->" + filepath.Join(outside, "keep"),
		"idx/esc/x.idx":             "X",
		id + ".bson":                "X",
		other + ".subset.idx":       "X",
		"x/" + id + ".subset.idx":   "X",
		"idx/" + id + ".subset.idx": "nested is fine",
		id + ".subset.idx":          "subset",
		"idx/ok.idx":                "ok",
		"idx/sub/n.idx":             "nested",
	}))
	n.IndexFile("ok")

	// a read restores only the files the node has
	dir := id[0:2] + "/" + id[2:4] + "/" + id[4:6] + "/" + id + "/"
	assert.Equal(t, []string{dir + "idx/esc", dir + "idx/ok.idx"}, na2Files(t, conf.PATH_DATA))

	// unpacked without that selection, the names alone decide
	body, _ := r.b.object(id + ".node.zip")
	zipPath := filepath.Join(t.TempDir(), "a.zip")
	mustOK(t, os.WriteFile(zipPath, body, 0600))
	_, _, err := unpackNodeArchive(id, zipPath, nil)
	mustOK(t, err)
	want := []string{dir + id + ".subset.idx", dir + "idx/esc", dir + "idx/" + id + ".subset.idx", dir + "idx/ok.idx", dir + "idx/sub/n.idx"}
	sort.Strings(want)
	assert.Equal(t, want, na2Files(t, conf.PATH_DATA))
	assert.Equal(t, []string{"keep"}, na2Files(t, outside), "nothing written outside")
	b, _ := os.ReadFile(filepath.Join(outside, "keep"))
	assert.Equal(t, "outside", string(b))
	b, _ = os.ReadFile(filepath.Join(n.IndexPath(), "ok.idx"))
	assert.Equal(t, "ok", string(b))
	assert.Equal(t, 1, r.downloadCount())
}

// An archive with more than 10000 entries is not unpacked; the bytes
// written are limited by max_unpack_bytes: the entry that passes it is not
// kept and the unpacking stops.
func TestNaRestoreLimits(t *testing.T) {
	naEnv(t)
	id := uid("na2-limits")
	naNode(t, id, false)
	entries := map[string]string{}
	for i := 0; i <= archiveRestoreMaxEntries; i++ {
		entries[fmt.Sprintf("idx/%05d.idx", i)] = ""
	}
	path := filepath.Join(t.TempDir(), "many.zip")
	mustOK(t, os.WriteFile(path, na2Zip(t, entries), 0600))
	restored, _, err := unpackNodeArchive(id, path, nil)
	assert.ErrorContains(t, err, "more than 10000, nothing unpacked")
	assert.Zero(t, restored)
	_, err = os.Lstat(filepath.Join(getIndexPath(id), "00000.idx"))
	assert.True(t, errors.Is(err, fs.ErrNotExist))

	prev := conf.MAX_UNPACK_BYTES
	t.Cleanup(func() { conf.MAX_UNPACK_BYTES = prev })
	conf.MAX_UNPACK_BYTES = 10
	mustOK(t, os.WriteFile(path, na2Zip(t, map[string]string{"idx/a.idx": "123456", "idx/b.idx": "789012", "idx/c.idx": "3"}), 0600))
	restored, _, err = unpackNodeArchive(id, path, nil)
	assert.ErrorContains(t, err, "limit max_unpack_bytes")
	assert.Equal(t, 1, restored)
	assert.Equal(t, []string{"a.idx"}, na2Files(t, getIndexPath(id)), "b refused, c not reached, no temporary file left")
}

// Nothing is downloaded, and the read fails as before, without a record,
// without an uploaded archive, with the location gone, of another type or
// with another bucket or URL, for an index the node does not have, and for
// a file that is present.
func TestNaRestoreConditions(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-cond")
	n := na2Indexed(t, id)
	na2Upload(t)
	uploaded, _ := r.m.rec(id)
	mustOK(t, os.RemoveAll(n.IndexPath()))

	for name, set := range map[string]func(a *nodeArchive){
		"no upload":         func(a *nodeArchive) { a.UploadedAt = nil },
		"location gone":     func(a *nodeArchive) { a.Location = "gone" },
		"location azure":    func(a *nodeArchive) { a.Location = "azure" },
		"other bucket":      func(a *nodeArchive) { a.Bucket = "old" },
		"other URL":         func(a *nodeArchive) { a.URL = "http://old:9000" },
		"location not S3":   func(a *nodeArchive) { a.Location = "tsm" },
		"bucket of the URL": func(a *nodeArchive) { a.Bucket, a.URL = a.URL, a.Bucket },
	} {
		rec := uploaded
		set(&rec)
		r.m.mu.Lock()
		r.m.recs[id] = &rec
		r.m.mu.Unlock()
		_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
		assert.EqualError(t, err, e.IndexNoFile, name)
		assert.Zero(t, r.downloadCount(), name)
	}
	mustOK(t, r.m.remove(id))
	n.IndexFile("record")
	assert.Zero(t, r.downloadCount(), "no record")

	r.m.mu.Lock()
	r.m.recs[id] = &uploaded
	r.m.mu.Unlock()
	n.IndexFile("column1")
	n.IndexFile("size")
	assert.Zero(t, r.downloadCount(), "indexes the node does not have, or without a file")
	naWrite(t, id, "idx/record.idx", string(na2Entries([2]int64{0, 4}, [2]int64{4, 9})))
	n.IndexFile("record")
	assert.Zero(t, r.downloadCount(), "present")
	assert.Empty(t, r.logged())
}

// Readers of the same node during a restore wait for it and do not
// download again; all of them then find the file.
func TestNaRestoreOneDownloadForConcurrentReaders(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-concurrent")
	n := na2Indexed(t, id)
	na2Upload(t)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	r.hold, r.started = make(chan struct{}), make(chan struct{}, 10)

	results := make(chan error, 4)
	read := func() {
		_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
		results <- err
	}
	go read()
	<-r.started
	for i := 0; i < 3; i++ {
		go read()
	}
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, results, "the other readers wait")
	close(r.hold)
	for i := 0; i < 4; i++ {
		assert.NoError(t, <-results)
	}
	assert.Equal(t, 1, r.downloadCount())
}

// An archive is not downloaded for a file it does not hold: not after this
// process uploaded it (the entry names are known), and after a restart only
// once. It is for a file it holds that has gone again.
func TestNaRestoreNotAgainForFilesNotInArchive(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-again")
	n := na2Indexed(t, id)
	na2Upload(t)
	n.Indexes["line"] = &IdxInfo{Type: "line", TotalUnits: 1}

	n.IndexFile("line")
	assert.Zero(t, r.downloadCount(), "uploaded by this process: known not to hold it")
	assert.Empty(t, r.logged())

	// after a restart nothing is known
	restoreMu.Lock()
	restoredArchives = map[string]restoredArchive{}
	restoreMu.Unlock()
	n.IndexFile("line")
	assert.Equal(t, 1, r.downloadCount())
	if assert.Len(t, r.logged(), 1) {
		assert.Contains(t, r.logged()[0], "not in it")
	}
	n.IndexFile("line")
	assert.Equal(t, 1, r.downloadCount(), "the archive does not hold it")

	mustOK(t, os.Remove(filepath.Join(n.IndexPath(), "record.idx")))
	n.IndexFile("record")
	assert.Equal(t, 2, r.downloadCount())
	_, err := os.Stat(filepath.Join(n.IndexPath(), "record.idx"))
	assert.NoError(t, err)
}

// An index directory that is a symlink to the node's cache index directory:
// the files are restored through it.
func TestNaRestoreThroughCacheIdxSymlink(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-cache-idx")
	n := na2Indexed(t, id)
	na2Upload(t)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	cacheIdx := filepath.Join(uuid2CachePath(id), "idx")
	mustOK(t, os.MkdirAll(cacheIdx, 0700))
	mustOK(t, os.Symlink(cacheIdx, n.IndexPath()))

	_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
	assert.NoError(t, err)
	assert.Equal(t, 1, r.downloadCount())
	_, err = os.Stat(filepath.Join(cacheIdx, "record.idx"))
	assert.NoError(t, err)
}

// The pass is not held up by a file the node should have but the uploaded
// archive does not hold (an index whose build failed), nor when the recorded
// archive is not in the bucket any more: there is nothing to lose.
func TestNaPassNotBlockedWithoutSomethingToLose(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-nothing-to-lose")
	n := na2Indexed(t, id)
	n.Indexes["line"] = &IdxInfo{Type: "line"} // never built
	mustOK(t, n.Save())
	na2Upload(t)

	save := func() {
		n.Attributes = map[string]interface{}{"t": time.Now().UnixNano()}
		mustOK(t, n.Save())
	}
	save()
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done, "names known from the upload")
	assert.Zero(t, r.downloadCount())

	// after a restart: one download shows that the archive does not hold it
	restoreMu.Lock()
	restoredArchives = map[string]restoredArchive{}
	restoreMu.Unlock()
	save()
	done, err = RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, 1, r.downloadCount())

	// the object is gone and so is record.idx: uploaded without it
	restoreMu.Lock()
	restoredArchives = map[string]restoredArchive{}
	restoreMu.Unlock()
	mustOK(t, os.RemoveAll(n.IndexPath()))
	r.b.mu.Lock()
	delete(r.b.objects, id+".node.zip")
	r.b.mu.Unlock()
	prev := s3DownloadArchive
	s3DownloadArchive = func(string, string, *conf.LocationConfig, time.Duration) (string, error) {
		return "", errors.New("exit status 1: An error occurred (404) when calling the HeadObject operation: Not Found")
	}
	defer func() { s3DownloadArchive = prev }()
	save()
	done, err = RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	_, ok := r.b.object(id + ".node.zip")
	assert.True(t, ok, "uploaded again")
}

// The other entry points: IndexFiles (index download zip) restores the
// files of all indexes at once; EnsureBamIndex restores idx/<id>.data.bai;
// creating a subset node restores the parent's index file first, and
// restoreSourceFiles the subset index and index files of a node to copy.
func TestNaRestoreEntryPoints(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-entry")
	n := na2Indexed(t, id)
	n.Acl.SetOwner("owner")
	naWrite(t, id, "idx/line.idx", "line index")
	naWrite(t, id, "idx/"+id+".data.bai", "bai index")
	n.Indexes["line"] = &IdxInfo{Type: "line", TotalUnits: 1}
	n.Indexes["bai"] = &IdxInfo{Type: "bai"}
	mustOK(t, n.Save())
	na2Upload(t)

	mustOK(t, os.RemoveAll(n.IndexPath()))
	files := n.IndexFiles()
	sort.Strings(files)
	assert.Equal(t, []string{filepath.Join(n.IndexPath(), id+".data.bai"), filepath.Join(n.IndexPath(), "line.idx"), filepath.Join(n.IndexPath(), "record.idx")}, files)
	assert.Equal(t, 1, r.downloadCount())

	mustOK(t, os.Remove(filepath.Join(n.IndexPath(), id+".data.bai")))
	n.EnsureBamIndex()
	_, err := os.Stat(filepath.Join(n.IndexPath(), id+".data.bai"))
	assert.NoError(t, err)
	assert.Equal(t, 2, r.downloadCount())

	// a subset node of the parent's record index, whose file is missing
	mustOK(t, os.RemoveAll(n.IndexPath()))
	list := filepath.Join(t.TempDir(), "subset_indices")
	mustOK(t, os.WriteFile(list, []byte("2\n"), 0600))
	sn, err := CreateNodeUploadFor(&user.User{Uuid: "owner"}, nil, map[string]string{"parent_node": id, "parent_index": "record"}, file.FormFiles{"subset_indices": {Name: "subset_indices", Path: list}})
	if assert.NoError(t, err) {
		t.Cleanup(func() { os.RemoveAll(sn.Path()) })
		assert.Equal(t, "subset", sn.Type)
		assert.Equal(t, int64(9), sn.File.Size)
	}
	assert.Equal(t, 3, r.downloadCount())
	_, err = os.Stat(filepath.Join(n.IndexPath(), "record.idx"))
	assert.NoError(t, err, "restored before the subset node was made")

	// a node to copy: a subset node's subset index and all index files
	sub := uid("na2-entry-subset")
	s := naNode(t, sub, false)
	s.Type = "subset"
	naWrite(t, sub, sub+".subset.idx", "subset")
	naWrite(t, sub, "idx/record.idx", "subset record index")
	s.Indexes["record"] = &IdxInfo{Type: "subset", TotalUnits: 1}
	mustOK(t, s.Save())
	na2Upload(t)
	mustOK(t, os.Remove(filepath.Join(s.Path(), sub+".subset.idx")))
	mustOK(t, os.RemoveAll(s.IndexPath()))
	restoreSourceFiles(sub, true, false, "")
	_, err = os.Stat(filepath.Join(s.Path(), sub+".subset.idx"))
	assert.NoError(t, err)
	_, err = os.Stat(filepath.Join(s.IndexPath(), "record.idx"))
	assert.NoError(t, err, "unpacked with the subset index")
	assert.Equal(t, 4, r.downloadCount())
	mustOK(t, os.RemoveAll(s.IndexPath()))
	restoreSourceFiles(sub, true, false, "")
	assert.Equal(t, 4, r.downloadCount(), "without copy_indexes the index files are not needed")
	restoreSourceFiles(sub, true, true, "")
	_, err = os.Stat(filepath.Join(s.IndexPath(), "record.idx"))
	assert.NoError(t, err)
	assert.Equal(t, 5, r.downloadCount())
}

// With node archives off nothing is restored and nothing is looked up.
func TestNaRestoreOffWithNodeArchivesOff(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-off")
	n := na2Indexed(t, id)
	na2Upload(t)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	conf.AUTO_UPLOAD_NODE_DIR = false
	_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
	assert.EqualError(t, err, e.IndexNoFile)
	assert.Zero(t, r.downloadCount())
	conf.AUTO_UPLOAD_NODE_DIR = true
	_, _, err = index.New().Part("1", n.IndexFile("record"), 2)
	assert.NoError(t, err)
	assert.Equal(t, 1, r.downloadCount())
}

// After a restore that did not bring the file back (here: the download
// fails), none is tried for the node for restoreRetryAfter; then again.
func TestNaRestorePausesAfterFailure(t *testing.T) {
	r := na2Env(t)
	restoreRetryAfter = time.Hour
	id := uid("na2-pause")
	n := na2Indexed(t, id)
	na2Upload(t)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	body, _ := r.b.object(id + ".node.zip")
	r.b.mu.Lock()
	delete(r.b.objects, id+".node.zip")
	r.b.mu.Unlock()

	for i := 0; i < 3; i++ {
		_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
		assert.EqualError(t, err, e.IndexNoFile)
	}
	assert.Equal(t, 1, r.downloadCount(), "one attempt, then a pause")

	r.b.mu.Lock()
	r.b.objects[id+".node.zip"] = body
	r.b.mu.Unlock()
	_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
	assert.EqualError(t, err, e.IndexNoFile, "still paused")
	restoreMu.Lock()
	restoreNotBefore[id] = time.Now().Add(-time.Second)
	restoreMu.Unlock()
	_, _, err = index.New().Part("1", n.IndexFile("record"), 2)
	assert.NoError(t, err, "after the pause")
	assert.Equal(t, 2, r.downloadCount())
	restoreMu.Lock()
	_, paused := restoreNotBefore[id]
	restoreMu.Unlock()
	assert.False(t, paused, "a restore that brought the file back ends the pause")
}

// An index deleted since the upload does not come back with a restore of
// another file of the node.
func TestNaRestoreOnlyFilesTheNodeHas(t *testing.T) {
	r := na2Env(t)
	id := uid("na2-deleted-index")
	n := na2Indexed(t, id)
	naWrite(t, id, "idx/other.idx", string(na2Entries([2]int64{0, 13})))
	n.Indexes["other"] = &IdxInfo{Type: "other", TotalUnits: 1, Format: "array"}
	mustOK(t, n.Save())
	na2Upload(t)
	// the index other is deleted (file and entry); record.idx is lost
	delete(n.Indexes, "other")
	mustOK(t, n.Save())
	mustOK(t, os.RemoveAll(n.IndexPath()))

	_, _, err := index.New().Part("1", n.IndexFile("record"), 2)
	assert.NoError(t, err)
	assert.Equal(t, 1, r.downloadCount())
	_, err = os.Lstat(filepath.Join(n.IndexPath(), "other.idx"))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "the deleted index is not restored")
}

// The pass does not replace an uploaded archive by one built without files
// that the node has, are missing locally and could not be restored: the
// node stays marked. Once they are restored, the pass goes on.
func TestNaPassKeepsArchiveWithFilesMissingLocally(t *testing.T) {
	r := na2Env(t)
	restoreRetryAfter = time.Hour
	id := uid("na2-keep-archive")
	n := na2Indexed(t, id)
	na2Upload(t)
	before, _ := r.b.object(id + ".node.zip")
	uploads := len(r.b.uploads)
	mustOK(t, os.RemoveAll(n.IndexPath()))
	failing := s3DownloadArchive
	s3DownloadArchive = func(string, string, *conf.LocationConfig, time.Duration) (string, error) {
		return "", errors.New("exit status 1: the store does not answer")
	}

	n.Attributes = map[string]interface{}{"changed": true}
	mustOK(t, n.Save())
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.Equal(t, uploads, len(r.b.uploads), "nothing uploaded")
	now, _ := r.b.object(id + ".node.zip")
	assert.Equal(t, before, now, "the archive with the index is still the object")
	rec, _ := r.m.rec(id)
	assert.NotNil(t, rec.DirtySince, "still marked")
	assert.Contains(t, rec.LastError, "record.idx")
	assert.Contains(t, rec.LastError, "not replaced")

	// the store answers again: the pass restores the file and uploads
	s3DownloadArchive = failing
	restoreMu.Lock()
	delete(restoreNotBefore, id)
	restoreMu.Unlock()
	done, err = RunNodeArchives(time.Now().Add(48 * time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	_, err = os.Stat(filepath.Join(n.IndexPath(), "record.idx"))
	assert.NoError(t, err, "restored by the pass")
	na2Names(t, r, id, "idx/record.idx")
}

// na2Names checks that the uploaded archive of id has an entry name.
func na2Names(t *testing.T, r *na2R, id string, name string) {
	t.Helper()
	body, ok := r.b.object(id + ".node.zip")
	if !assert.True(t, ok) {
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	mustOK(t, err)
	for _, f := range zr.File {
		if f.Name == name {
			return
		}
	}
	t.Errorf("the archive of %s has no entry %s", id, name)
}
