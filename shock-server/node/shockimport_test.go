package node

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// pullAuthKey is the AuthKey of the "peer" location; it must reach the peer
// verbatim and never appear in an error.
const pullAuthKey = "OAuth pull-secret-0123456789"

// pullEntry is an entry of a test export archive; mode 0 is a regular file.
type pullEntry struct {
	name string
	body string
	mode os.FileMode
}

// pullZip builds an export archive.
func pullZip(t *testing.T, entries ...pullEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		} else {
			h.SetMode(0644)
		}
		w, err := zw.CreateHeader(h)
		mustOK(t, err)
		_, err = w.Write([]byte(e.body))
		mustOK(t, err)
	}
	mustOK(t, zw.Close())
	return buf.Bytes()
}

// pullPeer is an httptest stand-in for a peer Shock server; it records the
// requests it gets.
type pullPeer struct {
	srv  *httptest.Server
	hits atomic.Int32
	mu   sync.Mutex
	reqs []*http.Request
}

func (p *pullPeer) requests() []*http.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*http.Request(nil), p.reqs...)
}

// pullServe starts a peer with handler h and configures it as location
// "peer" (URL ending in /node, as in Locations.yaml).
func pullServe(t *testing.T, h http.HandlerFunc) *pullPeer {
	t.Helper()
	p := &pullPeer{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		p.mu.Lock()
		p.reqs = append(p.reqs, r.Clone(r.Context()))
		p.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(p.srv.Close)
	conf.LocationsMap["peer"] = &conf.LocationConfig{ID: "peer", Type: "Shock", URL: p.srv.URL + "/node", AuthKey: pullAuthKey}
	return p
}

// pullServeZip starts a peer that answers every request with archive.
func pullServeZip(t *testing.T, archive []byte) *pullPeer {
	return pullServe(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(archive)
	})
}

// pullSetup sets up the configuration (host_mode mode, a cache_path, short
// timeouts) and an empty node store.
func pullSetup(t *testing.T, mode string) *delStore {
	t.Helper()
	s := useDelStore(t, http.StatusOK, delContent)
	prevMode := conf.HOST_MODE
	prevPoll, prevIdle, prevHeader := fmOpenTransitPoll, shockImportIdleTimeout, shockImportHeaderTimeout
	t.Cleanup(func() {
		conf.HOST_MODE = prevMode
		fmOpenTransitPoll, shockImportIdleTimeout, shockImportHeaderTimeout = prevPoll, prevIdle, prevHeader
	})
	conf.HOST_MODE = mode
	fmOpenTransitPoll = 10 * time.Millisecond
	shockImportIdleTimeout = 5 * time.Second
	shockImportHeaderTimeout = 5 * time.Second
	return s
}

// pullNode stores node id with a file of content at the given locations.
func pullNode(t *testing.T, s *delStore, id string, content string, locs ...string) *Node {
	t.Helper()
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{"md5": md5Of(content)}, "")}
	n.File.Size = int64(len(content))
	for _, l := range locs {
		n.Locations = append(n.Locations, Location{ID: l, Stored: true})
	}
	mustOK(t, n.Mkdir())
	t.Cleanup(func() {
		os.RemoveAll(n.Path())
		os.RemoveAll(uuid2CachePath(id))
		cache.Forget(id)
	})
	s.nodes[id] = copyNode(n)
	return n
}

// pullListing lists the entries below dir (relative, "/" for dirs, "@" for
// symlinks); a missing dir gives nil.
func pullListing(t *testing.T, dir string) []string {
	t.Helper()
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
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out
}

// pullOpen reads the file at p through FMOpen.
func pullOpen(t *testing.T, p string) string {
	t.Helper()
	f, err := FMOpen(p)
	mustOK(t, err)
	defer f.Close()
	b, err := io.ReadAll(f)
	mustOK(t, err)
	return string(b)
}

func pullIsSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func pullIsRegular(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

const pullContent = "ACGT data file of the pulled node\n"

// pullGoodArchive is an export archive as an old server sends it: data file,
// sidecar, two index files, a directory entry and an unexpected entry.
func pullGoodArchive(t *testing.T, id string) []byte {
	return pullZip(t,
		pullEntry{name: id + ".data", body: pullContent},
		pullEntry{name: id + ".bson", body: "PEER SIDECAR"},
		pullEntry{name: "idx/", mode: os.ModeDir | 0755},
		pullEntry{name: "idx/record.idx", body: "record index"},
		pullEntry{name: "idx/chunkrecord.idx", body: "chunk index"},
		pullEntry{name: "idx/sub/deep.idx", body: "skipped"},
		pullEntry{name: "README", body: "skipped"},
	)
}

// The data file and the index files of a node with data only on the peer are
// imported as regular files into the data node dir (host_mode=master); the
// local sidecar stays, although the archive has one.
func TestPullImportMaster(t *testing.T) {
	for _, mode := range []string{conf.HostModeMaster, ""} { // "" as in packages that never read the config
		t.Run("mode="+mode, func(t *testing.T) {
			s := pullSetup(t, mode)
			id := "a0b1c2d3-0000-4000-8000-00000000a001"
			pullNode(t, s, id, pullContent, "peer")
			bson := filepath.Join(uuid2Path(id), id+".bson")
			mustOK(t, os.WriteFile(bson, []byte("LOCAL SIDECAR"), 0600))
			peer := pullServeZip(t, pullGoodArchive(t, id))

			assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
			assert.EqualValues(t, 1, peer.hits.Load())
			r := peer.requests()[0]
			assert.Equal(t, "/node/"+id, r.URL.Path)
			assert.Equal(t, "export", r.URL.RawQuery)
			assert.Equal(t, pullAuthKey, r.Header.Get("Authorization"), "AuthKey sent verbatim")

			assert.True(t, pullIsRegular(dataPath(id)), "regular data file")
			assert.Equal(t, "LOCAL SIDECAR", readData(t, bson), "local sidecar untouched")
			assert.Equal(t, "record index", readData(t, filepath.Join(uuid2Path(id), "idx", "record.idx")))
			assert.Equal(t, "chunk index", readData(t, filepath.Join(uuid2Path(id), "idx", "chunkrecord.idx")))
			assert.Equal(t, []string{id + ".bson", id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, pullListing(t, uuid2Path(id)), "nothing else, no temporary files")
			fi, err := os.Stat(dataPath(id))
			mustOK(t, err)
			assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
			assert.Nil(t, pullListing(t, uuid2CachePath(id)), "cache dir not used")
			cache.CacheMapLock.Lock()
			_, cached := cache.CacheMap[id]
			cache.CacheMapLock.Unlock()
			assert.False(t, cached, "a regular data file is not registered with the cache reaper")
			assert.Empty(t, conf.TransitMap)

			// read again: served from disk
			assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
			assert.EqualValues(t, 1, peer.hits.Load())
		})
	}
}

// host_mode=cache: the files go to the cache node dir, the data node dir gets
// symlinks, the copy is registered with the cache reaper. A dangling link of
// an evicted copy is replaced.
func TestPullImportCache(t *testing.T) {
	s := pullSetup(t, conf.HostModeCache)
	id := "a0b1c2d3-0000-4000-8000-00000000a002"
	pullNode(t, s, id, pullContent, "peer")
	bson := filepath.Join(uuid2Path(id), id+".bson")
	mustOK(t, os.WriteFile(bson, []byte("LOCAL SIDECAR"), 0600))
	mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
	mustOK(t, os.Symlink(cachePath(id), dataPath(id))) // evicted: dangling
	peer := pullServeZip(t, pullGoodArchive(t, id))

	assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
	assert.EqualValues(t, 1, peer.hits.Load())
	assert.True(t, pullIsRegular(cachePath(id)))
	assert.True(t, cache.LinksInto(dataPath(id), id), "data file links into the cache dir")
	assert.True(t, cache.IsCachedCopy(id))
	for name, content := range map[string]string{"record.idx": "record index", "chunkrecord.idx": "chunk index"} {
		real := filepath.Join(uuid2CachePath(id), "idx", name)
		link := filepath.Join(uuid2Path(id), "idx", name)
		assert.True(t, pullIsRegular(real), name)
		assert.True(t, pullIsSymlink(link), name)
		assert.Equal(t, content, readData(t, link), name)
	}
	assert.Equal(t, "LOCAL SIDECAR", readData(t, bson))
	assert.Equal(t, []string{id + ".bson", id + ".data@", "idx/", "idx/chunkrecord.idx@", "idx/record.idx@"}, pullListing(t, uuid2Path(id)))
	assert.Equal(t, []string{id + ".data", "idx/", "idx/chunkrecord.idx", "idx/record.idx"}, pullListing(t, uuid2CachePath(id)), "no temporary files, no sidecar")
	cache.CacheMapLock.Lock()
	_, cached := cache.CacheMap[id]
	cache.CacheMapLock.Unlock()
	assert.True(t, cached, "registered with the cache reaper")
}

// host_mode=cache refuses a pinned cache dir before contacting the peer.
func TestPullImportCacheRefusesPinned(t *testing.T) {
	s := pullSetup(t, conf.HostModeCache)
	id := "a0b1c2d3-0000-4000-8000-00000000a003"
	n := pullNode(t, s, id, pullContent, "peer")
	mustOK(t, os.MkdirAll(uuid2CachePath(id), 0700))
	mustOK(t, os.WriteFile(cachePath(id), []byte("copy node's data"), 0600))
	mustOK(t, cache.Keep(id))
	peer := pullServeZip(t, pullGoodArchive(t, id))

	err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
	assert.ErrorContains(t, err, "pinned")
	assert.Zero(t, peer.hits.Load())
	assert.Equal(t, "copy node's data", readData(t, cachePath(id)))
	_, err = FMOpen(dataPath(id))
	assert.Error(t, err)
	assert.Zero(t, peer.hits.Load())
}

// pullAssertNothingPlaced checks that a failed import of id left the node
// dirs as pullNode created them.
func pullAssertNothingPlaced(t *testing.T, id string, what string) {
	t.Helper()
	assert.Equal(t, []string{"idx/"}, pullListing(t, uuid2Path(id)), what)
	l := pullListing(t, uuid2CachePath(id))
	assert.True(t, l == nil || (len(l) == 1 && l[0] == "idx/"), "%s: cache dir %v", what, l)
}

// pullImportFails runs ShockImport of id against archive and checks that it
// fails with want in the error, leaving nothing behind.
func pullImportFails(t *testing.T, mode string, archive []byte, size int64, md5 string, want string) {
	t.Helper()
	s := pullSetup(t, mode)
	id := "a0b1c2d3-0000-4000-8000-00000000bad0"
	n := pullNode(t, s, id, pullContent, "peer")
	if size >= 0 {
		n.File.Size = size
	}
	if md5 != "" {
		n.File.Checksum["md5"] = md5
	}
	pullServeZip(t, archive)
	err, sum := ShockImport(id, n, conf.LocationsMap["peer"])
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), want)
		assert.NotContains(t, err.Error(), "pull-secret")
	}
	assert.Equal(t, "", sum)
	pullAssertNothingPlaced(t, id, want)
}

