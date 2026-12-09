package node

import (
	"archive/zip"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

// Timeouts of the HTTP client of ShockImport; package variables so that
// tests can shorten them. There is no overall deadline: data files are large,
// a transfer may take hours as long as bytes keep coming.
var (
	shockImportDialTimeout   = 10 * time.Second // TCP connect
	shockImportTLSTimeout    = 10 * time.Second // TLS handshake
	shockImportHeaderTimeout = 2 * time.Minute  // request sent until response headers
	shockImportIdleTimeout   = 60 * time.Second // body: longest time without a byte
)

// Limits on what a peer can make ShockImport write; package variables so that
// tests can shorten them. With idxCap = max(shockImportIdxMinTotal,
// 4*File.Size) (a line index has 16 bytes per line): the response body has at
// most File.Size + idxCap + (File.Size+idxCap)/1024 + shockImportBodySlack
// bytes, a larger one is refused. The 1/1024 covers deflate overhead on
// incompressible data (older peers compress), the slack the sidecar (a BSON
// document, at most 16 MiB in MongoDB) and the zip headers. If the index
// files of the archive declare more than idxCap bytes in all (each entry is
// read exactly as declared) or are more than shockImportIdxMaxEntries, the
// data file is imported and all index files are skipped.
var (
	shockImportIdxMinTotal   int64 = 1 << 30
	shockImportIdxMaxEntries       = 64
	shockImportBodySlack     int64 = 16 << 20
)

// shockImportPlaced, if set (tests), is called after ShockImport put a file
// or symlink in place.
var shockImportPlaced func(path string)

// shockImportBeforeIdxPlace, if set (tests), is called before ShockImport
// puts the index file final in place.
var shockImportBeforeIdxPlace func(final string)

// exportIdxName matches the name of an index file that ShockImport extracts
// from an export archive entry idx/<name>.
var exportIdxName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// errRedirectRefused is returned by the ShockImport client for any redirect.
var errRedirectRefused = errors.New("redirect refused")

// ShockImport fetches the data file and the index files of node n (id uuid)
// from a peer Shock server through its export endpoint,
// GET <location.URL>/<uuid>?export with "Authorization: <location.AuthKey>",
// and returns the md5 of the data file.
//
// The export archive is a zip of the node directory: <uuid>.data, the
// metadata sidecar <uuid>.bson (sent only if the AuthKey is an admin's or
// the node owner's; read rights on the node suffice for the rest) and
// idx/<name>. Only <uuid>.data and
// idx/<name> with name matching exportIdxName are extracted; the sidecar and
// any other entry (older servers send more) are skipped, the local sidecar is
// never written. The whole archive is refused if any entry name is absolute,
// has a ".." element or a backslash, if an entry to extract is not a regular
// file or appears twice, or if the body exceeds the limit above. The data entry
// must have the size n.File.Size (no more is copied) and the md5
// n.File.Checksum["md5"], which is mandatory.
//
// With [Cache] host_mode=master the files become regular files in the data
// node directory; with host_mode=cache they go to the cache node directory
// (refused if it is pinned, see cache.Pin) and the data node directory gets
// symlinks to them. The response body is written to a temporary file (mode
// 0600) in the destination node directory, the entries are extracted to
// temporary names there and put in place only after the data entry has
// been verified, the data file first; an existing symlink at the data file is
// removed first, never written through. An index file that exists locally
// (in the data or the cache node directory, of any type) is never replaced:
// that entry is skipped (index files are hard-linked into place, which fails
// if the name exists); if an idx directory is a symlink or the index files
// exceed the limits above, all index files are skipped. On any error nothing new is left in place (except files in a
// cache node directory that was pinned meanwhile) and every temporary file is
// removed; temporary files of an earlier import of the node that crashed are
// removed at the start. The node is neither changed nor saved.
//
// There is no fallback to ?download. Redirects are refused, TLS certificates
// are verified, and the AuthKey is never logged.
func ShockImport(uuid string, n *Node, location *conf.LocationConfig) (err error, md5sum string) {
	const fn = "ShockImport"
	defer func() {
		if err != nil {
			err = fmt.Errorf("(%s) node %s: %w", fn, uuid, err)
		}
	}()

	if n == nil || n.Id != uuid {
		return errors.New("missing or mismatching node"), ""
	}
	if len(uuid) < 6 || !exportIdxName.MatchString(uuid) {
		return errors.New("invalid node id"), ""
	}
	if location == nil || location.URL == "" {
		return errors.New("location has no URL"), ""
	}
	want := n.File.Checksum["md5"]
	if want == "" {
		return errors.New("node has no md5, the import cannot be verified"), ""
	}
	if n.File.Size < 0 {
		return fmt.Errorf("invalid file size %d", n.File.Size), ""
	}
	idxCap := max(shockImportIdxMinTotal, 4*n.File.Size)
	bodyCap := n.File.Size + idxCap + (n.File.Size+idxCap)/1024 + shockImportBodySlack

	cacheMode := conf.HOST_MODE == conf.HostModeCache
	dataDir := uuid2Path(uuid)
	destDir := dataDir
	if cacheMode {
		if conf.PATH_CACHE == "" {
			return errors.New("host_mode is cache but no cache_path is configured"), ""
		}
		if cache.Pinned(uuid) {
			return fmt.Errorf("cache directory %s is pinned for a copy node, not importing", uuid2CachePath(uuid)), ""
		}
		destDir = uuid2CachePath(uuid)
	}
	if err = os.MkdirAll(dataDir, 0700); err != nil {
		return err, ""
	}
	if cacheMode {
		if _, serr := os.Lstat(destDir); os.IsNotExist(serr) {
			// a cache node directory created here goes again if nothing is placed
			defer func() {
				if err != nil {
					os.Remove(filepath.Join(destDir, "idx"))
					os.Remove(destDir)
				}
			}()
		}
		if err = os.MkdirAll(destDir, 0700); err != nil {
			return err, ""
		}
	}

	// leftovers of an import that crashed; the caller holds the transit slot
	// of the node, so no other import of it runs
	removeImportTemps(uuid, dataDir)
	if destDir != dataDir {
		removeImportTemps(uuid, destDir)
	}

	// the response body, on the destination filesystem
	body, err := os.CreateTemp(destDir, "."+uuid+".export-*.zip")
	if err != nil {
		return fmt.Errorf("creating the temporary file: %w", err), ""
	}
	defer func() {
		body.Close()
		os.Remove(body.Name())
	}()
	begin := time.Now()
	received, err := fetchExport(uuid, location, body, bodyCap)
	if err != nil {
		return err, ""
	}
	logger.Infof("(%s) %s: received export archive from location %s, %d bytes in %s", fn, uuid, location.ID, received, time.Since(begin).Round(time.Millisecond))

	zr, err := zip.NewReader(body, received)
	if err != nil {
		return fmt.Errorf("reading the export archive: %w", err), ""
	}
	dataEntry, idxEntries, err := planExport(zr, uuid)
	if err != nil {
		return err, ""
	}
	if dataEntry.UncompressedSize64 != uint64(n.File.Size) {
		return fmt.Errorf("data file in the archive has %d bytes, node has %d", dataEntry.UncompressedSize64, n.File.Size), ""
	}
	// index files beyond the limits: the data file is imported without them
	idxSkip := ""
	if len(idxEntries) > shockImportIdxMaxEntries {
		idxSkip = fmt.Sprintf("%d index files, at most %d allowed", len(idxEntries), shockImportIdxMaxEntries)
	}
	var idxTotal uint64
	for _, e := range idxEntries {
		if idxSkip != "" {
			break
		}
		if e.UncompressedSize64 > uint64(idxCap)-idxTotal {
			idxSkip = fmt.Sprintf("index files of more than %d bytes in all (%s declares %d bytes)", idxCap, e.Name, e.UncompressedSize64)
		}
		idxTotal += e.UncompressedSize64
	}
	if idxSkip != "" {
		logger.Infof("(%s) %s: importing the data file only, not the %d index file(s): %s", fn, uuid, len(idxEntries), idxSkip)
		idxEntries = nil
	}

	// index files: nothing local is replaced or written through
	idxDirs := []string{filepath.Join(destDir, "idx")}
	if cacheMode {
		idxDirs = append(idxDirs, filepath.Join(dataDir, "idx"))
	}
	for _, d := range idxDirs {
		if fi, lerr := os.Lstat(d); lerr == nil && fi.Mode()&os.ModeSymlink != 0 && len(idxEntries) > 0 {
			logger.Infof("(%s) %s: %s is a symlink, importing the data file only, not the %d index file(s)", fn, uuid, d, len(idxEntries))
			idxEntries = nil
		}
	}

	// extract to temporary names in destDir; removed unless renamed into place
	temps := map[string]string{} // final path -> temporary path
	defer func() {
		for _, tmp := range temps {
			os.Remove(tmp)
		}
	}()
	dataTmp, sum, err := extractEntry(dataEntry, destDir, uuid, n.File.Size, true)
	if err != nil {
		return fmt.Errorf("extracting %s: %w", dataEntry.Name, err), ""
	}
	temps[filepath.Join(destDir, uuid+".data")] = dataTmp
	if !strings.EqualFold(sum, want) {
		return fmt.Errorf("md5 of the data file in the archive is %s, node has %s", sum, want), ""
	}
	idxNames := make([]string, 0, len(idxEntries))
	for _, e := range idxEntries {
		name := strings.TrimPrefix(e.Name, "idx/")
		if p, exists := idxExists(idxDirs, name); exists {
			logger.Infof("(%s) %s: keeping %s, not importing %s", fn, uuid, p, e.Name)
			continue
		}
		tmp, _, xerr := extractEntry(e, destDir, uuid, int64(e.UncompressedSize64), false)
		if xerr != nil {
			return fmt.Errorf("extracting %s: %w", e.Name, xerr), ""
		}
		temps[filepath.Join(destDir, "idx", name)] = tmp
		idxNames = append(idxNames, name)
	}

	// verified: put in place, the data file first, the index files after
	var placed []string // created here, removed again on a later error
	defer func() {
		if err != nil {
			for i := len(placed) - 1; i >= 0; i-- {
				// a Node.Delete may have handed the cached file over to a
				// copy node and pinned the cache dir meanwhile
				if cacheMode && strings.HasPrefix(placed[i], destDir+string(filepath.Separator)) && cache.Pinned(uuid) {
					logger.Infof("(%s) %s: keeping %s, the cache directory was pinned meanwhile", fn, uuid, placed[i])
					continue
				}
				os.Remove(placed[i])
			}
		}
	}()
	place := func(p string) {
		placed = append(placed, p)
		if shockImportPlaced != nil {
			shockImportPlaced(p)
		}
	}
	final := filepath.Join(destDir, uuid+".data")
	if err = placeFile(temps[final], final); err != nil {
		return err, ""
	}
	delete(temps, final)
	place(final)
	if cacheMode {
		// symlinks in the data node directory, as handleDataFile makes them
		link := filepath.Join(dataDir, uuid+".data")
		if _, err = placeLink(final, link, true); err != nil {
			return err, ""
		}
		place(link)
	}

	if len(idxNames) > 0 {
		if err = ensureRealDir(filepath.Join(destDir, "idx")); err != nil {
			return err, ""
		}
	}
	imported := 0
	for _, name := range idxNames {
		final := filepath.Join(destDir, "idx", name)
		if shockImportBeforeIdxPlace != nil {
			shockImportBeforeIdxPlace(final)
		}
		// a hard link, not a rename: never replaces what is at final
		if lerr := os.Link(temps[final], final); os.IsExist(lerr) {
			// appeared meanwhile: not replaced, the temporary file goes
			logger.Infof("(%s) %s: keeping %s, not importing idx/%s", fn, uuid, final, name)
			continue
		} else if lerr != nil {
			err = lerr
			return err, ""
		}
		os.Remove(temps[final])
		delete(temps, final)
		place(final)
		imported++
	}
	if cacheMode {
		if len(idxNames) > 0 {
			if err = ensureRealDir(filepath.Join(dataDir, "idx")); err != nil {
				return err, ""
			}
		}
		for _, name := range idxNames {
			target := filepath.Join(destDir, "idx", name)
			if _, ok := temps[target]; ok {
				continue // not placed above
			}
			link := filepath.Join(dataDir, "idx", name)
			created, lerr := placeLink(target, link, false)
			if lerr != nil {
				err = lerr
				return err, ""
			}
			if created {
				place(link)
			}
		}
	}

	logger.Infof("(%s) %s: imported data file (%d bytes) and %d index file(s) from location %s into %s", fn, uuid, n.File.Size, imported, location.ID, destDir)
	return nil, sum
}

// fetchExport writes the export archive of node uuid from location to dst
// and returns its size; an archive of more than limit bytes is refused. See
// ShockImport for the client settings.
func fetchExport(uuid string, location *conf.LocationConfig, dst *os.File, limit int64) (int64, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   shockImportDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   shockImportTLSTimeout,
		ResponseHeaderTimeout: shockImportHeaderTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1,
		IdleConnTimeout:       30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errRedirectRefused
		},
	}

	u := strings.TrimRight(location.URL, "/") + "/" + url.PathEscape(uuid) + "?export"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, fmt.Errorf("location %s: invalid URL: %w", location.ID, err)
	}
	if location.AuthKey != "" {
		req.Header.Set("Authorization", location.AuthKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("location %s: %w", location.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("location %s: GET %s answered %s", location.ID, u, resp.Status)
	}
	if resp.ContentLength > limit {
		return 0, fmt.Errorf("location %s: export archive of %d bytes refused, the limit is %d bytes", location.ID, resp.ContentLength, limit)
	}

	var idle atomic.Bool
	watchdog := time.AfterFunc(shockImportIdleTimeout, func() {
		idle.Store(true)
		cancel()
	})
	defer watchdog.Stop()
	nbytes, err := io.Copy(dst, io.LimitReader(&idleReader{r: resp.Body, timer: watchdog, d: shockImportIdleTimeout}, limit+1))
	if err == nil && nbytes > limit {
		return 0, fmt.Errorf("location %s: export archive of more than %d bytes refused, transfer cancelled", location.ID, limit)
	}
	if err != nil {
		if idle.Load() {
			return 0, fmt.Errorf("location %s: no data for %s after %d bytes, transfer cancelled", location.ID, shockImportIdleTimeout, nbytes)
		}
		return 0, fmt.Errorf("location %s: reading the export archive after %d bytes: %w", location.ID, nbytes, err)
	}
	return nbytes, nil
}

// idleReader restarts timer (to d) whenever bytes arrive.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.d)
	}
	return n, err
}

