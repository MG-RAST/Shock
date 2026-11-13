package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/file"
)

var validUncompress = []string{"gzip", "bzip2"}
var validCompress = []string{"gzip", "zip"}
var validToArchive = []string{"zip", "tar", "tar.gz"}
var validArchive = []string{"zip", "tar", "tar.gz", "tar.bz2"}
var ArchiveList = strings.Join(validArchive, ", ")

func IsValidToArchive(a string) bool {
	for _, b := range validToArchive {
		if b == a {
			return true
		}
	}
	return false
}

func IsValidArchive(a string) bool {
	for _, b := range validArchive {
		if b == a {
			return true
		}
	}
	return false
}

func IsValidUncompress(a string) bool {
	for _, b := range validUncompress {
		if b == a {
			return true
		}
	}
	return false
}

func IsValidCompress(a string) bool {
	for _, b := range validCompress {
		if b == a {
			return true
		}
	}
	return false
}

func FilesFromArchive(format string, filePath string) (fileList []file.FormFile, unpackDir string, err error) {
	// unpack into a fresh 0700 directory under PATH_DATA/temp; the caller removes it
	unpackDir, err = os.MkdirTemp(filepath.Join(conf.PATH_DATA, "temp"), "unpack-")
	if err != nil {
		return nil, "", fmt.Errorf("failed to create unpack directory: %w", err)
	}

	// magic to unpack archive
	if format == "zip" {
		fileList, err = unZip(filePath, unpackDir)
	} else if format == "tar" {
		fileList, err = unTar(filePath, unpackDir, "")
	} else if format == "tar.gz" {
		fileList, err = unTar(filePath, unpackDir, "gzip")
	} else if format == "tar.bz2" {
		fileList, err = unTar(filePath, unpackDir, "bzip2")
	} else {
		return nil, unpackDir, errors.New("invalid archive format. must be one of: " + ArchiveList)
	}
	return
}

// entryPath returns the extraction path of the archive entry name inside
// unpackDir. Names that are absolute or escape unpackDir are an error.
// Only regular files and directories are ever created under unpackDir, so no
// path component below it can be a link.
func entryPath(unpackDir string, name string) (string, error) {
	osName := filepath.FromSlash(name)
	if !filepath.IsLocal(osName) {
		return "", fmt.Errorf("invalid archive entry name: %q", name)
	}
	path := filepath.Join(unpackDir, osName)
	if path != unpackDir && !strings.HasPrefix(path, unpackDir+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid archive entry name: %q", name)
	}
	return path, nil
}

func unTar(filePath string, unpackDir string, compression string) (fileList []file.FormFile, err error) {
	// get file handle
	openFile, err := os.Open(filePath)
	if err != nil {
		return
	}
	defer openFile.Close()

	// filter through compression if use
	ucReader, ucErr := UncompressReader(compression, openFile)
	if ucErr != nil {
		return nil, ucErr
	}

	// extract tarball
	tarBallReader := tar.NewReader(ucReader)
	for {
		header, nerr := tarBallReader.Next()
		if nerr != nil {
			if nerr == io.EOF {
				break
			}
			return nil, nerr
		}

		// set names
		path, perr := entryPath(unpackDir, header.Name)
		if perr != nil {
			return nil, perr
		}
		baseName := filepath.Base(header.Name)
		// skip hidden
		if strings.HasPrefix(baseName, ".") {
			continue
		}

		// only handle real files and dirs, ignore links
		switch header.Typeflag {
		// handle regualar file
		case tar.TypeReg:
			// open output file
			var writer *os.File
			if writer, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600); err != nil {
				return
			}
			// get md5
			hasher := file.NewHasher()
			dst := io.MultiWriter(writer, hasher)
			// write it
			_, err = io.Copy(dst, tarBallReader)
			writer.Close()
			if err != nil {
				return
			}
			// add to filelist
			ffile := file.FormFile{Name: baseName, Path: path, Checksum: make(map[string]string)}
			hasher.SetChecksums(ffile.Checksum)
			fileList = append(fileList, ffile)
		case tar.TypeDir:
			// handle directory
			if merr := os.MkdirAll(path, 0700); merr != nil {
				// Just continue if directory creation fails, don't use logger
				// to avoid nil pointer dereference in test environment
			}
		default:
		}
	}
	return
}

func unZip(filePath string, unpackDir string) (fileList []file.FormFile, err error) {
	// open file with unzip
	zipReader, err := zip.OpenReader(filePath)
	if err != nil {
		return
	}
	defer zipReader.Close()

	// reject the archive before extracting anything if any entry name is invalid
	for _, zf := range zipReader.File {
		if _, perr := entryPath(unpackDir, zf.Name); perr != nil {
			return nil, perr
		}
	}

	// extract archive
	for _, zf := range zipReader.File {
		// set names
		path, perr := entryPath(unpackDir, zf.Name)
		if perr != nil {
			return nil, perr
		}
		baseName := filepath.Base(zf.Name)
		// skip hidden
		if strings.HasPrefix(baseName, ".") {
			continue
		}

		if zf.FileInfo().IsDir() {
			// handle directory
			if merr := os.MkdirAll(path, 0700); merr != nil {
				// Just continue if directory creation fails, don't use logger
				// to avoid nil pointer dereference in test environment
			}
		} else {
			// open output file
			writer, werr := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
			if werr != nil {
				return nil, werr
			}
			// open input stream
			zfh, zerr := zf.Open()
			if zerr != nil {
				writer.Close()
				return nil, zerr
			}
			// get md5
			hasher := file.NewHasher()
			dst := io.MultiWriter(writer, hasher)
			// write it
			_, err = io.Copy(dst, zfh)
			writer.Close()
			zfh.Close()
			if err != nil {
				return
			}
			// add to filelist
			ffile := file.FormFile{Name: baseName, Path: path, Checksum: make(map[string]string)}
			hasher.SetChecksums(ffile.Checksum)
			fileList = append(fileList, ffile)
		}
	}
	return
}