// Entry names that could escape the node dir refuse the whole archive, also
// when they would not be extracted.
func TestPullRejectsZipSlip(t *testing.T) {
	id := "a0b1c2d3-0000-4000-8000-00000000bad0"
	for _, bad := range []struct{ name, want string }{
		{"../" + id + ".data", `".."`},
		{"idx/../../../escape.idx", `".."`},
		{"idx/..", `".."`},
		{"..", `".."`},
		{"x/../../" + id + ".bson", `".."`},
		{"/" + id + ".data", "absolute"},
		{"/etc/cron.d/x", "absolute"},
		{"idx\\record.idx", "backslash"},
		{"..\\..\\evil", "backslash"},
	} {
		for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
			t.Run(mode+":"+bad.name, func(t *testing.T) {
				archive := pullZip(t,
					pullEntry{name: id + ".data", body: pullContent},
					pullEntry{name: "idx/record.idx", body: "record index"},
					pullEntry{name: bad.name, body: "evil"},
				)
				pullImportFails(t, mode, archive, -1, "", bad.want)
				_, err := os.Lstat(filepath.Join(conf.PATH_DATA, "escape.idx"))
				assert.True(t, os.IsNotExist(err))
			})
		}
	}
}

// A symlink (or other non-regular) entry under a name that would be
// extracted refuses the archive; under a name that is skipped it is ignored.
func TestPullSymlinkEntries(t *testing.T) {
	id := "a0b1c2d3-0000-4000-8000-00000000bad0"
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run(mode+":data", func(t *testing.T) {
			pullImportFails(t, mode, pullZip(t,
				pullEntry{name: id + ".data", body: "/etc/passwd", mode: os.ModeSymlink | 0777},
			), -1, "", "not a regular file")
		})
		t.Run(mode+":idx", func(t *testing.T) {
			pullImportFails(t, mode, pullZip(t,
				pullEntry{name: id + ".data", body: pullContent},
				pullEntry{name: "idx/record.idx", body: "/etc/passwd", mode: os.ModeSymlink | 0777},
			), -1, "", "not a regular file")
		})
		t.Run(mode+":dir", func(t *testing.T) {
			pullImportFails(t, mode, pullZip(t,
				pullEntry{name: id + ".data", body: pullContent},
				pullEntry{name: "idx/record.idx", mode: os.ModeDir | 0755},
			), -1, "", "not a regular file")
		})
	}
	t.Run("skipped", func(t *testing.T) {
		s := pullSetup(t, conf.HostModeMaster)
		id := "a0b1c2d3-0000-4000-8000-00000000a004"
		n := pullNode(t, s, id, pullContent, "peer")
		pullServeZip(t, pullZip(t,
			pullEntry{name: id + ".data", body: pullContent},
			pullEntry{name: id + ".bson", body: "/etc/passwd", mode: os.ModeSymlink | 0777},
			pullEntry{name: "link", body: "/etc/passwd", mode: os.ModeSymlink | 0777},
		))
		err, sum := ShockImport(id, n, conf.LocationsMap["peer"])
		mustOK(t, err)
		assert.Equal(t, md5Of(pullContent), sum)
		assert.Equal(t, []string{id + ".data", "idx/"}, pullListing(t, uuid2Path(id)))
	})
}

