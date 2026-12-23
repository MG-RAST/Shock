package node

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

// undelT is the setup of an undelete test: remote deletes and node archives
// on (naRdelEnv) and s3DownloadArchive copying the archive from the bucket
// stand-in.
type undelT struct {
	r *rdelT
	e *naT
}

func undelEnv(t *testing.T) *undelT {
	t.Helper()
	r, e, _ := naRdelEnv(t)
	prev := s3DownloadArchive
	t.Cleanup(func() { s3DownloadArchive = prev })
	s3DownloadArchive = func(name string, path string, lc *conf.LocationConfig, _ time.Duration) (string, error) {
		body, ok := e.b.object(name)
		if !ok {
			return "", errors.New("exit status 1: NoSuchKey")
		}
		return fmt.Sprintf("%x", md5.Sum(body)), os.WriteFile(path, body, 0600)
	}
	return &undelT{r, e}
}

// undelDeleted stores node id with an attribute at "s3", uploads its archive
// and deletes it.
func (u *undelT) undelDeleted(t *testing.T, id string) {
	t.Helper()
	u.r.rdelStored(t, id)
	n := s3pLoad(t, u.r.gs, id)
	n.Attributes = map[string]interface{}{"project": "kept"}
	mustOK(t, n.Save())
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
	if _, ok := u.e.b.object(archiveObjectName(id)); !assert.True(t, ok, "archive uploaded") {
		t.FailNow()
	}
	deleted, err := deleteNode(t, id)
	mustOK(t, err)
	if !assert.True(t, deleted) || !assert.False(t, u.r.ds.has(id), "node gone") {
		t.FailNow()
	}
}

// undelNoChecksum removes the archive checksum from the pending delete of
// id (a record written before checksums were recorded).
func (u *undelT) undelNoChecksum(id string) {
	u.r.m.mu.Lock()
	defer u.r.m.mu.Unlock()
	r := u.r.m.recs[rdelKey(id, "s3")]
	r.ArchiveSha256, r.ArchiveSize = "", 0
}

// undelArchive puts an archive with the document of n (and the entries
// extra) under the archive name of id into the bucket and returns it.
func (u *undelT) undelArchive(t *testing.T, id string, n *Node, extra map[string]string) []byte {
	t.Helper()
	doc, err := encodeSidecar(n)
	mustOK(t, err)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(n.Id + ".bson")
	mustOK(t, err)
	_, err = w.Write(doc)
	mustOK(t, err)
	for name, body := range extra {
		w, err = zw.Create(name)
		mustOK(t, err)
		_, err = w.Write([]byte(body))
		mustOK(t, err)
	}
	mustOK(t, zw.Close())
	u.e.b.mu.Lock()
	u.e.b.objects[archiveObjectName(id)] = buf.Bytes()
	u.e.b.mu.Unlock()
	return buf.Bytes()
}

// A node deleted with a delay comes back from its archive with its
// attributes and its location; the pending delete is dropped and its
// objects stay when the delay is over.
func TestUndeleteDuringDelay(t *testing.T) {
	u := undelEnv(t)
	rdelDelay(t, 24*time.Hour)
	id := uid("undel-delay")
	u.undelDeleted(t, id)
	rec, ok := u.r.m.get(id, "s3")
	if !assert.True(t, ok, "delete queued") {
		t.FailNow()
	}
	body, _ := u.e.b.object(archiveObjectName(id))
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(body)), rec.ArchiveSha256, "the delete records the archive")
	assert.Equal(t, int64(len(body)), rec.ArchiveSize)
	_, err := os.Stat(filepath.Join(getPath(id), id+".bson"))
	assert.True(t, os.IsNotExist(err), "local node document gone")

	n, err := Undelete(id, "")
	mustOK(t, err)
	assert.Equal(t, id, n.Id)
	assert.Equal(t, map[string]interface{}{"project": "kept"}, n.Attributes)
	assert.True(t, n.storedAt("s3"), "the node knows where its data file is")
	assert.True(t, u.r.ds.has(id), "node stored")
	assert.Zero(t, u.r.m.count(), "pending delete dropped")
	assert.FileExists(t, filepath.Join(getPath(id), id+".bson"))
	assert.FileExists(t, filepath.Join(n.IndexPath(), "record.idx"), "index file back")
	assert.True(t, lockFree(id))
	na2TempEmpty(t)

	done, err := RunRemoteDeletes(rec.NextTry.Add(time.Hour))
	assert.NoError(t, err)
	assert.Zero(t, done)
	assert.True(t, u.r.hasObject(id), "data file object kept")
	assert.Empty(t, u.r.deleted())

	// the node is a node again: it can be deleted again
	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
}

