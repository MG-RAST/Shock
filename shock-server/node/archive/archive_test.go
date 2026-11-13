package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

type entry struct {
	name string
	dir  bool
	body string
}

func buildTar(t *testing.T, entries []entry, gz bool) []byte {
	var buf bytes.Buffer
	var tw *tar.Writer
	var gw *gzip.Writer
	if gz {
		gw = gzip.NewWriter(&buf)
		tw = tar.NewWriter(gw)
	} else {
		tw = tar.NewWriter(&buf)
	}
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0644, Typeflag: tar.TypeReg, Size: int64(len(e.body))}
		if e.dir {
			hdr = &tar.Header{Name: e.name, Mode: 0755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !e.dir {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gz {
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func buildZip(t *testing.T, entries []entry) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		name := e.name
		if e.dir && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		if !e.dir {
			if _, err := w.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func build(t *testing.T, format string, entries []entry) []byte {
	switch format {
	case "tar":
		return buildTar(t, entries, false)
	case "tar.gz":
		return buildTar(t, entries, true)
	case "zip":
		return buildZip(t, entries)
	}
	t.Fatalf("unknown format %s", format)
	return nil
}

// setup creates <root>/data/temp as conf.PATH_DATA/temp and writes the archive to <root>/archive.
func setup(t *testing.T, data []byte) (root string, archivePath string) {
	root, err := ioutil.TempDir("", "archive_test")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, "data", "temp"), 0700); err != nil {
		t.Fatal(err)
	}
	conf.PATH_DATA = filepath.Join(root, "data")
	archivePath = filepath.Join(root, "archive")
	if err = ioutil.WriteFile(archivePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	return
}

// listTree returns all paths below root, relative to root.
func listTree(t *testing.T, root string) []string {
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel != "." {
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestEntryPath(t *testing.T) {
	dir := "/data/temp/123"
	ok := map[string]string{
		"a":         "/data/temp/123/a",
		"a/b/c.txt": "/data/temp/123/a/b/c.txt",
		"./a":       "/data/temp/123/a",
		"a/../b":    "/data/temp/123/b",
		".":         "/data/temp/123",
		"./":        "/data/temp/123",
		"..foo":     "/data/temp/123/..foo",
		"a/..b/c":   "/data/temp/123/a/..b/c",
		"dir/":      "/data/temp/123/dir",
		`..\escape`: `/data/temp/123/..\escape`, // backslash is not a separator on this OS
		// a leading "/" stays inside the unpack dir, as before the hotfix
		"/abs/x": "/data/temp/123/abs/x",
		"//a":    "/data/temp/123/a",
		"/":      "/data/temp/123",
		"":       "/data/temp/123",
	}
	for name, want := range ok {
		got, err := entryPath(dir, name)
		if err != nil || got != want {
			t.Errorf("entryPath(%q) = %q, %v; want %q, nil", name, got, err, want)
		}
	}
	bad := []string{"..", "../", "../escape", "/../escape", "a/../../escape", "a/b/../../../escape", "./../escape", "../123/x"}
	for _, name := range bad {
		if got, err := entryPath(dir, name); err == nil {
			t.Errorf("entryPath(%q) = %q, nil; want error", name, got)
		}
	}
}

func TestFilesFromArchiveRejectsEscapes(t *testing.T) {
	badNames := []string{"../escape", "/../escape", "a/../../escape"}
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		for _, bad := range badNames {
			for _, dir := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/dir=%v", format, bad, dir), func(t *testing.T) {
					entries := []entry{
						{name: "ok.txt", body: "fine\n"},
						{name: bad, dir: dir, body: "pwned\n"},
						{name: "after.txt", body: "after\n"},
					}
					root, archivePath := setup(t, build(t, format, entries))
					defer os.RemoveAll(root)

					fileList, unpackDir, err := FilesFromArchive(format, archivePath)
					if err == nil {
						t.Fatalf("expected error, got files %v", fileList)
					}
					if !strings.Contains(err.Error(), "invalid archive entry name") {
						t.Errorf("unexpected error: %v", err)
					}
					if fileList != nil {
						t.Errorf("expected no files, got %v", fileList)
					}
					if filepath.Dir(unpackDir) != filepath.Join(root, "data", "temp") {
						t.Fatalf("unexpected unpack dir %s", unpackDir)
					}
					// nothing may exist outside the unpack dir except the archive itself
					unpackRel, _ := filepath.Rel(root, unpackDir)
					for _, p := range listTree(t, root) {
						if p == "archive" || p == "data" || p == filepath.Join("data", "temp") || p == unpackRel || strings.HasPrefix(p, unpackRel+string(filepath.Separator)) {
							continue
						}
						t.Errorf("file created outside unpack dir: %s", p)
					}
					if _, serr := os.Stat(filepath.Join(unpackDir, "after.txt")); serr == nil {
						t.Errorf("entries after the rejected entry were extracted")
					}
				})
			}
		}
	}
}

func TestFilesFromArchiveNormal(t *testing.T) {
	entries := []entry{
		{name: "top.txt", body: "top\n"},
		{name: "dir", dir: true},
		{name: "dir/sub", dir: true},
		{name: "dir/sub/file.txt", body: "nested file\n"},
		{name: "dir/.hidden", body: "hidden\n"},
		{name: "./dot.txt", body: "dot\n"},
		{name: "dir/x/../y.txt", body: "y\n"},
	}
	want := map[string]string{
		"top.txt":                               "top\n",
		filepath.Join("dir", "sub", "file.txt"): "nested file\n",
		"dot.txt":                               "dot\n",
		filepath.Join("dir", "y.txt"):           "y\n",
	}
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			root, archivePath := setup(t, build(t, format, entries))
			defer os.RemoveAll(root)

			fileList, unpackDir, err := FilesFromArchive(format, archivePath)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			fi, err := os.Stat(unpackDir)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0700 {
				t.Errorf("unpack dir mode %v, want 0700", fi.Mode().Perm())
			}
			if len(fileList) != len(want) {
				t.Fatalf("got %d files, want %d: %v", len(fileList), len(want), fileList)
			}
			for _, f := range fileList {
				rel, err := filepath.Rel(unpackDir, f.Path)
				if err != nil {
					t.Fatal(err)
				}
				body, ok := want[rel]
				if !ok {
					t.Errorf("unexpected file %s", rel)
					continue
				}
				if f.Name != filepath.Base(rel) {
					t.Errorf("name %s, want %s", f.Name, filepath.Base(rel))
				}
				got, err := ioutil.ReadFile(f.Path)
				if err != nil || string(got) != body {
					t.Errorf("%s: content %q (%v), want %q", rel, got, err, body)
				}
				if f.Checksum["md5"] != fmt.Sprintf("%x", md5.Sum([]byte(body))) {
					t.Errorf("%s: md5 %s mismatch", rel, f.Checksum["md5"])
				}
			}
		})
	}
}