func TestPullRejectsBadArchives(t *testing.T) {
	id := "a0b1c2d3-0000-4000-8000-00000000bad0"
	wrong := strings.Repeat("X", len(pullContent))
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		for _, c := range []struct {
			name    string
			archive []byte
			size    int64
			md5     string
			want    string
		}{
			{"wrong md5", pullZip(t, pullEntry{name: id + ".data", body: wrong}, pullEntry{name: "idx/record.idx", body: "i"}), -1, "", "md5"},
			{"md5 of the node differs", pullZip(t, pullEntry{name: id + ".data", body: pullContent}), -1, md5Of("other"), "md5"},
			{"longer", pullZip(t, pullEntry{name: id + ".data", body: pullContent + "more"}), -1, "", "bytes"},
			{"shorter", pullZip(t, pullEntry{name: id + ".data", body: pullContent[:5]}), -1, "", "bytes"},
			{"empty node", pullZip(t, pullEntry{name: id + ".data", body: pullContent}), 0, "", "bytes"},
			{"no data entry", pullZip(t, pullEntry{name: id + ".bson", body: "b"}, pullEntry{name: "idx/record.idx", body: "i"}), -1, "", "no entry"},
			{"data of another node", pullZip(t, pullEntry{name: "a0b1c2d3-0000-4000-8000-00000000ffff.data", body: pullContent}), -1, "", "no entry"},
			{"duplicate data entry", pullZip(t, pullEntry{name: id + ".data", body: pullContent}, pullEntry{name: id + ".data", body: wrong}), -1, "", "more than once"},
			{"not a zip", []byte("<html>login</html>"), -1, "", "archive"},
		} {
			t.Run(mode+":"+c.name, func(t *testing.T) {
				pullImportFails(t, mode, c.archive, c.size, c.md5, c.want)
			})
		}
	}
}

// A node without an md5 cannot be verified: nothing is fetched.
func TestPullRequiresMd5(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a005"
	n := pullNode(t, s, id, pullContent, "peer")
	n.File.Checksum = map[string]string{}
	s.nodes[id] = copyNode(n)
	peer := pullServeZip(t, pullGoodArchive(t, id))
	err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
	assert.ErrorContains(t, err, "no md5")
	_, err = FMOpen(dataPath(id))
	assert.Error(t, err)
	assert.Zero(t, peer.hits.Load())
	pullAssertNothingPlaced(t, id, "no md5")
}