func ArchiveReader(format string, files []*file.FileInfo) (outReader io.ReadCloser) {
	pReader, pWriter := io.Pipe()
	if format == "tar" || format == "tar.gz" {
		// tar.gz is the same tar stream written through gzip
		var out io.Writer = pWriter
		var gWriter *gzip.Writer
		if format == "tar.gz" {
			gWriter = gzip.NewWriter(pWriter)
			out = gWriter
		}
		tWriter := tar.NewWriter(out)
		closeTar := func() {
			tWriter.Close()
			if gWriter != nil {
				gWriter.Close()
			}
			pWriter.Close()
		}
		go func() {
			fileNames := map[string]int{}
			for _, f := range files {
				fileName := f.Name
				if num, ok := fileNames[f.Name]; ok {
					fileName = fmt.Sprintf("%s.%d", fileName, num+1)
					fileNames[f.Name] = num + 1
				} else {
					fileNames[f.Name] = 1
				}
				fHdr := &tar.Header{Name: fileName, Mode: 0660, ModTime: f.ModTime, Size: f.Size}
				err := tWriter.WriteHeader(fHdr)
				if err != nil {
					logger.Error("(ArchiveReader) tWriter.WriteHeader returned: " + err.Error())
					closeTar()
					return
				}
				io.Copy(tWriter, f.Body)
				if f.Checksum != "" {
					cHdr := &tar.Header{Name: fileName + ".md5", Mode: 0660, ModTime: f.ModTime, Size: int64(len(f.Checksum))}
					tWriter.WriteHeader(cHdr)
					cBuf := bytes.NewBufferString(f.Checksum)
					if cBuf != nil {
						io.Copy(tWriter, cBuf)
					}
				}
			}
			closeTar()
		}()
	} else if format == "zip" {
		zWriter := zip.NewWriter(pWriter)
		go func() {
			fileNames := map[string]int{}
			for _, f := range files {
				fileName := f.Name
				if num, ok := fileNames[f.Name]; ok {
					fileName = fmt.Sprintf("%s.%d", fileName, num+1)
					fileNames[f.Name] = num + 1
				} else {
					fileNames[f.Name] = 1
				}
				zHdr := &zip.FileHeader{Name: fileName, UncompressedSize64: uint64(f.Size)}
				zHdr.SetModTime(f.ModTime)
				zFile, zferr := zWriter.CreateHeader(zHdr)
				if zferr != nil {
					logger.Error("(ArchiveReader) zWriter.CreateHeader returned: " + zferr.Error())
					zWriter.Close()
					pWriter.Close()
					return
				}
				io.Copy(zFile, f.Body)
				if f.Checksum != "" {
					cHdr := &zip.FileHeader{Name: fileName + ".md5", UncompressedSize64: uint64(len(f.Checksum))}
					cHdr.SetModTime(f.ModTime)
					zSum, zcerr := zWriter.CreateHeader(cHdr)
					cBuf := bytes.NewBufferString(f.Checksum)
					if (zcerr == nil) && (cBuf != nil) {
						io.Copy(zSum, cBuf)
					}
				}

			}
			zWriter.Close()
			pWriter.Close()
		}()
	} else {
		// no valid archive, pipe each inReader into one stream
		go func() {
			for _, f := range files {
				io.Copy(pWriter, f.Body)
			}
			pWriter.Close()
		}()
	}
	return pReader
}

func CompressReader(format string, filename string, inReader io.ReadCloser) (outReader io.ReadCloser) {
	if IsValidCompress(format) {
		pReader, pWriter := io.Pipe()
		if format == "gzip" {
			gWriter := gzip.NewWriter(pWriter)
			go func() {
				gWriter.Header.Name = filename
				gWriter.Header.ModTime = time.Now()
				io.Copy(gWriter, inReader)
				gWriter.Close()
				pWriter.Close()
			}()
		} else if format == "zip" {
			zWriter := zip.NewWriter(pWriter)
			go func() {
				zHdr := &zip.FileHeader{Name: filename}
				zHdr.SetModTime(time.Now())
				zFile, _ := zWriter.CreateHeader(zHdr)
				io.Copy(zFile, inReader)
				zWriter.Close()
				pWriter.Close()
			}()
		}
		return pReader
	}
	// just return input reader if no valid compression
	return inReader
}

func UncompressReader(format string, inReader io.Reader) (outReader io.Reader, err error) {
	if IsValidUncompress(format) {
		if format == "gzip" {
			gReader, gerr := gzip.NewReader(inReader)
			if gerr != nil {
				return nil, gerr
			}
			return gReader, nil
		} else if format == "bzip2" {
			bReader := bzip2.NewReader(inReader)
			return bReader, nil
		}
	}
	return inReader, nil
}
