package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// localImportOpenHook, if set, runs in openLocalImportAt after the path
// check and before the open. Tests only; nil in production.
var localImportOpenHook func(resolved string)

// localImportMoveHook, if set, runs in moveLocalImport after the check that
// the name still is the opened file and before the rename. Tests only; nil in
// production.
var localImportMoveHook func()

// errNotRegular is returned for a path import that is not a regular file.
var errNotRegular = errors.New("path upload requires a regular file")

// uuidDataName matches the name of a data file in the data dir, <uuid>.data.
var uuidDataName = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.data$`)

// localImport is a file below one of the local_paths directories, opened by
// openLocalImportAt.
type localImport struct {
	f        *os.File
	root     *os.Root // the local_paths directory that contains the file
	rel      string   // resolved path of the file relative to root
	resolved string   // symlink-resolved absolute path of the file
}

func (li *localImport) Close() {
	li.f.Close()
	li.root.Close()
}

// openLocalImportAt checks path with checkLocalPath against the comma
// separated local_paths list allowed (symlinks are resolved there, so
// absolute symlinks and aliased paths inside a configured directory keep
// working), picks the configured directory that contains the resolved path
// (the innermost one if entries nest) and opens the resolved path below it
// through os.OpenRoot and Root.OpenFile. os.Root walks the path with openat
// and refuses symlinks leading out of the directory, so a path component
// replaced after the check cannot redirect the open outside of it. The open
// uses O_NONBLOCK, so a FIFO does not block, and only a regular file is
// accepted. The caller closes the result.
func openLocalImportAt(path string, allowed string) (li *localImport, err error) {
	resolved, err := checkLocalPath(path, allowed)
	if err != nil {
		return nil, err
	}
	rootPath := ""
	for _, r := range resolvedRoots(localRoots(allowed)) {
		if insideAny(resolved, []string{r}) && len(r) > len(rootPath) {
			rootPath = r
		}
	}
	if rootPath == "" {
		return nil, errNotLocalPath
	}
	rel, err := filepath.Rel(rootPath, resolved)
	if err != nil {
		return nil, err
	}
	if localImportOpenHook != nil {
		localImportOpenHook(resolved)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		root.Close()
		return nil, fmt.Errorf("%w: %s", errNotLocalPath, err.Error())
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		f.Close()
		root.Close()
		return nil, err
	}
	return &localImport{f: f, root: root, rel: rel, resolved: resolved}, nil
}

// openLocalImport opens path like openLocalImportAt and returns only the file.
func openLocalImport(path string, allowed string) (*os.File, error) {
	li, err := openLocalImportAt(path, allowed)
	if err != nil {
		return nil, err
	}
	li.root.Close()
	return li.f, nil
}

// keptFile reports whether the file.path of node names a file kept in place
// by a keep_file path import: a path that does not name a data file in the
// data dir layout (see dataOwner). Copy, subset and hand-over nodes point at
// such a data file and are read through FilePath as before.
func (node *Node) keptFile() bool {
	_, external := dataOwner(node)
	return external
}

// KeptFile reports whether the node's file is kept in place by a keep_file
// import (see keptFile). Such a file is only read through OpenLocalData,
// never by its path.
func (node *Node) KeptFile() bool {
	return node.keptFile()
}

// ErrKeptFileBam is returned for a bam index or samtools request on a kept
// file: samtools reads the index next to the file, in the file's directory.
var ErrKeptFileBam = errors.New("bam indices and samtools are not supported for a file kept in place with keep_file, import it with copy_file or move_file instead")

// StatLocalData returns the FileInfo of the data file of the node: of a kept
// file as opened through local_paths, of any other file of FilePath.
func (node *Node) StatLocalData() (os.FileInfo, error) {
	if !node.keptFile() {
		return os.Stat(node.FilePath())
	}
	f, err := node.OpenLocalData()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// checkKeepFile refuses to keep a file in place whose resolved path would be
// read as a data file in the data dir layout: one named <uuid>.data, or any
// path that dataOwner does not classify as external.
func (node *Node) checkKeepFile(requested string, resolved string) error {
	probe := &Node{Id: node.Id}
	probe.File.Path = resolved
	if uuidDataName.MatchString(filepath.Base(requested)) || uuidDataName.MatchString(filepath.Base(resolved)) || !probe.keptFile() {
		return errors.New("keep_file refused for a file named like a Shock data file (<uuid>.data), use copy_file instead")
	}
	return nil
}
