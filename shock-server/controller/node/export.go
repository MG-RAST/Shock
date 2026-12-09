package node

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// errExportSkip is returned (wrapped) by openExportFile for a file that is
// not exported: not a regular file, or a symlink that leaves the node.
var errExportSkip = errors.New("not exported")

// exportNode answers GET /node/{id}?export, the server-to-server exchange
// path: the node's own directory as a zip with the entries <id>.data,
// <id>.bson (if present) and idx/<name> for the regular files directly in
// idx/. Admin only. u is the authenticated user ("public" for anonymous).
func exportNode(w http.ResponseWriter, r *http.Request, u *user.User, id string) {
	if u.Uuid == "public" {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		return
	}
	if !u.Admin {
		logger.Error("err@node_Read: (export) id=" + id + ": " + e.UnAuth)
		responder.RespondWithError(w, r, http.StatusForbidden, e.UnAuth)
		return
	}

	n, err := node.Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			logger.Error("err@node_Read: (export) (node.Load) id=" + id + ": " + e.NodeNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
			return
		}
		err_msg := "err@node_Read: (export) (node.Load) id=" + id + ": " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		return
	}

	bad := ""
	if n.File.Virtual {
		bad = "virtual nodes cannot be exported"
	} else if !n.HasFile() {
		bad = e.NodeNoFile
	} else if !n.OwnsDataFile() {
		bad = "the data file of this node is not its own (copy or subset node, or a file kept in place); export the node that owns the data file"
	}
	if bad != "" {
		logger.Error("err@node_Read: (export) id=" + id + ": " + bad)
		responder.RespondWithError(w, r, http.StatusBadRequest, bad)
		return
	}
	// as ?download
	if n.HasFileLock() {
		logger.Error("err@node_Read: (export) id=" + id + ": " + e.NodeFileLock)
		responder.RespondWithError(w, r, http.StatusLocked, e.NodeFileLock)
		return
	}

	nodeDir := n.Path()
	roots := []string{nodeDir}
	if conf.PATH_CACHE != "" {
		// cache mode: the files are in the cache dir, symlinks in the data dir
		roots = append(roots, filepath.Join(conf.PATH_CACHE, id[0:2], id[2:4], id[4:6], id))
	}

	// open the data file before any header is written
	data, err := openExportDataFile(filepath.Join(nodeDir, id+".data"), roots)
	if err != nil {
		status, err_msg := http.StatusInternalServerError, "err@node_Read: (export) id="+id+": "+err.Error()
		if os.IsNotExist(err) {
			status, err_msg = http.StatusNotFound, "the data file of node "+id+" is not present on this server (it may exist only in a remote location)"
		} else if errors.Is(err, errExportSkip) {
			status = http.StatusBadRequest
		}
		logger.Error("err@node_Read: (export) id=" + id + ": " + err.Error())
		responder.RespondWithError(w, r, status, err_msg)
		return
	}
	defer data.Close()

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s.zip", id))
	logf := func(msg string) { logger.Error("err@node_Read: (export) id=" + id + ": " + msg) }
	if err = writeExportZip(w, id, data, nodeDir, roots, logf); err != nil {
		// the zip is left without its directory: the consumer sees a broken archive
		logf(err.Error())
	}
}

// writeExportZip streams the export zip of node id to w: the opened data
// file, then <id>.bson and the files directly in idx/ of nodeDir as far as
// openExportFile(roots) allows them; skipped files are reported through logf.
// The zip is closed only if every entry was written completely; after an
// error w holds a truncated archive.
func writeExportZip(w io.Writer, id string, data *os.File, nodeDir string, roots []string, logf func(string)) error {
	zw := zip.NewWriter(w)
	if err := addExportEntry(zw, id+".data", data); err != nil {
		return err
	}

	names := []string{id + ".bson"}
	idxDir := filepath.Join(nodeDir, "idx")
	if fi, err := os.Lstat(idxDir); err == nil && fi.IsDir() {
		entries, err := os.ReadDir(idxDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			names = append(names, "idx/"+entry.Name())
		}
	} else if err == nil {
		logf("skipping idx: not a directory")
	}

	for _, name := range names {
		f, err := openExportFile(filepath.Join(nodeDir, filepath.FromSlash(name)), roots)
		if err != nil {
			if !os.IsNotExist(err) || strings.HasPrefix(name, "idx/") {
				logf("skipping " + name + ": " + err.Error())
			}
			continue
		}
		err = addExportEntry(zw, name, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return zw.Close()
}

// addExportEntry copies f into zw as the stored (not compressed) entry name.
func addExportEntry(zw *zip.Writer, name string, f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	ew, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}
	written, err := io.Copy(ew, f)
	if err != nil {
		return fmt.Errorf("writing %s after %d bytes: %w", name, written, err)
	}
	if written != fi.Size() {
		return fmt.Errorf("writing %s: file changed during the export (%d of %d bytes)", name, written, fi.Size())
	}
	return nil
}

// openExportFile opens p for an export if it is a regular file, or a symlink
// that resolves to a regular file below one of roots (the node's data dir
// and cache dir). Anything else gives an error wrapping errExportSkip; a
// missing file or dangling link gives an os.IsNotExist error.
func openExportFile(p string, roots []string) (*os.File, error) {
	return openExport(p, roots, false)
}

// openExportDataFile is openExportFile for the data file of a node; it also
// accepts a symlink that resolves to a regular file
// PATH_CACHE/aa/bb/cc/<uuid>/<uuid>.data of any node: in cache mode, after
// Node.Delete handed a cached data file over, the new owner's data file links
// into the deleted node's pinned cache dir.
func openExportDataFile(p string, roots []string) (*os.File, error) {
	return openExport(p, roots, true)
}

func openExport(p string, roots []string, cacheData bool) (*os.File, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if p, err = filepath.EvalSymlinks(p); err != nil {
			return nil, err
		}
		inside := false
		for _, root := range roots {
			if rr, rerr := filepath.EvalSymlinks(root); rerr == nil && strings.HasPrefix(p, rr+string(filepath.Separator)) {
				inside = true
			}
		}
		if !inside && cacheData && isCacheDataFile(p) {
			inside = true
		}
		if !inside {
			return nil, fmt.Errorf("%w: symlink to %s outside the node's directories", errExportSkip, p)
		}
		if fi, err = os.Lstat(p); err != nil {
			return nil, err
		}
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", errExportSkip)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	// the file opened is the one checked
	if st, serr := f.Stat(); serr != nil || !os.SameFile(fi, st) {
		f.Close()
		return nil, fmt.Errorf("%w: file replaced while opening", errExportSkip)
	}
	return f, nil
}

// isCacheDataFile reports whether p (symlinks resolved) is
// PATH_CACHE/aa/bb/cc/<uuid>/<uuid>.data for some <uuid>.
func isCacheDataFile(p string) bool {
	if conf.PATH_CACHE == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(conf.PATH_CACHE)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 5 {
		return false
	}
	u := parts[3]
	return len(u) >= 6 && parts[0] == u[0:2] && parts[1] == u[2:4] && parts[2] == u[4:6] && parts[4] == u+".data"
}
