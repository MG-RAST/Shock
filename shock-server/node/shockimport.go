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
// metadata sidecar <uuid>.bson and idx/<name>. Only <uuid>.data and
// idx/<name> with name matching exportIdxName are extracted; the sidecar and
// any other entry (older servers send more) are skipped, the local sidecar is
// never written. The whole archive is refused if any entry name is absolute,
// has a ".." element or a backslash, or if an entry to extract is not a
// regular file or appears twice. The data entry must have the size
// n.File.Size (no more is copied) and the md5 n.File.Checksum["md5"], which
// is mandatory.
//
// With [Cache] host_mode=master the files become regular files in the data
// node directory; with host_mode=cache they go to the cache node directory
// (refused if it is pinned, see cache.Pin) and the data node directory gets
// symlinks to them. The response body is written to a temporary file (mode
// 0600) in the destination node directory, the entries are extracted to
// temporary names there and renamed into place only after the data entry has
// been verified; an existing symlink at a destination is removed first, never
// written through. On any error nothing new is left in place and every
// temporary file is removed. The node is neither changed nor saved.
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
	received, err := fetchExport(uuid, location, body)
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
		tmp, _, xerr := extractEntry(e, destDir, uuid, -1, false)
		if xerr != nil {
			return fmt.Errorf("extracting %s: %w", e.Name, xerr), ""
		}
		temps[filepath.Join(destDir, "idx", name)] = tmp
		idxNames = append(idxNames, name)
	}

	// verified: rename into place, the index files first, the data file last
	var placed []string // created here, removed again on a later error
	defer func() {
		if err != nil {
			for i := len(placed) - 1; i >= 0; i-- {
				os.Remove(placed[i])
			}
		}
	}()
	if len(idxNames) > 0 {
		if err = ensureRealDir(filepath.Join(destDir, "idx")); err != nil {
			return err, ""
		}
	}
	order := make([]string, 0, len(idxNames)+1)
	for _, name := range idxNames {
		order = append(order, filepath.Join(destDir, "idx", name))
	}
	order = append(order, filepath.Join(destDir, uuid+".data"))
	for _, final := range order {
		if err = placeFile(temps[final], final); err != nil {
			return err, ""
		}
		delete(temps, final)
		placed = append(placed, final)
	}

	if cacheMode {
		// symlinks in the data node directory, as handleDataFile makes them
		if len(idxNames) > 0 {
			if err = ensureRealDir(filepath.Join(dataDir, "idx")); err != nil {
				return err, ""
			}
		}
		for _, name := range idxNames {
			link := filepath.Join(dataDir, "idx", name)
			created, lerr := placeLink(filepath.Join(destDir, "idx", name), link, false)
			if lerr != nil {
				err = lerr
				return err, ""
			}
			if created {
				placed = append(placed, link)
			}
		}
		link := filepath.Join(dataDir, uuid+".data")
		if _, err = placeLink(filepath.Join(destDir, uuid+".data"), link, true); err != nil {
			return err, ""
		}
		placed = append(placed, link)
	}

	logger.Infof("(%s) %s: imported data file (%d bytes) and %d index file(s) from location %s into %s", fn, uuid, n.File.Size, len(idxNames), location.ID, destDir)
	return nil, sum
}

// fetchExport writes the export archive of node uuid from location to dst
// and returns its size. See ShockImport for the client settings.
func fetchExport(uuid string, location *conf.LocationConfig, dst *os.File) (int64, error) {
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

	var idle atomic.Bool
	watchdog := time.AfterFunc(shockImportIdleTimeout, func() {
		idle.Store(true)
		cancel()
	})
	defer watchdog.Stop()
	nbytes, err := io.Copy(dst, &idleReader{r: resp.Body, timer: watchdog, d: shockImportIdleTimeout})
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

// ensureRealDir makes d a real directory: a symlink there is removed (never
// followed) and replaced by a new directory.
func ensureRealDir(d string) error {
	fi, err := os.Lstat(d)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		if err = os.Remove(d); err != nil {
			return err
		}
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

// placeLink makes link a symlink to target; an existing symlink is replaced.
// Anything else at link is an error if required, otherwise it is kept and
// created is false (a regular index file in the data node directory).
func placeLink(target string, link string, required bool) (created bool, err error) {
	if fi, lerr := os.Lstat(link); lerr == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			if required {
				return false, fmt.Errorf("cannot link %s to %s: it exists and is not a symlink", link, target)
			}
			logger.Infof("(ShockImport) keeping %s, it is not a symlink", link)
			return false, nil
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