// Without a pending delete (delete_remote off, or the record is gone) the
// location is named.
func TestUndeleteFromNamedLocation(t *testing.T) {
	u := undelEnv(t)
	id := uid("undel-named")
	u.undelDeleted(t, id)
	mustOK(t, u.r.m.remove(id, "s3"))

	_, err := Undelete(id, "")
	assert.ErrorIs(t, err, ErrUndeleteNoSource)
	assert.False(t, u.r.ds.has(id))
	_, err = Undelete(id, "nosuch")
	assert.ErrorIs(t, err, ErrUndeleteNoSource)

	n, err := Undelete(id, "s3")
	mustOK(t, err)
	assert.Equal(t, map[string]interface{}{"project": "kept"}, n.Attributes)
	assert.True(t, u.r.ds.has(id))
}

// Nothing is stored when the node exists, its archive or its data file is
// gone, or the archive is not that of the node.
func TestUndeleteRefusals(t *testing.T) {
	u := undelEnv(t)
	rdelDelay(t, 24*time.Hour)

	// the node exists
	live := uid("undel-live")
	u.r.rdelStored(t, live)
	_, err := Undelete(live, "s3")
	assert.ErrorIs(t, err, ErrUndeleteExists)

	// not a node id
	_, err = Undelete("../../etc", "s3")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)

	// the archive is gone
	noArchive := uid("undel-noarchive")
	u.undelDeleted(t, noArchive)
	u.e.b.mu.Lock()
	delete(u.e.b.objects, archiveObjectName(noArchive))
	u.e.b.mu.Unlock()
	_, err = Undelete(noArchive, "")
	assert.ErrorIs(t, err, ErrUndeleteNoArchive)
	assert.False(t, u.r.ds.has(noArchive))

	// the data file object is gone
	noData := uid("undel-nodata")
	u.undelDeleted(t, noData)
	u.r.b.mu.Lock()
	delete(u.r.b.objects, noData)
	u.r.b.mu.Unlock()
	_, err = Undelete(noData, "")
	assert.ErrorIs(t, err, ErrUndeleteNoData)
	assert.False(t, u.r.ds.has(noData), "no node without its data file")
	_, serr := os.Stat(filepath.Join(getPath(noData), noData+".bson"))
	assert.True(t, os.IsNotExist(serr), "nothing unpacked")
	assert.Equal(t, 1, len(mustRecs(t, u, noData)), "pending delete kept")

	// the data file object has another size
	otherSize := uid("undel-size")
	u.undelDeleted(t, otherSize)
	u.r.b.mu.Lock()
	u.r.b.objects[otherSize] = "short"
	u.r.b.mu.Unlock()
	_, err = Undelete(otherSize, "")
	assert.ErrorContains(t, err, "bytes")
	assert.False(t, u.r.ds.has(otherSize))

	// the data file object is not the one the node had (ETag)
	otherTag := uid("undel-etag")
	u.undelDeleted(t, otherTag)
	u.r.b.mu.Lock()
	u.r.b.etags[otherTag] = "0123456789abcdef0123456789abcdef"
	u.r.b.mu.Unlock()
	_, err = Undelete(otherTag, "")
	assert.ErrorIs(t, err, ErrUndeleteNoData)
	assert.ErrorContains(t, err, "ETag")
	assert.False(t, u.r.ds.has(otherTag))

	// the archive of another node under this node's name
	wrong, other := uid("undel-wrong"), uid("undel-other")
	u.undelDeleted(t, wrong)
	u.undelDeleted(t, other)
	body, _ := u.e.b.object(archiveObjectName(other))
	u.e.b.mu.Lock()
	u.e.b.objects[archiveObjectName(wrong)] = body
	u.e.b.mu.Unlock()
	_, err = Undelete(wrong, "")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.ErrorContains(t, err, "not the one recorded", "refused by the checksum of the pending delete")
	assert.False(t, u.r.ds.has(wrong))
	// the same without a recorded checksum: refused by its content
	u.undelNoChecksum(wrong)
	_, err = Undelete(wrong, "")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.ErrorContains(t, err, "no entry")
	assert.False(t, u.r.ds.has(wrong))

	// a document of another node inside the archive
	var buf bytes.Buffer
	zr, zerr := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	mustOK(t, zerr)
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		if f.Name != other+".bson" {
			continue
		}
		rc, oerr := f.Open()
		mustOK(t, oerr)
		w, cerr := zw.Create(wrong + ".bson")
		mustOK(t, cerr)
		b := new(bytes.Buffer)
		_, cerr = b.ReadFrom(rc)
		mustOK(t, cerr)
		rc.Close()
		_, cerr = w.Write(b.Bytes())
		mustOK(t, cerr)
	}
	mustOK(t, zw.Close())
	u.e.b.mu.Lock()
	u.e.b.objects[archiveObjectName(wrong)] = buf.Bytes()
	u.e.b.mu.Unlock()
	_, err = Undelete(wrong, "")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.ErrorContains(t, err, other)
	assert.False(t, u.r.ds.has(wrong))
	na2TempEmpty(t)
}

