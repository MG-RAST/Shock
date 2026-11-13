package archive_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shock-archive-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	conf.PATH_DATA = dir
	if err = os.Mkdir(filepath.Join(dir, "temp"), 0700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// testEntry is one archive member; link is the target of a symlink entry.
type testEntry struct {
	name    string
	dir     bool
	link    string
	content string
}

func writeTestTar(t *testing.T, w io.Writer, entries []testEntry) {
	t.Helper()
	tw := tar.NewWriter(w)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0644, Typeflag: tar.TypeReg, Size: int64(len(e.content))}
		if e.dir {
			hdr = &tar.Header{Name: e.name, Mode: 0755, Typeflag: tar.TypeDir}
		} else if e.link != "" {
			hdr = &tar.Header{Name: e.name, Mode: 0777, Typeflag: tar.TypeSymlink, Linkname: e.link}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

// buildArchive writes entries as a tar, tar.gz or zip file into a new
// directory and returns its path.
func buildArchive(t *testing.T, format string, entries []testEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test."+format)
	var buf bytes.Buffer
	switch format {
	case "tar":
		writeTestTar(t, &buf, entries)
	case "tar.gz":
		gw := gzip.NewWriter(&buf)
		writeTestTar(t, gw, entries)
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	case "zip":
		zw := zip.NewWriter(&buf)
		for _, e := range entries {
			fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
			content := e.content
			if e.dir {
				fh.SetMode(os.ModeDir | 0755)
			} else if e.link != "" {
				fh.SetMode(os.ModeSymlink | 0777)
				content = e.link
			}
			w, err := zw.CreateHeader(fh)
			if err != nil {
				t.Fatal(err)
			}
			if !e.dir {
				w.Write([]byte(content))
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown format %s", format)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// tempEntries lists what is left in PATH_DATA/temp.
func tempEntries(t *testing.T) []string {
	t.Helper()
	des, err := os.ReadDir(filepath.Join(conf.PATH_DATA, "temp"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

// TestFilesFromArchiveRejectsEscapingNames checks that an archive with an
// entry name that is absolute or leaves the unpack directory is rejected as
// a whole and nothing is written outside the unpack directory.
func TestFilesFromArchiveRejectsEscapingNames(t *testing.T) {
	badNames := []string{"../escape", "/abs/escape", "a/../../escape", "../.escape", "a/../../../../escape"}
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		for _, bad := range badNames {
			t.Run(format+" "+bad, func(t *testing.T) {
				entries := []testEntry{
					{name: "a/", dir: true},
					{name: "good.txt", content: "good"},
					{name: bad, content: "evil"},
				}
				archivePath := buildArchive(t, format, entries)

				fileList, unpackDir, err := archive.FilesFromArchive(format, archivePath)
				if unpackDir != "" {
					defer os.RemoveAll(unpackDir)
				}
				if err == nil {
					t.Fatalf("expected error for entry %q, got %d files", bad, len(fileList))
				}
				if !strings.Contains(err.Error(), "invalid archive entry name") {
					t.Errorf("unexpected error: %v", err)
				}
				if fileList != nil {
					t.Errorf("expected no files, got %v", fileList)
				}
				// nothing named escape anywhere outside the unpack directory
				filepath.WalkDir(conf.PATH_DATA, func(p string, d os.DirEntry, werr error) error {
					if werr != nil {
						return werr
					}
					if d.IsDir() && p == unpackDir {
						return filepath.SkipDir
					}
					if strings.Contains(d.Name(), "escape") {
						t.Errorf("file written outside unpack dir: %s", p)
					}
					return nil
				})
				if _, serr := os.Lstat("/abs/escape"); serr == nil {
					t.Errorf("/abs/escape was created")
				}
				// nor in any directory above the unpack directory
				for d := filepath.Dir(unpackDir); ; d = filepath.Dir(d) {
					for _, n := range []string{"escape", ".escape"} {
						if _, serr := os.Lstat(filepath.Join(d, n)); serr == nil {
							t.Errorf("file written outside unpack dir: %s", filepath.Join(d, n))
						}
					}
					if d == filepath.Dir(d) {
						break
					}
				}
				if format == "zip" {
					// zip archives are checked before anything is extracted
					if _, serr := os.Stat(filepath.Join(unpackDir, "good.txt")); serr == nil {
						t.Errorf("good.txt extracted from a rejected zip")
					}
				}
			})
		}
	}
}

// TestFilesFromArchiveLinksIgnored checks that link entries never create a
// link, so a later entry cannot be written through one.
func TestFilesFromArchiveLinksIgnored(t *testing.T) {
	outside := t.TempDir()
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			entries := []testEntry{
				{name: "link", link: outside},
				{name: "link/escape", content: "evil"},
			}
			archivePath := buildArchive(t, format, entries)
			_, unpackDir, err := archive.FilesFromArchive(format, archivePath)
			if unpackDir != "" {
				defer os.RemoveAll(unpackDir)
			}
			if err == nil {
				t.Fatal("expected an error writing through a link entry")
			}
			if _, serr := os.Lstat(filepath.Join(outside, "escape")); serr == nil {
				t.Errorf("file written through link entry")
			}
			if fi, serr := os.Lstat(filepath.Join(unpackDir, "link")); serr == nil && fi.Mode()&os.ModeSymlink != 0 {
				t.Errorf("link entry was extracted as a symlink")
			}
		})
	}
}

// TestFilesFromArchiveSubdirs checks that archives with nested directories
// unpack into a fresh 0700 directory under PATH_DATA/temp.
func TestFilesFromArchiveSubdirs(t *testing.T) {
	entries := []testEntry{
		{name: "./", dir: true},
		{name: "./top/", dir: true},
		{name: "./top/sub/", dir: true},
		{name: "./top/sub/f.txt", content: "nested"},
		{name: "./top/a/../g.txt", content: "dotdot inside"},
		{name: "top/.hidden", content: "skipped"},
		{name: "h.txt", content: "flat"},
	}
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			before := tempEntries(t)
			archivePath := buildArchive(t, format, entries)
			fileList, unpackDir, err := archive.FilesFromArchive(format, archivePath)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Dir(unpackDir) != filepath.Join(conf.PATH_DATA, "temp") {
				t.Errorf("unpack dir %s not under PATH_DATA/temp", unpackDir)
			}
			if fi, serr := os.Stat(unpackDir); serr != nil || fi.Mode().Perm() != 0700 {
				t.Errorf("unpack dir: %v %v", fi, serr)
			}
			got := map[string]string{}
			for _, f := range fileList {
				rel, rerr := filepath.Rel(unpackDir, f.Path)
				if rerr != nil || strings.HasPrefix(rel, "..") {
					t.Errorf("file %s outside unpack dir", f.Path)
				}
				b, rerr := os.ReadFile(f.Path)
				if rerr != nil {
					t.Fatal(rerr)
				}
				got[f.Name+"="+filepath.ToSlash(rel)] = string(b)
			}
			want := map[string]string{
				"f.txt=top/sub/f.txt": "nested",
				"g.txt=top/g.txt":     "dotdot inside",
				"h.txt=h.txt":         "flat",
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("got %v, want %v", got, want)
			}
			os.RemoveAll(unpackDir)
			if after := tempEntries(t); len(after) != len(before) {
				t.Errorf("temp dir not cleaned: before %v after %v", before, after)
			}
		})
	}
}