// planExport checks the entry names of an export archive of node uuid and
// returns the entries to extract: the data file and the index files.
func planExport(zr *zip.Reader, uuid string) (data *zip.File, idx []*zip.File, err error) {
	seen := map[string]bool{}
	for _, f := range zr.File {
		name := f.Name
		if strings.Contains(name, "\\") {
			return nil, nil, fmt.Errorf("export archive refused: entry %q contains a backslash", name)
		}
		if strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
			return nil, nil, fmt.Errorf("export archive refused: entry %q is an absolute path", name)
		}
		for _, elem := range strings.Split(name, "/") {
			if elem == ".." {
				return nil, nil, fmt.Errorf("export archive refused: entry %q contains \"..\"", name)
			}
		}
		isData := name == uuid+".data"
		isIdx := false
		if rest, ok := strings.CutPrefix(name, "idx/"); ok {
			isIdx = rest != "." && exportIdxName.MatchString(rest)
		}
		if !isData && !isIdx {
			// the sidecar <uuid>.bson, directory entries, anything else
			logger.Debug(2, "(ShockImport) %s: skipping archive entry %q", uuid, name)
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("export archive refused: entry %q is not a regular file (%s)", name, f.Mode().Type())
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("export archive refused: entry %q appears more than once", name)
		}
		seen[name] = true
		if isData {
			data = f
		} else {
			idx = append(idx, f)
		}
	}
	if data == nil {
		return nil, nil, fmt.Errorf("export archive has no entry %s.data", uuid)
	}
	return data, idx, nil
}