func mustRecs(t *testing.T, u *undelT, id string) []remoteDelete {
	t.Helper()
	recs, err := u.r.m.forNode(id)
	mustOK(t, err)
	return recs
}

// The request is for admins: without a user it is refused; on a server
// without authentication it is a POST that answers with the node.
func TestUndeleteRequest(t *testing.T) {
	u := undelEnv(t)
	useLogger()
	id := uid("undel-request")
	u.undelDeleted(t, id)
	router := chi.NewRouter()
	router.HandleFunc("/node/{nid}/undelete", UndeleteRequest)
	serve := func(method string, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	prev := conf.USE_AUTH
	t.Cleanup(func() { conf.USE_AUTH = prev })

	conf.USE_AUTH = true
	assert.Equal(t, http.StatusUnauthorized, serve("POST", "/node/"+id+"/undelete").Code)
	assert.False(t, u.r.ds.has(id))

	conf.USE_AUTH = false
	assert.Equal(t, http.StatusMethodNotAllowed, serve("GET", "/node/"+id+"/undelete").Code)
	assert.Equal(t, http.StatusNotFound, serve("POST", "/node/"+uid("undel-unknown")+"/undelete").Code)
	rec := serve("POST", "/node/"+id+"/undelete?location=s3")
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), id)
	assert.True(t, u.r.ds.has(id))
	assert.Equal(t, http.StatusConflict, serve("POST", "/node/"+id+"/undelete").Code)
}

// An archive from the bucket alone (no checksum recorded) must not make a
// node that uses the data of another node, a local path or virtual parts;
// the archive of a data holder is never a node.
func TestUndeleteUntrustedArchive(t *testing.T) {
	u := undelEnv(t)
	victim := uid("undel-victim")
	u.r.rdelStored(t, victim)

	for name, doc := range map[string]func(n *Node){
		"data file of another node": func(n *Node) { n.File.Path = dataPath(victim); n.File.Size = 3 },
		"virtual parts":             func(n *Node) { n.File.Virtual = true; n.File.VirtualParts = []string{victim}; n.File.Size = 3 },
		"local path":                func(n *Node) { n.File.Path = "/etc/hostname"; n.File.Size = 3 },
	} {
		id := uid("undel-untrusted-" + name)
		n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of("abc")}, "")}
		n.Acl.Read = []string{"public"}
		doc(n)
		u.undelArchive(t, id, n, nil)
		_, err := Undelete(id, "s3")
		assert.ErrorIs(t, err, ErrUndeleteUntrusted, name)
		assert.False(t, u.r.ds.has(id), name)
		_, serr := os.Stat(getPath(id))
		assert.True(t, os.IsNotExist(serr), name+": nothing left in the data directory")
	}

	holder := uid("undel-holder")
	since := time.Now()
	u.undelArchive(t, holder, &Node{Id: holder, Indexes: Indexes{}, DataHolderSince: &since}, nil)
	_, err := Undelete(holder, "s3")
	assert.ErrorIs(t, err, ErrUndeleteBadArchive)
	assert.False(t, u.r.ds.has(holder))

	// a node without a file comes back from the bucket alone
	plain := uid("undel-plain")
	p := &Node{Id: plain, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	p.Attributes = map[string]interface{}{"k": "v"}
	u.undelArchive(t, plain, p, nil)
	t.Cleanup(func() { os.RemoveAll(getPath(plain)) })
	n, err := Undelete(plain, "s3")
	mustOK(t, err)
	assert.Equal(t, map[string]interface{}{"k": "v"}, n.Attributes)
}

