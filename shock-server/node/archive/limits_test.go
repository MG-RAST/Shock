package archive_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
)

// limSetLimits sets the unpack limits for one test and restores them after it.
func limSetLimits(t *testing.T, entries, bytes int) {
	t.Helper()
	oldEntries, oldBytes := conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES
	conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES = entries, bytes
	t.Cleanup(func() { conf.MAX_UNPACK_ENTRIES, conf.MAX_UNPACK_BYTES = oldEntries, oldBytes })
}

// limWrittenBytes sums the sizes of the regular files below dir.
func limWrittenBytes(t *testing.T, dir string) (total int64) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, ierr := d.Info(); ierr == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
}

// limEntries has 4 entries (one a directory) with 10 bytes of file content.
var limEntries = []testEntry{
	{name: "d/", dir: true},
	{name: "d/a.txt", content: "aaaa"},
	{name: "b.txt", content: "bbb"},
	{name: "c.txt", content: "ccc"},
}

// TestFilesFromArchiveEntryLimit checks that an archive with more entries than
// max_unpack_entries (directories count too) is refused and that one with
// exactly the limit unpacks.
func TestFilesFromArchiveEntryLimit(t *testing.T) {
	before := tempEntries(t)
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		path := buildArchive(t, format, limEntries)

		limSetLimits(t, 3, 0)
		files, unpackDir, err := archive.FilesFromArchive(format, path)
		if err == nil || !strings.Contains(err.Error(), "more than 3 entries (limit max_unpack_entries)") {
			t.Errorf("%s: want entry limit error, got %v", format, err)
		}
		if files != nil {
			t.Errorf("%s: files returned with the error: %v", format, files)
		}
		if unpackDir == "" {
			t.Errorf("%s: no unpack dir returned for the caller to remove", format)
		}
		if format == "zip" {
			// the zip entry count is checked before anything is extracted
			if n := limWrittenBytes(t, unpackDir); n != 0 {
				t.Errorf("zip: %d bytes extracted before the entry limit error", n)
			}
		}
		os.RemoveAll(unpackDir)

		limSetLimits(t, 4, 0)
		files, unpackDir, err = archive.FilesFromArchive(format, path)
		if err != nil || len(files) != 3 {
			t.Errorf("%s: at the entry limit: want 3 files, got %d, %v", format, len(files), err)
		}
		os.RemoveAll(unpackDir)
	}
	if left := tempEntries(t); len(left) != len(before) {
		t.Errorf("left in temp: %v, before: %v", left, before)
	}
}

// TestFilesFromArchiveByteLimit checks that an unpack stops once the bytes
// written pass max_unpack_bytes, writing at most one byte more than the
// limit, and that an archive of exactly the limit unpacks.
func TestFilesFromArchiveByteLimit(t *testing.T) {
	before := tempEntries(t)
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		path := buildArchive(t, format, limEntries)

		limSetLimits(t, 0, 9)
		_, unpackDir, err := archive.FilesFromArchive(format, path)
		if err == nil || !strings.Contains(err.Error(), "more than 9 bytes (limit max_unpack_bytes)") {
			t.Errorf("%s: want byte limit error, got %v", format, err)
		}
		if n := limWrittenBytes(t, unpackDir); n > 10 {
			t.Errorf("%s: %d bytes written, want at most 10", format, n)
		}
		os.RemoveAll(unpackDir)

		limSetLimits(t, 0, 10)
		files, unpackDir, err := archive.FilesFromArchive(format, path)
		if err != nil || len(files) != 3 {
			t.Errorf("%s: at the byte limit: want 3 files, got %d, %v", format, len(files), err)
		}
		os.RemoveAll(unpackDir)
	}
	if left := tempEntries(t); len(left) != len(before) {
		t.Errorf("left in temp: %v, before: %v", left, before)
	}
}