func TestPullPeerErrors(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := pullSetup(t, conf.HostModeMaster)
			id := "a0b1c2d3-0000-4000-8000-00000000a006"
			n := pullNode(t, s, id, pullContent, "peer")
			peer := pullServe(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				w.Write(pullGoodArchive(t, id)) // the body is not used
			})
			err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), http.StatusText(status))
				assert.NotContains(t, err.Error(), "pull-secret")
			}
			pullAssertNothingPlaced(t, id, "status")

			_, err = FMOpen(dataPath(id))
			assert.ErrorContains(t, err, "not found in any location")
			assert.EqualValues(t, 2, peer.hits.Load(), "?export only, no ?download fallback")
			for _, r := range peer.requests() {
				assert.Equal(t, "export", r.URL.RawQuery)
			}
			pullAssertNothingPlaced(t, id, "status via FMOpen")
		})
	}
}

// A peer that stops sending is cut off by the idle watchdog; one that never
// answers by the response header timeout.
func TestPullStalledPeer(t *testing.T) {
	for _, stall := range []string{"body", "headers"} {
		t.Run(stall, func(t *testing.T) {
			s := pullSetup(t, conf.HostModeMaster)
			shockImportIdleTimeout = 300 * time.Millisecond
			shockImportHeaderTimeout = 300 * time.Millisecond
			id := "a0b1c2d3-0000-4000-8000-00000000a007"
			n := pullNode(t, s, id, pullContent, "peer")
			archive := pullGoodArchive(t, id)
			release := make(chan struct{})
			pullServe(t, func(w http.ResponseWriter, r *http.Request) {
				if stall == "body" {
					w.Header().Set("Content-Length", "100000")
					w.WriteHeader(http.StatusOK)
					w.Write(archive[:len(archive)/2])
					w.(http.Flusher).Flush()
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			defer close(release)
			begin := time.Now()
			err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
			took := time.Since(begin)
			if assert.Error(t, err) && stall == "body" {
				assert.Contains(t, err.Error(), "no data for")
			}
			assert.Less(t, took, 5*time.Second, "bounded by the timeout")
			pullAssertNothingPlaced(t, id, stall)
		})
	}
}

// A slow peer that keeps sending is not cut off: the watchdog counts idle
// time, not the transfer time.
func TestPullSlowPeerNotCutOff(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	shockImportIdleTimeout = 300 * time.Millisecond
	id := "a0b1c2d3-0000-4000-8000-00000000a008"
	n := pullNode(t, s, id, pullContent, "peer")
	archive := pullGoodArchive(t, id)
	pullServe(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := (len(archive) + 7) / 8
		for i := 0; i < len(archive); i += chunk {
			w.Write(archive[i:min(i+chunk, len(archive))])
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond) // 800 ms in all
		}
	})
	err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
	mustOK(t, err)
	assert.Equal(t, pullContent, readData(t, dataPath(id)))
}

func TestPullRedirectRefused(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a009"
	n := pullNode(t, s, id, pullContent, "peer")
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Write(pullGoodArchive(t, id))
	}))
	defer target.Close()
	pullServe(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
	})
	err, _ := ShockImport(id, n, conf.LocationsMap["peer"])
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "redirect refused")
		assert.NotContains(t, err.Error(), "pull-secret")
	}
	assert.Zero(t, targetHits.Load(), "redirect not followed")
	pullAssertNothingPlaced(t, id, "redirect")
}

// TLS certificates are verified (the default): a self-signed peer fails.
func TestPullVerifiesTLS(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a00a"
	n := pullNode(t, s, id, pullContent, "peer")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(pullGoodArchive(t, id))
	}))
	defer srv.Close()
	srv.Config.ErrorLog = nil
	err, _ := ShockImport(id, n, &conf.LocationConfig{ID: "tls", Type: "Shock", URL: srv.URL + "/node", AuthKey: pullAuthKey})
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "certificate")
	}
	pullAssertNothingPlaced(t, id, "tls")
}