// A copy node comes back with a recorded checksum if the node whose data
// file it uses exists, and not if that node is gone.
func TestUndeleteCopyNode(t *testing.T) {
	u := undelEnv(t)
	rdelDelay(t, 24*time.Hour)
	src, cp := uid("undel-src"), uid("undel-copy")
	u.r.rdelStored(t, src)
	c := &Node{Id: cp, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(s3pContent)}, dataPath(src))}
	c.File.Size = int64(len(s3pContent))
	mustOK(t, c.Mkdir())
	t.Cleanup(func() { os.RemoveAll(getPath(cp)) })
	mustOK(t, c.Save())
	_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	mustOK(t, err)
	deleted, err := deleteNode(t, cp)
	mustOK(t, err)
	assert.True(t, deleted)
	rec, ok := u.r.m.get(cp, "s3")
	if !assert.True(t, ok) || !assert.NotEmpty(t, rec.ArchiveSha256) {
		t.FailNow()
	}

	// the source is gone
	srcNode := s3pLoad(t, u.r.gs, src)
	u.r.gs.mu.Lock()
	delete(u.r.gs.nodes, src)
	u.r.gs.mu.Unlock()
	_, err = Undelete(cp, "")
	assert.ErrorIs(t, err, ErrUndeleteNoData)
	assert.ErrorContains(t, err, src)
	assert.False(t, u.r.ds.has(cp))
	_, serr := os.Stat(filepath.Join(getPath(cp), cp+".bson"))
	assert.True(t, os.IsNotExist(serr))

	// the source exists
	mustOK(t, u.r.gs.memStore.Upsert(srcNode))
	n, err := Undelete(cp, "")
	mustOK(t, err)
	assert.Equal(t, dataPath(src), n.File.Path)
	assert.True(t, u.r.ds.has(cp))
}

// A call that fails after it wrote the document (the record cannot be
// stored) leaves no node document: a later reload of the data directory
// would store the node. A directory that was there is kept; one this call
// made is removed. A document that was there is never replaced or removed.
func TestUndeleteFailureLeavesNoDocument(t *testing.T) {
	u := undelEnv(t)
	id := uid("undel-fail")
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	u.undelArchive(t, id, n, map[string]string{"idx/record.idx": "index"})
	sidecar := filepath.Join(getPath(id), id+".bson")
	t.Cleanup(func() { os.RemoveAll(getPath(id)) })

	u.r.ds.failSave[id] = errors.New("write concern timeout")
	_, err := Undelete(id, "s3")
	assert.ErrorContains(t, err, "storing the node")
	assert.False(t, u.r.ds.has(id))
	_, serr := os.Stat(getPath(id))
	assert.True(t, os.IsNotExist(serr), "the node directory this call made is gone")

	mustOK(t, os.MkdirAll(getPath(id), 0700))
	_, err = Undelete(id, "s3")
	assert.ErrorContains(t, err, "storing the node")
	assert.DirExists(t, getPath(id))
	_, serr = os.Stat(sidecar)
	assert.True(t, os.IsNotExist(serr), "no document left")

	// a document that is there is not touched, also when nothing fails
	delete(u.r.ds.failSave, id)
	mustOK(t, os.WriteFile(sidecar, []byte("local document"), 0600))
	_, err = Undelete(id, "s3")
	assert.ErrorIs(t, err, ErrUndeleteLocalDocument)
	assert.False(t, u.r.ds.has(id))
	got, rerr := os.ReadFile(sidecar)
	mustOK(t, rerr)
	assert.Equal(t, "local document", string(got))

	mustOK(t, os.Remove(sidecar))
	_, err = Undelete(id, "s3")
	mustOK(t, err)
	assert.True(t, u.r.ds.has(id))
}

// Only an id as this server writes it names a node.
func TestUndeleteCanonicalID(t *testing.T) {
	u := undelEnv(t)
	id := uid("undel-canonical")
	for _, spelled := range []string{"urn:uuid:" + id, strings.ToUpper(id), "{" + id + "}", id + "/", "../" + id} {
		n := &Node{Id: spelled, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
		u.undelArchive(t, spelled, n, nil)
		_, err := Undelete(spelled, "s3")
		assert.ErrorIs(t, err, ErrUndeleteBadArchive, spelled)
		assert.False(t, u.r.ds.has(spelled), spelled)
	}
}
