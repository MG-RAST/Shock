package node

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/stretchr/testify/assert"
)

// Round trip of the server-to-server exchange: the export code of this
// package (openExportFile + writeExportZip, as exportNode calls them) serves a
// "peer" node directory through an httptest server, and node.ShockImport
// pulls it into the local data (and cache) directory.

const rtAuthKey = "OAuth roundtrip-secret-0123456789"

// rtData is a binary data file larger than one copy buffer.
var rtData = func() string {
	b := make([]byte, 1<<20+17)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return string(b)
}()

const (
	rtIdxRecord = "record index \x00\x01\xff\n"
	rtIdxChunk  = "chunk index \xfe\x00"
)

// rtPeerDir creates the node directory of id on the "peer": data file,
// sidecar and two index files.
func rtPeerDir(t *testing.T, id string, data string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	expTestWrite(t, dir, id+".data", data)
	expTestWrite(t, dir, id+".bson", "PEER SIDECAR")
	expTestWrite(t, dir, "idx/record.idx", rtIdxRecord)
	expTestWrite(t, dir, "idx/chunkrecord.idx", rtIdxChunk)
	return dir
}

// rtServe starts a peer and returns its location (URL ending in /node, as in
// Locations.yaml) and its request counter. The peer answers
// GET /node/<id>?export with the admin AuthKey by calling archive, anything
// else as a Shock server would refuse it.
func rtServe(t *testing.T, id string, archive func(w io.Writer) error) (*conf.LocationConfig, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/node/"+id || r.URL.RawQuery != "export" {
			http.Error(w, "unexpected request "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != rtAuthKey {
			http.Error(w, "no admin", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s.zip", id))
		if err := archive(w); err != nil {
			t.Errorf("peer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return &conf.LocationConfig{ID: "peer", Type: "Shock", URL: srv.URL + "/node", AuthKey: rtAuthKey}, &hits
}

// rtExporter is the archive of a peer running this server: what exportNode
// streams for the node directory peerDir, with the sidecar (the AuthKey is an
// admin's or the owner's) or without it (the AuthKey of a reader).
func rtExporter(t *testing.T, id string, peerDir string, sidecar bool) func(w io.Writer) error {
	return func(w io.Writer) error {
		roots := []string{peerDir}
		data, err := openExportFile(filepath.Join(peerDir, id+".data"), roots)
		if err != nil {
			return err
		}
		defer data.Close()
		return writeExportZip(w, id, data, peerDir, roots, sidecar, func(m string) { t.Errorf("peer skipped a file: %s", m) })
	}
}

// rtLocal configures an empty local data and cache directory with host_mode
// mode and returns the data and cache node directories of id; the data node
// directory holds a local sidecar.
func rtLocal(t *testing.T, mode string, id string) (dataDir string, cacheDir string) {
	t.Helper()
	prevData, prevCache, prevMode := conf.PATH_DATA, conf.PATH_CACHE, conf.HOST_MODE
	t.Cleanup(func() { conf.PATH_DATA, conf.PATH_CACHE, conf.HOST_MODE = prevData, prevCache, prevMode })
	conf.PATH_DATA, conf.PATH_CACHE, conf.HOST_MODE = t.TempDir(), t.TempDir(), mode
	dataDir = filepath.Join(conf.PATH_DATA, id[0:2], id[2:4], id[4:6], id)
	cacheDir = filepath.Join(conf.PATH_CACHE, id[0:2], id[2:4], id[4:6], id)
	expTestWrite(t, dataDir, id+".bson", "LOCAL SIDECAR")
	return dataDir, cacheDir
}

// rtNode is the local node document of id for a data file with content.
func rtNode(id string, content string) *node.Node {
	n := &node.Node{Id: id}
	n.File.Size = int64(len(content))
	n.File.Checksum = map[string]string{"md5": fmt.Sprintf("%x", md5.Sum([]byte(content)))}
	return n
}

// rtListing lists the entries below dir (relative, "/" for dirs, "@" for
// symlinks); a missing dir gives nil.
func rtListing(dir string) []string {
	var out []string
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			rel += "@"
		case fi.IsDir():
			rel += "/"
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out
}

func rtRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	assert.NoError(t, err)
	return string(b)
}

// rtAssertImported checks the local node directories after a successful
// import in host_mode mode.
func rtAssertImported(t *testing.T, mode string, id string, dataDir string, cacheDir string) {
	t.Helper()
	files := map[string]string{id + ".data": rtData, "idx/record.idx": rtIdxRecord, "idx/chunkrecord.idx": rtIdxChunk}
	for rel, want := range files {
		// not assert.Equal: a megabyte of binary in the failure message
		assert.True(t, rtRead(t, filepath.Join(dataDir, rel)) == want, "%s is not byte-identical", rel)
	}
	assert.Equal(t, "LOCAL SIDECAR", rtRead(t, filepath.Join(dataDir, id+".bson")), "local sidecar untouched")
	if mode == conf.HostModeCache {
		assert.Equal(t, []string{id + ".bson", id + ".data@", "idx/", "idx/chunkrecord.idx@", "idx/record.idx@"}, rtListing(dataDir), "symlinks in the data dir")
		assert.Equal(t, []string{id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, rtListing(cacheDir), "real files in the cache dir, no sidecar, no temporary files")
		for rel := range files {
			target, err := os.Readlink(filepath.Join(dataDir, rel))
			assert.NoError(t, err)
			assert.Equal(t, filepath.Join(cacheDir, rel), target)
		}
	} else {
		assert.Equal(t, []string{id + ".bson", id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, rtListing(dataDir), "regular files, no temporary files")
		assert.Nil(t, rtListing(cacheDir), "cache dir not used")
	}
}

// (a), (b): what writeExportZip streams is accepted by ShockImport; data and
// index files arrive byte-identical, the peer's sidecar does not replace the
// local one. The same holds for the export a reader-level AuthKey gets, which
// comes without the sidecar.
func TestExportImportRoundTrip(t *testing.T) {
	for i, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		for j, sidecar := range []bool{true, false} {
			t.Run(fmt.Sprintf("host_mode=%s/sidecar=%v", mode, sidecar), func(t *testing.T) {
				id := fmt.Sprintf("0a1b2c3d-0000-4000-8000-0000000f00%d%d", j, i)
				peerDir := rtPeerDir(t, id, rtData)
				dataDir, cacheDir := rtLocal(t, mode, id)
				export := rtExporter(t, id, peerDir, sidecar)
				var sent bytes.Buffer
				loc, hits := rtServe(t, id, func(w io.Writer) error { return export(io.MultiWriter(w, &sent)) })

				err, sum := node.ShockImport(id, rtNode(id, rtData), loc)
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, fmt.Sprintf("%x", md5.Sum([]byte(rtData))), sum)
				assert.EqualValues(t, 1, hits.Load())
				rtAssertImported(t, mode, id, dataDir, cacheDir)
				assert.Equal(t, "PEER SIDECAR", rtRead(t, filepath.Join(peerDir, id+".bson")), "peer untouched")

				entries, _ := expTestEntries(t, sent.Bytes())
				_, hasSidecar := entries[id+".bson"]
				assert.Equal(t, sidecar, hasSidecar, "sidecar in the archive the peer sent")
				assert.Len(t, entries, map[bool]int{true: 4, false: 3}[sidecar])
			})
		}
	}
}

// (c): the peer exports a data file that is not the one of the local node
// document (same size, other md5): the import fails and leaves nothing.
func TestExportImportRoundTripMd5Mismatch(t *testing.T) {
	for i, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run("host_mode="+mode, func(t *testing.T) {
			id := fmt.Sprintf("0a1b2c3d-0000-4000-8000-0000000f001%d", i)
			other := "X" + rtData[1:]
			peerDir := rtPeerDir(t, id, other)
			dataDir, cacheDir := rtLocal(t, mode, id)
			loc, hits := rtServe(t, id, rtExporter(t, id, peerDir, true))

			err, sum := node.ShockImport(id, rtNode(id, rtData), loc)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "md5")
				assert.NotContains(t, err.Error(), "roundtrip-secret")
			}
			assert.Equal(t, "", sum)
			assert.EqualValues(t, 1, hits.Load())
			assert.Equal(t, []string{id + ".bson"}, rtListing(dataDir), "nothing placed in the data dir")
			assert.Equal(t, "LOCAL SIDECAR", rtRead(t, filepath.Join(dataDir, id+".bson")))
			assert.Nil(t, rtListing(cacheDir), "nothing left in the cache dir")
		})
	}
}

// rtOldServerZip is the archive of a server before writeExportZip: a
// compressed walk of the whole node directory, with directory entries.
func rtOldServerZip(w io.Writer, peerDir string) error {
	zw := zip.NewWriter(w)
	err := filepath.Walk(peerDir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == peerDir {
			return err
		}
		rel, err := filepath.Rel(peerDir, p)
		if err != nil {
			return err
		}
		h, err := zip.FileInfoHeader(fi)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if fi.IsDir() {
			h.Name += "/"
			_, err = zw.CreateHeader(h)
			return err
		}
		h.Method = zip.Deflate
		ew, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(ew, f)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

// (d): the archive of an old server, with parts/1 and the directory entries
// idx/ and parts/, is imported like the one of writeExportZip; the extra
// entries are ignored.
func TestExportImportRoundTripOldServerZip(t *testing.T) {
	id := "0a1b2c3d-0000-4000-8000-0000000f0020"
	peerDir := rtPeerDir(t, id, rtData)
	expTestWrite(t, peerDir, "parts/1", "a part of an unfinished upload")

	// the hand-built archive has the entries this test is about
	var buf bytes.Buffer
	if !assert.NoError(t, rtOldServerZip(&buf, peerDir)) {
		return
	}
	_, entries := expTestEntries(t, buf.Bytes())
	var names []string
	for _, f := range entries {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	assert.Equal(t, []string{id + ".bson", id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx", "parts/", "parts/1"}, names)

	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run("host_mode="+mode, func(t *testing.T) {
			dataDir, cacheDir := rtLocal(t, mode, id)
			loc, _ := rtServe(t, id, func(w io.Writer) error {
				_, err := w.Write(buf.Bytes())
				return err
			})
			err, _ := node.ShockImport(id, rtNode(id, rtData), loc)
			if !assert.NoError(t, err) {
				return
			}
			rtAssertImported(t, mode, id, dataDir, cacheDir)
		})
	}
}