// Concurrent reads of a node whose data file is missing fetch it once.
func TestPullConcurrentFMOpenFetchOnce(t *testing.T) {
	for _, mode := range []string{conf.HostModeMaster, conf.HostModeCache} {
		t.Run(mode, func(t *testing.T) {
			s := pullSetup(t, mode)
			id := "a0b1c2d3-0000-4000-8000-00000000a00b"
			pullNode(t, s, id, pullContent, "peer")
			archive := pullGoodArchive(t, id)
			peer := pullServe(t, func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(200 * time.Millisecond)
				w.Write(archive)
			})
			const readers = 25
			var wg sync.WaitGroup
			got := make([]string, readers)
			errs := make([]error, readers)
			start := make(chan struct{})
			for i := 0; i < readers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					f, err := FMOpen(dataPath(id))
					errs[i] = err
					if err == nil {
						b, _ := io.ReadAll(f)
						f.Close()
						got[i] = string(b)
					}
				}(i)
			}
			close(start)
			wg.Wait()
			for i := 0; i < readers; i++ {
				assert.NoError(t, errs[i], i)
				assert.Equal(t, pullContent, got[i], i)
			}
			assert.EqualValues(t, 1, peer.hits.Load(), "the peer is asked once")
			assert.Empty(t, conf.TransitMap)
		})
	}
}

// A location ID missing from Locations.yaml (H stamped nodes with a
// hostname) is skipped; the next location serves the node.
func TestPullUnknownLocationSkipped(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a00c"
	pullNode(t, s, id, pullContent, "shock-h1.mcs.anl.gov", "peer")
	peer := pullServeZip(t, pullGoodArchive(t, id))
	assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
	assert.EqualValues(t, 1, peer.hits.Load())

	// only unknown locations: an error, not a crash
	id2 := "a0b1c2d3-0000-4000-8000-00000000a00d"
	pullNode(t, s, id2, pullContent, "shock-h1.mcs.anl.gov", "britain-old")
	_, err := FMOpen(dataPath(id2))
	assert.ErrorContains(t, err, "not found in any location")
}

// After waiting for another request's transfer, FMOpen opens the file that
// transfer restored instead of downloading again.
func TestPullFMOpenReopensAfterTransit(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a00e"
	n := pullNode(t, s, id, pullContent, "peer")
	peer := pullServeZip(t, pullGoodArchive(t, id))

	TransitMapMutex.Lock()
	n.SetInTransit()
	TransitMapMutex.Unlock()
	done := make(chan string, 1)
	go func() {
		f, err := FMOpen(dataPath(id))
		if err != nil {
			done <- "ERR: " + err.Error()
			return
		}
		b, _ := io.ReadAll(f)
		f.Close()
		done <- string(b)
	}()
	assertWaiting(t, done, "FMOpen while the node is in transit")
	// the other transfer restores the file and ends
	mustOK(t, os.WriteFile(dataPath(id), []byte(pullContent), 0600))
	n.UnSetInTransitLocked()
	assert.Equal(t, pullContent, waitFor(t, done, 5*time.Second, "FMOpen"))
	assert.Zero(t, peer.hits.Load(), "no second download")
}

// Existing symlinks at the destinations are replaced, never written through:
// a dangling data link to an outside path, an index file link and an idx dir
// link to outside files.
func TestPullNeverWritesThroughSymlinks(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	id := "a0b1c2d3-0000-4000-8000-00000000a00f"
	pullNode(t, s, id, pullContent, "peer")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	mustOK(t, os.WriteFile(victim, []byte("victim"), 0600))
	mustOK(t, os.Symlink(filepath.Join(outside, "dangling"), dataPath(id)))
	mustOK(t, os.Symlink(victim, filepath.Join(uuid2Path(id), "idx", "record.idx")))
	peer := pullServeZip(t, pullGoodArchive(t, id))

	assert.Equal(t, pullContent, pullOpen(t, dataPath(id)))
	assert.EqualValues(t, 1, peer.hits.Load())
	assert.True(t, pullIsRegular(dataPath(id)))
	assert.NoFileExists(t, filepath.Join(outside, "dangling"))
	assert.True(t, pullIsRegular(filepath.Join(uuid2Path(id), "idx", "record.idx")))
	assert.Equal(t, "record index", readData(t, filepath.Join(uuid2Path(id), "idx", "record.idx")))
	assert.Equal(t, "victim", readData(t, victim))

	// the idx dir itself a link (handleIdxZipFile makes those)
	id2 := "a0b1c2d3-0000-4000-8000-00000000a010"
	pullNode(t, s, id2, pullContent, "peer")
	mustOK(t, os.Remove(filepath.Join(uuid2Path(id2), "idx")))
	outIdx := filepath.Join(outside, "idx")
	mustOK(t, os.Mkdir(outIdx, 0700))
	mustOK(t, os.Symlink(outIdx, filepath.Join(uuid2Path(id2), "idx")))
	peer2 := pullServeZip(t, pullGoodArchive(t, id2))
	n2, _ := Load(id2)
	err, _ := ShockImport(id2, n2, conf.LocationsMap["peer"])
	mustOK(t, err)
	assert.EqualValues(t, 1, peer2.hits.Load())
	fi, err := os.Lstat(filepath.Join(uuid2Path(id2), "idx"))
	mustOK(t, err)
	assert.True(t, fi.IsDir(), "real idx dir")
	assert.Equal(t, "record index", readData(t, filepath.Join(uuid2Path(id2), "idx", "record.idx")))
	assert.Nil(t, pullListing(t, outIdx), "nothing written through the link")
}

