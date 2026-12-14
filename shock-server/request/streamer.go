package request

import (
	"fmt"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/filter"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
)

// MultiStreamer if for taking multiple files and creating one stream through an archive format: zip, tar, etc.

type MultiStreamer struct {
	Files       []*file.FileInfo
	W           http.ResponseWriter
	ContentType string
	Filename    string
	Archive     string
}

// file.FileInfo for streaming file content
// this is here for refrence
//type FileInfo struct {
//	R        []SectionReader
//  E        error
//  ESection int
//	Body     io.ReadCloser
//	Name     string
//	Size     int64
//	ModTime  time.Time
//	Checksum string
//}

type Streamer struct {
	R           []file.SectionReader
	W           http.ResponseWriter
	E           error
	ESection    int
	ContentType string
	Filename    string
	Size        int64
	Filter      filter.FilterFunc
	Compression string
}

// file.SectionReader interface required for MultiReaderAt
// this is here for refrence
//type SectionReader interface {
//	io.Reader
//	io.ReaderAt
//}

func (s *Streamer) Stream(streamRaw bool) (err error) {
	// file download
	if !streamRaw {
		fileName := fmt.Sprintf(" attachment; filename=%s", s.Filename)
		// add extension for compression or archive
		if s.Compression != "" {
			fileName = fmt.Sprintf(" attachment; filename=%s.%s", s.Filename, s.Compression)
		}
		s.W.Header().Set("Content-Disposition", fileName)
	}
	// set headers (CORS headers are set for every request by SetCORSHeaders)
	s.W.Header().Set("Content-Type", s.ContentType)
	s.W.Header().Set("Connection", "close")
	if (s.Size > 0) && (s.Filter == nil) && (s.Compression == "") {
		s.W.Header().Set("Content-Length", fmt.Sprint(s.Size))
	}

	// pipe each SectionReader into one stream
	// run filter pre-pipe
	// return on error
	pReader, pWriter := io.Pipe()
	go func() {
		defer pWriter.Close()
		for i, sr := range s.R {
			var rs io.Reader
			if s.Filter != nil {
				rs = s.Filter(sr)
			} else {
				rs = sr
			}
			_, ioerr := io.Copy(pWriter, rs)
			if ioerr != nil {
				s.E = ioerr
				s.ESection = i
				return
			}
		}
	}()

	if s.E != nil {
		pReader.Close()
		err = fmt.Errorf("(request.Stream: section %d) failed: raw=%t; size=%d; file=%s; error=%s", s.ESection, streamRaw, s.Size, s.Filename, s.E.Error())
		return
	}

	// pass pipe to ResponseWriter, go through compression if exists
	cReader := archive.CompressReader(s.Compression, s.Filename, pReader)
	_, ioerr := io.Copy(s.W, cReader)

	cReader.Close()
	pReader.Close()

	if ioerr != nil {
		err = fmt.Errorf("(request.Stream: full stream) failed: raw=%t; size=%d; file=%s; error=%s", streamRaw, s.Size, s.Filename, ioerr.Error())
	}
	return
}

func (m *MultiStreamer) MultiStream() (err error) {
	// set headers (CORS headers are set for every request by SetCORSHeaders)
	fileName := fmt.Sprintf(" attachment; filename=%s", m.Filename)
	m.W.Header().Set("Content-Type", m.ContentType)
	m.W.Header().Set("Connection", "close")
	m.W.Header().Set("Content-Disposition", fileName)

	// pipe each SectionReader into one stream
	for _, f := range m.Files {
		pReader, pWriter := io.Pipe()
		f.Body = pReader
		go func(lf *file.FileInfo) {
			for i, sr := range lf.R {
				_, ioerr := io.Copy(pWriter, sr)
				if ioerr != nil {
					lf.E = ioerr
					lf.ESection = i
				}
			}
			pWriter.Close()
		}(f)
	}

	// identify any error files
	for _, f := range m.Files {
		if f.E != nil {
			err = fmt.Errorf("(request.MultiStream: section %d) failed: size=%d; file=%s; error=%s", f.ESection, f.Size, f.Name, f.E.Error())
			return
		}
	}

	// pass pipes through archiver to ResponseWriter
	aReader := archive.ArchiveReader(m.Archive, m.Files)
	_, ioerr := io.Copy(m.W, aReader)

	aReader.Close()
	for _, f := range m.Files {
		f.Body.Close()
	}

	if ioerr != nil {
		err = fmt.Errorf("(request.MultiStream: full stream) failed: file=%s; error=%s", m.Filename, ioerr.Error())
	}
	return
}