// extractEntry copies archive entry f to a new temporary file (mode 0600) in
// dir and returns its path; with size >= 0 the entry must have exactly size
// bytes (no more are read), with withMD5 the md5 of the content is returned.
// The temporary file is removed on error.
func extractEntry(f *zip.File, dir string, uuid string, size int64, withMD5 bool) (tmpPath string, sum string, err error) {
	rc, err := f.Open()
	if err != nil {
		return "", "", err
	}
	defer rc.Close()
	// not named *.data: cache.HoldsData and cache.Initialize look for those
	tmp, err := os.CreateTemp(dir, "."+uuid+".import-*.tmp")
	if err != nil {
		return "", "", err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := md5.New()
	var w io.Writer = tmp
	if withMD5 {
		w = io.MultiWriter(tmp, h)
	}
	if size >= 0 {
		var copied int64
		if copied, err = io.CopyN(w, rc, size); err != nil {
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("entry has %d bytes, expected %d", copied, size)
			}
			return "", "", err
		}
		// nothing may follow; reading to the end also checks the CRC-32
		var extra int64
		if extra, err = io.CopyN(io.Discard, rc, 1); extra > 0 {
			return "", "", fmt.Errorf("entry has more than %d bytes", size)
		}
		if !errors.Is(err, io.EOF) {
			return "", "", err
		}
		err = nil
	} else if _, err = io.Copy(w, rc); err != nil {
		return "", "", err
	}
	if err = tmp.Sync(); err != nil {
		return "", "", err
	}
	if err = tmp.Close(); err != nil {
		return "", "", err
	}
	if withMD5 {
		sum = fmt.Sprintf("%x", h.Sum(nil))
	}
	return tmp.Name(), sum, nil
}