// Legacy file.path values (absolute paths under the data roots of the 2021
// servers) resolve to the owner's data file under the current data root;
// external keep_file paths and the stored value stay as they are.
func TestPullFilePathLegacy(t *testing.T) {
	owner := "0a1b2c3d-0000-4000-8000-00000000c0de"
	self := "0a1b2c3d-0000-4000-8000-00000000c0ff"
	ownerData := getPath(owner) + "/" + owner + ".data"
	for _, c := range []struct{ stored, want string }{
		{"/dpool/mgrast/shock/data/0a/1b/2c/" + owner + "/" + owner + ".data", ownerData},
		{"/boristore/shock/data/0a/1b/2c/" + owner + "/" + owner + ".data", ownerData},
		{"/boristore/x//" + owner + "/" + owner + ".data", ownerData},
		{"/dpool/mgrast/shock/data/0a/1b/2c/" + self + "/" + self + ".data", getPath(self) + "/" + self + ".data"},
		{ownerData, ownerData},
		{"", getPath(self) + "/" + self + ".data"},
		// external (keep_file): unchanged
		{"/local/files/reads.fastq", "/local/files/reads.fastq"},
		{"/local/files/" + owner + ".data", "/local/files/" + owner + ".data"},
		{"/local/abcdef/abcdef.data", "/local/abcdef/abcdef.data"},
		{"/dpool/x/" + owner + "/" + self + ".data", "/dpool/x/" + owner + "/" + self + ".data"},
	} {
		n := &Node{Id: self, File: file.File{Path: c.stored}}
		assert.Equal(t, c.want, n.FilePath(), c.stored)
		assert.Equal(t, c.stored, n.File.Path, "not changed: %s", c.stored)
	}
}

// A copy node with a legacy file.path reads the owner's data file; if that
// is missing, the owner's data is fetched from the peer. The stored path
// stays, and the reference query still finds the copy.
func TestPullLegacyCopyReadable(t *testing.T) {
	s := pullSetup(t, conf.HostModeMaster)
	owner := "a0b1c2d3-0000-4000-8000-00000000c0de"
	cp := "a0b1c2d3-0000-4000-8000-00000000c0e0"
	pullNode(t, s, owner, pullContent, "peer")
	legacy := "/dpool/mgrast/shock/data/a0/b1/c2/" + owner + "/" + owner + ".data"
	c := pullNode(t, s, cp, pullContent)
	c.File.Path = legacy
	s.nodes[cp] = copyNode(c)
	peer := pullServeZip(t, pullGoodArchive(t, owner))

	// owner's data missing locally: fetched once through the copy
	n, err := Load(cp)
	mustOK(t, err)
	r, err := n.FileReader()
	mustOK(t, err)
	b, err := io.ReadAll(r.(io.Reader))
	mustOK(t, err)
	r.(io.Closer).Close()
	assert.Equal(t, pullContent, string(b))
	assert.EqualValues(t, 1, peer.hits.Load())
	assert.Equal(t, "/node/"+owner, peer.requests()[0].URL.Path)

	// present now: read from disk
	r, err = n.FileReader()
	mustOK(t, err)
	r.(io.Closer).Close()
	assert.EqualValues(t, 1, peer.hits.Load())
	assert.Equal(t, legacy, s.path(cp), "stored file.path unchanged")
	refs, err := (&Node{Id: owner}).dataReferences("test")
	mustOK(t, err)
	if assert.Len(t, refs, 1) {
		assert.Equal(t, cp, refs[0].Id)
	}
	assert.False(t, n.keptFile())
}