// samtoolsRegion matches a samtools region: a reference name made of the
// characters the SAM format allows in RNAME, not starting with "-", "*" or
// "=", optionally followed by ":start" or ":start-end" (digits, commas allowed).
var samtoolsRegion = regexp.MustCompile(`^[0-9A-Za-z!#$%&+./:;?@^_|~][0-9A-Za-z!#$%&*+./:;=?@^_|~-]*(:[0-9][0-9,]*(-[0-9][0-9,]*)?)?$`)

// ValidSamtoolsRegion reports whether region is accepted as the region of a
// samtools view call: exactly "*" (the unmapped reads) or a region matching
// samtoolsRegion.
func ValidSamtoolsRegion(region string) bool {
	return region == "*" || samtoolsRegion.MatchString(region)
}

// samtoolsViewArgs returns the arguments of samtools for StreamSamtools: the
// options, then "--" so that the file path and the region are never read as
// options.
func samtoolsViewArgs(filePath string, region string, args []string) []string {
	argv := []string{}
	argv = append(argv, "view")
	argv = append(argv, args...)
	argv = append(argv, "--", filePath)

	if region != "" {
		argv = append(argv, region)
	}
	return argv
}

func (s *Streamer) StreamSamtools(filePath string, region string, args ...string) (err error) {
	//involking samtools in command line:
	//samtools view [-c] [-H] [-f INT] ... -- filname.bam [region]

	if region != "" && !ValidSamtoolsRegion(region) {
		err = fmt.Errorf("(request.StreamSamtools) invalid region: %q", region)
		return
	}
	argv := samtoolsViewArgs(filePath, region, args)

	index.LoadBamIndex(filePath)

	cmd := exec.Command("samtools", argv...)
	stdout, perr := cmd.StdoutPipe()
	if perr != nil {
		err = fmt.Errorf("(request.StreamSamtools) failed: file=%s; error=%s", filePath, perr.Error())
		return
	}

	serr := cmd.Start()
	if serr != nil {
		err = fmt.Errorf("(request.StreamSamtools) failed: file=%s; error=%s", filePath, serr.Error())
		return
	}

	go func() {
		_, ioerr := io.Copy(s.W, stdout)
		if ioerr != nil {
			s.E = ioerr
		}
	}()
	if s.E != nil {
		err = fmt.Errorf("(request.StreamSamtools) failed: file=%s; error=%s", filePath, s.E.Error())
		return
	}

	werr := cmd.Wait()
	if werr != nil {
		err = fmt.Errorf("(request.StreamSamtools) failed: file=%s; error=%s", filePath, werr.Error())
		return
	}

	index.UnLoadBamIndex(filePath)
	return
}

// helper function to translate args in URL query to samtools args
// manual: http://samtools.sourceforge.net/samtools.shtml
func ParseSamtoolsArgs(query url.Values) (argv []string, err error) {
	var (
		filter_options = map[string]string{
			"head":     "-h",
			"headonly": "-H",
			"count":    "-c",
		}
		valued_options = map[string]string{
			"flag":      "-f",
			"lib":       "-l",
			"mapq":      "-q",
			"readgroup": "-r",
		}
	)

	for src, des := range filter_options {
		if _, ok := query[src]; ok {
			argv = append(argv, des)
		}
	}

	for src, des := range valued_options {
		if _, ok := query[src]; ok {
			if val := query.Get(src); val != "" {
				argv = append(argv, des)
				argv = append(argv, val)
			} else {
				return nil, fmt.Errorf("required value not found for query arg: %s ", src)
			}
		}
	}
	return argv, nil
}