func TestFilesFromArchiveMkdirFails(t *testing.T) {
	root, archivePath := setup(t, build(t, "tar", []entry{{name: "a.txt", body: "a"}}))
	defer os.RemoveAll(root)
	// temp dir missing: creating the unpack dir fails
	conf.PATH_DATA = filepath.Join(root, "missing")
	fileList, _, err := FilesFromArchive("tar", archivePath)
	if err == nil {
		t.Fatalf("expected error, got %v", fileList)
	}
}

// A directory entry below an existing file cannot be created: the MkdirAll error is returned.
func TestFilesFromArchiveDirUnderFile(t *testing.T) {
	cases := map[string][]entry{
		"a,a/b": {
			{name: "a", body: "file a\n"},
			{name: "a/b", dir: true},
			{name: "after.txt", body: "after\n"},
		},
		"a,a/b/c": {
			{name: "a", body: "file a\n"},
			{name: "a/b/c", dir: true},
		},
	}
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		for cname, entries := range cases {
			t.Run(format+"/"+cname, func(t *testing.T) {
				root, archivePath := setup(t, build(t, format, entries))
				defer os.RemoveAll(root)

				fileList, unpackDir, err := FilesFromArchive(format, archivePath)
				if err == nil {
					t.Fatalf("expected error, got files %v", fileList)
				}
				if !strings.Contains(err.Error(), "not a directory") {
					t.Errorf("unexpected error: %v", err)
				}
				if fileList != nil {
					t.Errorf("expected no files, got %v", fileList)
				}
				if _, serr := os.Stat(filepath.Join(unpackDir, "after.txt")); serr == nil {
					t.Errorf("entries after the failed directory were extracted")
				}
			})
		}
	}
}

// Entries the extraction skips (hidden names) or writes inside the unpack dir
// (a leading "/") are handled as before the hotfix and do not fail the archive.
func TestFilesFromArchiveKeepsOldBehaviour(t *testing.T) {
	for _, format := range []string{"tar", "tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			entries := []entry{
				{name: "/abs", dir: true},
				{name: "/abs/x.txt", body: "x\n"},
				{name: "../.hidden_escape", body: "skipped\n"},
				{name: "ok.txt", body: "ok\n"},
			}
			root, archivePath := setup(t, build(t, format, entries))
			defer os.RemoveAll(root)
			fileList, unpackDir, err := FilesFromArchive(format, archivePath)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(fileList) != 2 {
				t.Fatalf("want 2 files, got %v", fileList)
			}
			if _, serr := os.Stat(filepath.Join(unpackDir, "abs", "x.txt")); serr != nil {
				t.Errorf("absolute entry not extracted inside the unpack dir: %v", serr)
			}
			for _, p := range listTree(t, root) {
				if strings.Contains(p, "hidden_escape") {
					t.Errorf("hidden entry written: %s", p)
				}
			}
		})
	}
}