// removeImportTemps removes the temporary files of ShockImport of uuid in dir
// (.<uuid>.export-*.zip, .<uuid>.import-*.tmp) that an import that crashed
// left; only regular files.
func removeImportTemps(uuid string, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		stale := false
		for _, pattern := range []string{"." + uuid + ".export-*.zip", "." + uuid + ".import-*.tmp"} {
			if ok, _ := filepath.Match(pattern, name); ok {
				stale = true
			}
		}
		if !stale || !entry.Type().IsRegular() {
			continue
		}
		p := filepath.Join(dir, name)
		if rerr := os.Remove(p); rerr != nil {
			logger.Errorf("(ShockImport) cannot remove stale temporary file %s: %s", p, rerr.Error())
			continue
		}
		logger.Infof("(ShockImport) removed stale temporary file %s", p)
	}
}

// idxExists returns the first path dir/name of dirs where something exists.
func idxExists(dirs []string, name string) (string, bool) {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if _, err := os.Lstat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// ensureRealDir makes d a directory if nothing is there; a symlink there is
// an error (it is neither followed nor replaced).
func ensureRealDir(d string) error {
	fi, err := os.Lstat(d)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink", d)
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%s exists and is not a directory", d)
	case !os.IsNotExist(err):
		return err
	}
	return os.Mkdir(d, 0700)
}

// placeFile renames tmp to final; a symlink at final is removed first, a
// directory or other non-regular file there is an error.
func placeFile(tmp string, final string) error {
	if fi, err := os.Lstat(final); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if err = os.Remove(final); err != nil {
				return err
			}
		} else if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s exists and is not a regular file", final)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(tmp, final)
}

// placeLink makes link a symlink to target. If required, an existing symlink
// is replaced and anything else at link is an error; otherwise anything at
// link is kept and created is false (an index file in the data node
// directory).
func placeLink(target string, link string, required bool) (created bool, err error) {
	if fi, lerr := os.Lstat(link); lerr == nil {
		if !required {
			logger.Infof("(ShockImport) keeping %s, it exists", link)
			return false, nil
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return false, fmt.Errorf("cannot link %s to %s: it exists and is not a symlink", link, target)
		}
		if err = os.Remove(link); err != nil {
			return false, err
		}
	} else if !os.IsNotExist(lerr) {
		return false, lerr
	}
	if err = os.Symlink(target, link); err != nil {
		return false, fmt.Errorf("cannot link %s to %s: %w", link, target, err)
	}
	return true, nil
}
