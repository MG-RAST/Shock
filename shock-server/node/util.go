package node

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/option"

	"cloud.google.com/go/storage"

	"github.com/Azure/azure-storage-blob-go/azblob"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

type mappy map[string]bool

// TransitMap store UUID and bool value if object is in transit
//var TransitMap map[string]bool

// TransitMapLock lock write access to the CacheMap
var TransitMapMutex = sync.RWMutex{}

func IsInMappy(item string, mp mappy) bool {
	if _, ok := mp[item]; ok {
		return true
	}
	return false
}

var virtIdx = mappy{"size": true}

type sortBytes []byte

func (b sortBytes) Less(i, j int) bool {
	return b[i] < b[j]
}

func (b sortBytes) Swap(i, j int) {
	b[i], b[j] = b[j], b[i]
}

func (b sortBytes) Len() int {
	return len(b)
}

func SortByteArray(b []byte) []byte {
	sb := make([]byte, len(b))
	copy(sb, b)
	sort.Sort(sortBytes(sb))
	return sb
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// func Open(name string) (*File, error)
//  Open opens the named file for reading from local disk
//  Open file on list of remote stores

// fmOpenTransitPoll is how often FMOpen checks whether another request's
// transfer of the node (download, upload, eviction) has ended; replaced in
// tests.
var fmOpenTransitPoll = time.Second

// FMOpen drop in replacement for os.Open that attempts to download files from locations stored in MongoDB
//
// If the file at filepath (the data file PATH_DATA/aa/bb/cc/<uuid>/<uuid>.data
// of node <uuid>) cannot be opened, the node is marked in transit (after
// waiting for a transfer of another request to end), the file is opened again
// in case that transfer restored it, and otherwise it is fetched from the
// node's locations in order: a location ID missing from Locations.yaml or of
// an unsupported type is logged and skipped, a failed download is logged and
// the next location tried. A file that landed in the cache (a symlink into the
// node's cache dir) is registered with the cache reaper.
func FMOpen(filepath string) (f *os.File, err error) {

	// try to read file from disk
	f, err = os.Open(filepath) // this will also open a sym link from the cache location

	if err == nil {
		// Update cache access time if caching is enabled
		if conf.PATH_CACHE != "" {
			ext := path.Ext(filepath)
			filename := strings.TrimSuffix(filepath, ext)
			uuid := path.Base(filename)
			cache.Touch(uuid)
		}
		return
	}

	// extract UUID from path(should be path2UUID function really)
	ext := path.Ext(filepath)                     // identify extension
	filename := strings.TrimSuffix(filepath, ext) // find filename
	uuid := path.Base(filename)                   // implement basename cmd

	// A pinned cache dir holds the data file of a copy node that took over
	// this node's data (Node.Delete). The node may still exist if the hand-over
	// could not be completed or undone; a download would put its data where the
	// copy node's link points (handleDataFile refuses as well, this saves the
	// transfer), so refuse here.
	if cache.Pinned(uuid) {
		return nil, fmt.Errorf("(FMOpen) data file of node %s is missing and its cache directory is pinned for a copy node, not downloading", uuid)
	}

	nodeInstance, err := loadAny(uuid)
	if err != nil {
		return nil, fmt.Errorf("(FMOpen) loading node %s: %w", uuid, err)
	}

	// lock access to map
	for true {
		TransitMapMutex.Lock()
		if !nodeInstance.CheckTransit() {
			break
		}
		TransitMapMutex.Unlock()
		time.Sleep(fmOpenTransitPoll)
	}
	nodeInstance.SetInTransit()
	TransitMapMutex.Unlock()

	defer nodeInstance.UnSetInTransitLocked() // this is locked internally

	// The node may have been removed while this request waited (a data
	// holder collected with the last node using it): nothing to download
	// then, and nothing may be put back in its place.
	if nodeInstance, err = loadAny(uuid); err != nil {
		return nil, fmt.Errorf("(FMOpen) loading node %s again: %w", uuid, err)
	}

	// Another request may have restored the file since the open above: one
	// this request waited for, or one that ended before this one checked.
	if f, err = os.Open(filepath); err == nil {
		if conf.PATH_CACHE != "" {
			cache.Touch(uuid)
		}
		return
	}

	// create the directory infrastructure for node and index
	err = nodeInstance.Mkdir()
	if err != nil {
		return
	}

	success := false
LocationLoop:
	for _, location := range nodeInstance.Locations {

		locationConfig, ok := conf.LocationsMap[location.ID]
		if !ok || locationConfig == nil {
			// e.g. the hostname that older servers stamped on nodes they imported
			logger.Errorf("(FMOpen) node %s: location %q is not configured, skipped", uuid, location.ID)
			continue
		}

		var md5sum string
		begin := time.Now()

		// below are the location types that will allow streaming download, there are also batch
		// download location types that are handled by external scripts
		switch locationConfig.Type {
		case "S3":
			err, md5sum = s3Download(uuid, nodeInstance, locationConfig)

		case "Azure":
			err, md5sum = AzureDownload(uuid, nodeInstance, locationConfig)

		case "Shock":
			// the peer's ?export archive: data file and index files
			err, md5sum = ShockImport(uuid, nodeInstance, locationConfig)

		// case "IRods"
		// 	err, md5sum = IRodsDownload(uuid, nodeInstance, locationConfig)

		case "Daos":
			// this should call a DAOS downloader
			err, md5sum = DaosDownload(uuid, nodeInstance)

		default:
			err = fmt.Errorf("(FMOpen) Location type %s not supported", locationConfig.Type)
			logger.Errorf("(FMOpen) Location type %s not supported", locationConfig.Type)
			err = nil
			continue
		}

		// catch broken download
		if err != nil {
			err = fmt.Errorf("(FMOpen) %s download returned: %s", locationConfig.Type, err.Error())
			logger.Errorf("(FMOpen) %s download returned: %s", locationConfig.Type, err.Error())
			err = nil
			continue
		}

		nodeMd5, ok := nodeInstance.File.Checksum["md5"]
		if !ok { // if the node has no MD5 we cannot compare and no download will work, needs to be fixed
			err = fmt.Errorf("(FMOpen) node %s has no MD5", nodeInstance.Id)
			logger.Errorf("%s", err.Error())
			return
		}

		if !strings.EqualFold(md5sum, nodeMd5) {
			// err is nil here: the download itself succeeded
			logger.Errorf("(FMOpen) %s download of %s from %s: md5sum=%s AND nodeMd5= %s", locationConfig.Type, uuid, location.ID, md5sum, nodeMd5)
			discardDownload(uuid)
			continue LocationLoop
		}

		success = true
		duration := time.Now().Sub(begin)
		logger.Infof("(FMOpen) %s downloaded, UUID: %s, duration: %d, size:%d", locationConfig.Type, uuid, int(duration.Seconds()), int(nodeInstance.File.Size))

		// register a copy in the cache with the cache reaper; a regular file
		// in the data dir (ShockImport with host_mode=master) is not one
		if conf.PATH_CACHE != "" && cache.LinksInto(filepath, uuid) {
			cache.Add(uuid, nodeInstance.File.Size)
		}

		// exit the loop
		break LocationLoop

	} // of for location loop

	// error report in case of failure
	if !success {

		loclist := ""
		for _, loc := range nodeInstance.Locations {
			loclist += loc.ID + ","
		}

		err = fmt.Errorf("(FMOpen) Object (%s) not found in any location [%s]", uuid, loclist)

		if err != nil {
			// debug output
			err = fmt.Errorf("(FMOpen) returned: %s", err.Error())
			return
		}
	}

	// create file handle for newly downloaded file on local disk
	// we use the symlink we have created here
	f, err = os.Open(filepath)

	// check if we encounter an error
	if err != nil {
		err = fmt.Errorf("(FMOpen) error opening file %s, after download d: %s", filepath, err.Error())
		return
	}
	return
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// S3Download download a file and its indices from an S3 source using an external boto3 python script
func S3Download(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {
	functionName := "S3Download"

	itemkey := fmt.Sprintf("%s.data", uuid)

	//fmt.Printf("(%s) downloading node: %s \n", functionName, uuid)

	// without an md5 the download cannot be checked: do not start it
	nodeMd5, ok := nodeInstance.File.Checksum["md5"]
	if !ok {
		err = fmt.Errorf("(%s) node %s has no md5 to check the download with, not downloaded", functionName, uuid)
		return
	}

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(%s) cannot create temporary file: %s [Err: %s]", functionName, uuid, err.Error())
		return
	}
	tmpfile.Close()
	defer os.Remove(tmpfile.Name()) // gone already once moved into place

	// plain downloads of other requests read the file while it is written
	// (FileStream); nil without s3_go_client
	fetch := s3FetchStart(uuid, tmpfile.Name(), nodeInstance, location.ID)
	defer func() { fetch.finish(err) }()

	if md5sum, err = s3DownloadFollowed(itemkey, tmpfile.Name(), location, 0, fetch); err != nil {
		return
	}

	// Check the download before it is moved into place: once the link in the
	// data dir exists, other requests open the file without asking.
	if !strings.EqualFold(md5sum, nodeMd5) {
		err = fmt.Errorf("(%s) download of %s has md5 %s, the node has %s, not put in place", functionName, uuid, md5sum, nodeMd5)
		return
	}
	fetch.finish(nil) // the followers may hand out their last bytes

	// move the bits into place
	err = handleDataFile(tmpfile.Name(), uuid, functionName)
	if err != nil {
		logger.Debug(3, "(%s) error moving directory structure and symkink into place for : %s [Err: %s]", functionName, uuid, err.Error())
		return
	}

	// IDX not implemented
	return
}

// s3DownloadObject downloads the object name of an S3 location into the
// existing file path with boto-s3-download.py and returns the md5 (hex) of
// the downloaded file as the script printed it. With timeout > 0 the script
// is killed after timeout and err is set; with 0 it runs as long as it takes.
// With [Cache] s3_go_client the server downloads the object itself
// (s3DownloadGo).
func s3DownloadObject(name string, path string, location *conf.LocationConfig, timeout time.Duration) (md5sum string, err error) {
	return s3DownloadFollowed(name, path, location, timeout, nil)
}

// s3DownloadFollowed is s3DownloadObject; with s3_go_client fetch (may be
// nil) is told how far the file is written.
func s3DownloadFollowed(name string, path string, location *conf.LocationConfig, timeout time.Duration, fetch *s3Fetch) (md5sum string, err error) {
	functionName := "S3Download"

	if conf.S3_GO_CLIENT {
		if md5sum, err = s3DownloadGo(name, path, location, timeout, fetch); err != nil {
			logger.Debug(1, "(%s) download of %s failed with %s\n", functionName, name, err)
		}
		return md5sum, err
	}

	baseArgString := fmt.Sprintf("boto-s3-download.py --bucket=%s --region=%s --tmpfile=%s --s3endpoint=%s",
		location.Bucket, location.Region, path, location.URL)
	argString := fmt.Sprintf("%s --object=%s",
		baseArgString, name)
	args := strings.Fields(argString)
	ctx, cancel := context.Background(), context.CancelFunc(func() {})
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if timeout > 0 {
		// a child of the script may keep stdout open after the kill
		cmd.WaitDelay = time.Second
	}

	// passing parameters to external program via ENV variables, see https://boto3.amazonaws.com/v1/documentation/api/latest/guide/configuration.html
	// this is more secure than cmd-line
	cmd.Env = s3Env(location)

	// run and capture the output
	out, err := cmd.Output()
	if timeout > 0 && ctx.Err() != nil {
		err = fmt.Errorf("download of %s not finished within %s", name, timeout)
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		return "", err
	}
	if err != nil {
		err = scriptErr(err)
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		return "", err
	}

	return strings.TrimRight(string(out), "\r\n"), nil
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// S3Upload upload a file to an S3 destination using an external boto3 python script
func S3Upload(uuid string, node *Node, location *conf.LocationConfig) (err error, verified bool) {
	functionName := "S3Upload"

	itemkey := fmt.Sprintf("%s.data", uuid)
	filepath := node.FilePath()

	// a keep_file import is opened through local_paths and handed to the
	// script as file descriptor 3
	var kept *os.File
	if node.keptFile() {
		if kept, err = node.OpenLocalData(); err != nil {
			logger.Debug(1, "(%s) cannot open kept file: %s [Err: %s]", functionName, filepath, err.Error())
			return
		}
		defer kept.Close()
		filepath = "/dev/fd/3"
	}

	// Check if file exists
	var fileInfo os.FileInfo
	if kept != nil {
		fileInfo, err = kept.Stat()
	} else {
		fileInfo, err = os.Stat(filepath)
	}
	if err != nil {
		logger.Debug(1, "(%s) file not found: %s [Err: %s]", functionName, filepath, err.Error())
		return
	}
	expectedSize := fileInfo.Size()

	err, verified, _ = s3UploadFile(uuid, itemkey, filepath, kept, expectedSize, location, true, 0)
	return
}

// S3UploadObject uploads the local file path as object name to an S3
// location with boto-s3-upload.py and confirms it as S3Upload confirms a data
// file (s3UploadFile). etag is the object's ETag as the store reported it
// after the upload ("" if it gave none). err is set if the upload failed or
// was not confirmed, or if a run of the script did not end within
// archiveScriptTimeout (it is killed then).
func S3UploadObject(name string, path string, location *conf.LocationConfig) (etag string, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	err, verified, out := s3UploadFile(name, name, path, nil, fi.Size(), location, false, archiveScriptTimeout)
	if err != nil {
		return "", err
	}
	if !verified {
		return "", fmt.Errorf("%s uploaded to %s but not confirmed", name, location.ID)
	}
	_, etag, _ = s3ParseHead(out)
	return etag, nil
}

// s3UploadFile uploads filepath (or kept, handed to the script as file
// descriptor 3, if not nil) of expectedSize bytes as object itemkey with
// boto-s3-upload.py and confirms the upload; label names the upload in the
// log, dataFile says that it is the data file of a node. With timeout > 0
// every run of the script is killed after timeout and err is set; with 0 it
// runs as long as it takes. out is what the script printed for the confirmed
// upload.
func s3UploadFile(label string, itemkey string, filepath string, kept *os.File, expectedSize int64, location *conf.LocationConfig, dataFile bool, timeout time.Duration) (err error, verified bool, out string) {
	functionName := "S3Upload"

	argString := fmt.Sprintf("boto-s3-upload.py --bucket=%s --region=%s --filepath=%s --objectname=%s --s3endpoint=%s --multipart-threshold=%d --multipart-chunksize=%d",
		location.Bucket, location.Region, filepath, itemkey, location.URL, s3MultipartThreshold, s3PartSize(expectedSize))
	args := strings.Fields(argString)

	// run runs the script once and captures its output; with [Cache]
	// s3_go_client the server uploads the file itself (s3UploadGo)
	run := func() ([]byte, error) {
		if conf.S3_GO_CLIENT {
			out, err := s3UploadGo(itemkey, filepath, kept, expectedSize, location, timeout)
			if err != nil {
				logger.Debug(1, "(%s) upload of %s failed with %s\n", functionName, itemkey, err)
			}
			return out, err
		}
		ctx, cancel := context.Background(), context.CancelFunc(func() {})
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
		}
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		if timeout > 0 {
			// a child of the script may keep stdout open after the kill
			cmd.WaitDelay = time.Second
		}
		if kept != nil {
			cmd.ExtraFiles = []*os.File{kept}
		}

		// passing parameters to external program via ENV variables
		cmd.Env = s3Env(location)

		out, err := cmd.Output()
		if timeout > 0 && ctx.Err() != nil {
			err = fmt.Errorf("upload of %s: %w (%s)", itemkey, errArchiveScriptTimeout, timeout)
			logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
			return nil, err
		}
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				err = scriptErr(err)
			} else {
				// the script did not run at all (not found, interpreter
				// missing); not wrapped: an fs.ErrNotExist here is not the
				// data file's, which would end the node's upload for good
				err = fmt.Errorf("cannot run %s: %s", args[0], err.Error())
			}
			logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		}
		return out, err
	}
	b, err := run()
	if err != nil {
		return
	}
	out = string(b)

	// without auto_upload_release the size confirms the upload, as before
	if !conf.AUTO_UPLOAD_RELEASE {
		// Parse the returned size
		sizeStr := strings.TrimRight(out, "\r\n")
		var uploadedSize int64
		_, err = fmt.Sscanf(sizeStr, "%d", &uploadedSize)
		if err != nil {
			logger.Debug(1, "(%s) failed to parse size from output: %s", functionName, sizeStr)
			return
		}

		// Verify by comparing sizes
		if uploadedSize == expectedSize {
			verified = true
			logger.Infof("(%s) successfully uploaded %s to %s (size: %d)", functionName, label, location.ID, uploadedSize)
		} else {
			logger.Errorf("(%s) size mismatch for %s: expected %d, got %d", functionName, label, expectedSize, uploadedSize)
		}
		return
	}

	// Verify the size and the ETag ("<size> <etag>") against the uploaded
	// file (the expected ETag is computed once). An ETag of neither form
	// (some non-AWS stores) or none gives an error wrapping
	// errS3Unverifiable: trying again does not help. An ETag of the right
	// form but another value (e.g. SSE-KMS, SSE-C) right after this upload: the
	// file is uploaded once more, and if the ETag still does not match, the
	// store does not give the content's ETag either (errS3Unverifiable).
	var want string
	var werr error
	computed := false
	expected := func(string) (string, error) {
		if computed {
			return want, werr
		}
		computed = true
		var r io.ReaderAt = kept
		if kept == nil {
			f, oerr := os.Open(filepath)
			if oerr != nil {
				werr = oerr
				return "", werr
			}
			defer f.Close()
			r = f
		}
		want, werr = s3ETag(io.NewSectionReader(r, 0, expectedSize), expectedSize)
		return want, werr
	}
	cerr := s3Confirms(out, expectedSize, expected)
	if errors.Is(cerr, errS3ETagMismatch) {
		logger.Infof("(%s) %s uploaded to %s but not confirmed (%s), uploading it once more", functionName, label, location.ID, cerr.Error())
		if b, err = run(); err != nil {
			return
		}
		out = string(b)
		cerr = s3Confirms(out, expectedSize, expected)
		if errors.Is(cerr, errS3ETagMismatch) {
			cerr = fmt.Errorf("%w: %w after two uploads (the store's ETag is not the one of the content, e.g. SSE-KMS)", errS3Unverifiable, cerr)
		}
	}
	switch {
	case cerr == nil:
		verified = true
		logger.Infof("(%s) successfully uploaded %s to %s (%s)", functionName, label, location.ID, strings.TrimSpace(out))
	case errors.Is(cerr, errS3Unverifiable) && !dataFile:
		err = fmt.Errorf("(%s) %s uploaded to %s but not confirmed: %w", functionName, label, location.ID, cerr)
		logger.Error(err.Error())
	case errors.Is(cerr, errS3Unverifiable):
		err = fmt.Errorf("(%s) %s uploaded to %s but not confirmed, the data file stays a local file: %w", functionName, label, location.ID, cerr)
		logger.Error(err.Error())
	default:
		logger.Errorf("(%s) %s uploaded to %s but not confirmed: %s", functionName, label, location.ID, cerr.Error())
	}

	return
}

// boto-s3-upload.py is told the multipart threshold and the part size
// (boto3 TransferConfig) of every upload, so that the ETag of the object can
// be computed from the local file with the same numbers (s3ETag). They are
// boto3's defaults (8 MiB, part size doubled until a file has at most
// s3MaxParts parts), so objects uploaded before the script was told them
// have the same ETag. Replaced in tests.
var (
	s3MultipartThreshold int64 = 8 << 20
	s3MultipartChunk     int64 = 8 << 20
)

// s3MaxParts is the most parts S3 (and boto3) allow in a multipart upload.
const s3MaxParts = 10000

// s3PartSize returns the part size of a multipart upload of size bytes:
// s3MultipartChunk, doubled until there are at most s3MaxParts parts (what
// boto3 itself would do, so it keeps the part size it is given).
func s3PartSize(size int64) int64 {
	p := s3MultipartChunk
	for (size+p-1)/p > s3MaxParts {
		p *= 2
	}
	return p
}

// s3ETag returns the ETag S3 gives the object of size bytes read from r when
// boto-s3-upload.py uploads it: the md5 of the content (hex) below
// s3MultipartThreshold, otherwise the multipart ETag with s3PartSize(size)
// (multipartETag).
func s3ETag(r io.Reader, size int64) (string, error) {
	if size < s3MultipartThreshold {
		h := md5.New()
		n, err := io.Copy(h, io.LimitReader(r, size))
		if err != nil {
			return "", err
		}
		if n != size {
			return "", fmt.Errorf("short read: %d of %d bytes", n, size)
		}
		return fmt.Sprintf("%x", h.Sum(nil)), nil
	}
	return multipartETag(r, size, s3PartSize(size))
}

// multipartETag returns the ETag of a multipart upload of the size bytes read
// from r in parts of partSize bytes (the last one shorter): the md5 of the
// concatenated binary md5s of the parts, as hex, followed by "-<parts>".
func multipartETag(r io.Reader, size int64, partSize int64) (string, error) {
	all := md5.New()
	parts := 0
	for done := int64(0); done < size; {
		n := min(partSize, size-done)
		h := md5.New()
		got, err := io.Copy(h, io.LimitReader(r, n))
		if err != nil {
			return "", err
		}
		if got != n {
			return "", fmt.Errorf("short read: %d of %d bytes", done+got, size)
		}
		all.Write(h.Sum(nil))
		parts++
		done += n
	}
	return fmt.Sprintf("%x-%d", all.Sum(nil), parts), nil
}

// s3ExpectedETag returns the ETag the object of node must have (s3ETag): the
// node's md5 below the multipart threshold, otherwise computed from the local
// data file (OpenLocalData), which is read once for that.
func (node *Node) s3ExpectedETag() (string, error) {
	size := node.File.Size
	if md5sum := node.File.Checksum["md5"]; size < s3MultipartThreshold && md5sum != "" {
		return md5sum, nil
	}
	f, err := node.OpenLocalData()
	if err != nil {
		return "", err
	}
	defer f.Close()
	return s3ETag(f, size)
}

// s3HeadTimeout bounds one run of boto-s3-upload.py --verify-only (S3Head);
// replaced in tests.
var s3HeadTimeout = time.Minute

// s3NotFoundExit is the exit status of boto-s3-upload.py --verify-only when
// the store answers that there is no such object.
const s3NotFoundExit = 3

// s3ObjectErrorExit is the exit status of boto-s3-upload.py --verify-only
// when the store answers the request for the object with another client
// error (HTTP 4xx, e.g. 403 or 400): a failure that belongs to the object,
// not to the store.
const s3ObjectErrorExit = 4

// errS3ObjectError is wrapped by S3Head for s3ObjectErrorExit.
var errS3ObjectError = errors.New("the store refused the request for the object")

// s3Head asks an S3 location for the object of a node (S3Head); replaced in
// tests.
var s3Head = S3Head

// S3Head asks an S3 location for the object of node uuid with a HEAD request
// (boto-s3-upload.py --verify-only) and returns what the script printed
// ("<size> <etag>"). found is false, without an error, if the store answered
// that there is no such object. err wraps errS3ObjectError if the store
// answered the request with another client error (access denied, bad
// request). Otherwise err is set if there is no answer: the script could not
// run, failed otherwise (no connection, server error, ...) or did not finish
// within s3HeadTimeout (it is killed then). With [Cache] s3_go_client the
// server sends the request itself (s3HeadGo), with the same outcomes.
func S3Head(uuid string, location *conf.LocationConfig) (out string, found bool, err error) {
	if conf.S3_GO_CLIENT {
		return s3HeadGo(uuid+".data", location)
	}
	ctx, cancel := context.WithTimeout(context.Background(), s3HeadTimeout)
	defer cancel()
	argString := fmt.Sprintf("boto-s3-upload.py --bucket=%s --region=%s --objectname=%s --s3endpoint=%s --verify-only",
		location.Bucket, location.Region, uuid+".data", location.URL)
	args := strings.Fields(argString)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	// a child of the script may keep stdout open after the kill
	cmd.WaitDelay = time.Second

	// passing parameters to external program via ENV variables
	cmd.Env = s3Env(location)

	b, err := cmd.Output()
	if ctx.Err() != nil {
		return "", false, fmt.Errorf("no answer within %s", s3HeadTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == s3NotFoundExit {
		return "", false, nil
	}
	if errors.As(err, &exit) && exit.ExitCode() == s3ObjectErrorExit {
		return "", false, fmt.Errorf("%w: %w", errS3ObjectError, scriptErr(err))
	}
	if err != nil {
		return "", false, scriptErr(err)
	}
	return string(b), true, nil
}

// S3Verify verifies that the object of node exists at an S3 location with
// the node's size and content: its ETag must be the one computed from the
// content (s3ExpectedETag; for a multipart object the local data file is read
// for that). etag is the object's ETag when verified. Without
// auto_upload_release the check is the one from before it
// (s3ConfirmsSize).
func S3Verify(uuid string, node *Node, location *conf.LocationConfig) (verified bool, etag string) {
	functionName := "S3Verify"

	out, found, err := s3Head(uuid, location)
	if err != nil {
		logger.Errorf("(%s) cannot check %s in %s: %s", functionName, uuid, location.ID, err.Error())
		return false, ""
	}
	if !found {
		logger.Errorf("(%s) %s not confirmed in %s: no such object", functionName, uuid, location.ID)
		return false, ""
	}

	if conf.AUTO_UPLOAD_RELEASE {
		err = s3Confirms(out, node.File.Size, func(string) (string, error) { return node.s3ExpectedETag() })
	} else {
		err = s3ConfirmsSize(out, node.File.Size, node.File.Checksum["md5"])
	}
	if err != nil {
		logger.Errorf("(%s) %s not confirmed in %s: %s", functionName, uuid, location.ID, err.Error())
		return false, ""
	}
	logger.Debug(2, "(%s) verified %s exists in %s (%s)", functionName, uuid, location.ID, strings.TrimSpace(out))
	_, etag, _ = s3ParseHead(out)
	return true, etag
}

// s3MD5ETag matches an ETag that is the md5 of the object (single-part
// upload); s3ETagForm also a multipart ETag ("<hex>-<parts>").
var (
	s3MD5ETag  = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	s3ETagForm = regexp.MustCompile(`^[0-9a-fA-F]{32}(-[0-9]+)?$`)
)

// s3ConfirmsSize is the check of S3Verify without auto_upload_release, as
// before it: out must show an object of size bytes; if the ETag is an md5
// (single-part upload) and the node has an md5 md5sum, they must match. A
// multipart ETag or none leave the check at the size; nothing is read.
func s3ConfirmsSize(out string, size int64, md5sum string) error {
	remoteSize, etag, err := s3ParseHead(out)
	if err != nil {
		return err
	}
	if remoteSize != size {
		return fmt.Errorf("size mismatch: expected %d, got %d", size, remoteSize)
	}
	if md5sum != "" && s3MD5ETag.MatchString(etag) && !strings.EqualFold(etag, md5sum) {
		return fmt.Errorf("md5 mismatch: expected %s, the ETag is %s", md5sum, etag)
	}
	return nil
}

// errS3ETagMismatch is wrapped by s3Confirms when the ETag has the form of
// an md5 or a multipart ETag but is not the expected one.
var errS3ETagMismatch = errors.New("ETag mismatch")

// errS3Unverifiable is wrapped by s3Confirms when the object's ETag cannot
// tell its content: no ETag, or one that is neither an md5 nor a multipart
// ETag (e.g. SSE-KMS or SSE-C encryption).
var errS3Unverifiable = errors.New("the store's ETag does not tell the content")

// errArchiveScriptTimeout: a run of the upload script for a node archive did
// not end within archiveScriptTimeout and was stopped.
var errArchiveScriptTimeout = errors.New("not finished within the time limit")

// s3ParseHead splits the output of boto-s3-upload.py ("<size> <etag>", or
// only "<size>") into size and ETag.
func s3ParseHead(out string) (size int64, etag string, err error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return 0, "", errors.New("no output")
	}
	if size, err = strconv.ParseInt(fields[0], 10, 64); err != nil {
		return 0, "", fmt.Errorf("failed to parse size from output: %q", out)
	}
	if len(fields) > 1 {
		etag = fields[1]
	}
	return size, etag, nil
}

// s3Confirms checks out, the output of boto-s3-upload.py ("<size> <etag>"),
// against an object of size bytes whose ETag is expected(etag) (the ETag of
// the output; expected is called only once the size matched and the ETag has
// the form of an md5 or a multipart ETag). nil means confirmed. Without an
// ETag, or with one of another form, the error wraps errS3Unverifiable; an
// ETag of that form but not the expected one gives errS3ETagMismatch.
func s3Confirms(out string, size int64, expected func(etag string) (string, error)) error {
	remoteSize, etag, err := s3ParseHead(out)
	if err != nil {
		return err
	}
	if remoteSize != size {
		return fmt.Errorf("size mismatch: expected %d, got %d", size, remoteSize)
	}
	if etag == "" {
		return fmt.Errorf("%w: no ETag", errS3Unverifiable)
	}
	if !s3ETagForm.MatchString(etag) {
		return fmt.Errorf("%w: ETag %q is neither an md5 nor a multipart ETag (SSE-KMS or SSE-C encryption?)", errS3Unverifiable, etag)
	}
	want, err := expected(etag)
	if err != nil {
		return fmt.Errorf("cannot compute the expected ETag: %w", err)
	}
	if !strings.EqualFold(etag, want) {
		return fmt.Errorf("%w: expected %s, got %s", errS3ETagMismatch, want, etag)
	}
	return nil
}

// scriptErr returns err with the end (at most 500 bytes) of what a failed
// script wrote to stderr, which cmd.Output keeps in the *exec.ExitError.
func scriptErr(err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	msg := bytes.TrimSpace(exit.Stderr)
	if len(msg) > 500 {
		msg = msg[len(msg)-500:]
	}
	if len(msg) == 0 {
		return err
	}
	return fmt.Errorf("%w: %s", err, msg)
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// AzureDownload support for downloading off https://github.com/daos-stack
func AzureDownload(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	itemkey := fmt.Sprintf("%s.data", uuid)
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(GCloudStoreDownload)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	// Create a default request pipeline using your storage account name and account key.
	credential, err := azblob.NewSharedKeyCredential(location.Account, location.SecretKey)
	if err != nil {
		logger.Debug(3, "(AzureDownload) error authenticating account: %s [Err: %s]", location.Account, err.Error())
		return
	}

	// Azure specific bits
	pipeline := azblob.NewPipeline(credential, azblob.PipelineOptions{})
	// create context
	ctx := context.Background() // This example uses a never-expiring context

	// From the Azure portal, get your storage account blob service URL endpoint.
	myURL, err := url.Parse(
		fmt.Sprintf("https://%s.blob.core.windows.net/%s/%s", location.Account, location.Container, itemkey))
	if err != nil {
		logger.Debug(3, "(AzureDownload) URL malformed: %s [Err: %s]", myURL, err.Error())
		return
	}

	// Create a ServiceURL for our node
	blobURL := azblob.NewBlobURL(*myURL, pipeline)

	// download the file contents
	err = azblob.DownloadBlobToFile(ctx, blobURL, 0, azblob.CountToEnd, tmpfile, azblob.DownloadFromBlobOptions{
		BlockSize: 4 * 1024 * 1024, Parallelism: 16})
	if err != nil {
		logger.Debug(3, "(AzureDownload) error downloading blob: %s [Err: %s]", uuid, err.Error())
		return
	}

	var dst io.Writer
	md5h := md5.New()
	dst = md5h

	_, err = io.Copy(dst, tmpfile)
	if err != nil {
		// md5 checksum creation did not work
		return
	}

	md5sum = fmt.Sprintf("%x", md5h.Sum(nil))

	err = handleDataFile(tmpfile.Name(), uuid, "AzureDownload")
	if err != nil {
		logger.Debug(3, "(AzureDownload) error moving directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}
	tmpfile.Close()

	// index bits now
	tmpfile, err = ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(GCloudStoreDownload) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	// From the Azure portal, get your storage account blob service URL endpoint.
	myURL, _ = url.Parse(
		fmt.Sprintf("https://%s.blob.core.windows.net/%s/%s", location.Account, location.Container, indexfile))

	// Create a ServiceURL for our node
	blobURL = azblob.NewBlobURL(*myURL, pipeline)

	// download the file contents
	err = azblob.DownloadBlobToFile(ctx, blobURL, 0, azblob.CountToEnd, tmpfile, azblob.DownloadFromBlobOptions{
		BlockSize: 4 * 1024 * 1024, Parallelism: 16})

	if err != nil {
		logger.Debug(3, "(AzureDownload) error downloading blob: %s [Err: %s]", uuid, err.Error())
		return
	}

	err = handleDataFile(tmpfile.Name(), uuid, "AzureDownload")
	if err != nil {
		logger.Debug(3, "(AzureDownload) error moving index directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}
	tmpfile.Close()
	return
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// GCloudStoreDownload support for downloading off https://github.com/daos-stack
func GCloudStoreDownload(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	itemkey := fmt.Sprintf("%s.data", uuid)
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(GCloudStoreDownload)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	// GCS specific part
	ctx := context.Background()
	client, err := storage.NewClient(ctx, option.WithAPIKey(location.SecretKey))
	if err != nil {
		logger.Errorf("(GCloudStoreDownload)Failed to create GCloud client: %s", err)
		return
	}

	//  a Bucket handle
	bucket := client.Bucket(location.Bucket)

	//	a handle for our file
	obj := bucket.Object(itemkey)

	// read an object
	reader, err := obj.NewReader(ctx)
	if err != nil {
		logger.Errorf("(GCloudStoreDownload)  blob not found: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer reader.Close()

	var dst io.Writer
	md5h := md5.New()
	dst = io.MultiWriter(tmpfile, md5h)

	_, err = io.Copy(dst, reader)
	if err != nil {
		logger.Debug(3, "(GCloudStoreDownload) error downloading blob: %s [Err: %s]", uuid, err.Error())
		return
	}
	// end GCS specific
	md5sum = fmt.Sprintf("%x", md5h.Sum(nil))

	err = handleDataFile(tmpfile.Name(), uuid, "GCloudStoreDownload")
	if err != nil {
		logger.Debug(3, "(GCloudStoreDownload) error moving directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}

	tmpfile.Close()

	// download index files as well

	tmpfile, err = ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(GCloudStoreDownload) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	//	a handle for our file
	obj = bucket.Object(indexfile)

	// read an object
	reader, err = obj.NewReader(ctx)
	if err != nil {
		logger.Errorf("(GCloudStoreDownload) blob not found: %s [Err: %s]", indexfile, err.Error())
		return
	}
	defer reader.Close()
	_, err = io.Copy(tmpfile, reader)
	if err != nil {
		logger.Debug(3, "(GCloudStoreDownload) error downloading blob: %s [Err: %s]", indexfile, err.Error())
		return
	}

	err = handleIdxZipFile(tmpfile, uuid, "GCloudStoreDownload")
	if err != nil {
		logger.Debug(3, "(GCloudStoreDownload) error moving index structures and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}
	return
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// // IRodsDownload download from IRods
//  // https://github.com/jjacquay712/GoRODS/blob/master/HOWTO.md
// func IRodsDownload(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

// 	itemkey := fmt.Sprintf("%s.data", uuid)
// 	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

// 	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
// 	if err != nil {
// 		log.Fatalf("(IRodsDownload)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
// 		return
// 	}
// 	defer tmpfile.Close()
// 	defer os.Remove(tmpfile.Name())

// 	// irods connection init
// 	client, err := gorods.New(gorods.ConnectionOptions{
// 		Type: gorods.UserDefined,

// 		Host: location.Hostname,
// 		Port: location.Port,
// 		Zone: location.Zone,

// 		Username: location.User,
// 		Password: location.Password,
// 	})

// 	// Ensure the client initialized successfully and connected to the iCAT server
// 	if err != nil {
// 		log.Fatalf("(IRodsDownload) cannot init connection: %s [Err: %s]", uuid, err.Error())
// 		return
// 	}

// 	// the paths for the objects in iRods include the Zone
// 	itempath := filepath.Join(location.Zone, itemkey)
// 	indexpath := filepath.Join(location.Zone, indexfile)

// 	//irods file retrieval
// 	// Open a data object reference
// 	err = client.OpenDataObject(itempath, func(myFile *gorods.DataObj, con *gorods.Connection)

// 	if err != nil {
// 		log.Fatalf("(IRodsDownload) cannot find iRODs object: %s [Err: %s]", uuid, err.Error())
// 		return
// 	}

// 	var dst io.Writer
// 	md5h := md5.New()
// 	dst = io.MultiWriter(tmpfile, md5h)

// 	//
// 	outBuff := make(chan *ByteArr, 100)

// 	go func() {
// 		err := obj.ReadChunkFree(10240000, func(chunk *ByteArr) {outBuff <- chunk } )

// 		if err != nil {
// 			log.Fatalf("(IRodsDownload) cannot find iRODs object: %s [Err: %s]", uuid, err.Error())
// 			return
// 		}

// 		close(outBuff)
// 	}()

// 	// write the contents of the buffer
// 	for b := range outBuff {
// 		dst.Write(b.Contents)
// 		b.Free()
// 	}

// 	// end iRODS specific
// 	md5sum = fmt.Sprintf("%x", md5h.Sum(nil))

// 	err = handleDataFile(tmpfile, uuid, "IRodsDownload")
// 	if err != nil {
// 		logger.Debug(3, "(IRodsDownload) error moving directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
// 		return
// 	}

// 	tmpfile.Close()

// 	// download index files as well

// 	tmpfile, err = ioutil.TempFile(conf.PATH_CACHE, "")
// 	if err != nil {
// 		log.Fatalf("(IRodsDownload) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
// 		return
// 	}
// 	defer tmpfile.Close()
// 	defer os.Remove(tmpfile.Name())

// 	//irods file retrieval
// 	// Open a data object reference
// 	err = client.OpenDataObject(indexpath, func(myFile *gorods.DataObj, con *gorods.Connection)

// 	if err != nil {
// 		log.Fatalf("(IRodsDownload) cannot find iRODs object: %s [Err: %s]", uuid, err.Error())
// 		return
// 	}

// 	var dst io.Writer
// 	md5h := md5.New()
// 	dst = io.MultiWriter(tmpfile, md5h)

// 	//
// 	outBuff := make(chan *ByteArr, 100)

// 	go func() {
// 		err := obj.ReadChunkFree(10240000, func(chunk *ByteArr) {outBuff <- chunk } )

// 		if err != nil {
// 			log.Fatalf("(IRodsDownload) cannot find iRODs object: %s [Err: %s]", uuid, err.Error())
// 			return
// 		}

// 		close(outBuff)
// 	}()

// 	// write the contents of the buffer
// 	for b := range outBuff {
// 		dst.Write(b.Contents)
// 		b.Free()
// 	}

// 	}

// 	err = handleIdxZipFile(tmpfile, uuid, "IRodsDownload")
// 	if err != nil {
// 		logger.Debug(3, "(IRodsDownload) error moving index structures and symkink into place for : %s [Err: %s]", uuid, err.Error())
// 		return
// 	}
// 	return
// }

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// DaosDownload support for downloading off https://github.com/daos-stack
func DaosDownload(uuid string, nodeInstance *Node) (err error, md5sum string) {
	logger.Infof("(S3Download--> DAOS ) needs to be implemented !! \n")

	return
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// Unzip will decompress a zip archive, moving all files and folders q
// within the zip file (parameter 1) to an output directory (parameter 2).
func Unzip(src string, dest string) ([]string, error) {

	var filenames []string

	r, err := zip.OpenReader(src)
	if err != nil {
		return filenames, err
	}
	defer r.Close()

	for _, f := range r.File {

		// Store filename/path for returning and using later on
		fpath := filepath.Join(dest, f.Name)

		// Check for ZipSlip. More Info: http://bit.ly/2MsjAWE
		if !strings.HasPrefix(fpath, filepath.Clean(dest)+string(os.PathSeparator)) {
			return filenames, fmt.Errorf("%s: illegal file path", fpath)
		}

		filenames = append(filenames, fpath)

		if f.FileInfo().IsDir() {
			// Make Folder
			os.MkdirAll(fpath, 0700)
			continue
		}

		// Make File
		if err = os.MkdirAll(filepath.Dir(fpath), 0700); err != nil {
			return filenames, err
		}

		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			return filenames, err
		}

		rc, err := f.Open()
		if err != nil {
			return filenames, err
		}

		_, err = io.Copy(outFile, rc)

		// Close the file without defer to close before next iteration of loop
		outFile.Close()
		rc.Close()

		if err != nil {
			return filenames, err
		}
	}
	return filenames, nil
}

// handleIdxZip handle <uuid>.idx.zip files
// accept a file handle for the data file,
// create the directory infrastructure in Cache and Data and create symlinks
func handleIdxZipFile(fp *os.File, uuid string, funcName string) (err error) {

	// download the zipped archive with all the indexed
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3
	cacheindexpath := uuid2CachePath(uuid)
	indexpath := uuid2Path(uuid)

	file, err := os.CreateTemp(filepath.Join(conf.PATH_DATA, "temp"), "*.idx.zip")
	if err != nil {
		logger.Infof("(%s) attempting create index temp file for %s FAILED", funcName, indexfile)
		return
	}
	indextemppath := file.Name()
	defer os.Remove(indextemppath)
	defer file.Close()

	// copy from the start of fp, which the caller may have just written
	if _, err = fp.Seek(0, io.SeekStart); err != nil {
		err = fmt.Errorf("(%s) error rewinding %s: %s", funcName, indexfile, err.Error())
		return
	}
	if _, err = io.Copy(file, fp); err != nil {
		err = fmt.Errorf("(%s) error copying %s: %s", funcName, indexfile, err.Error())
		return
	}
	file.Close()

	_, err = Unzip(indextemppath, cacheindexpath) // unzip into idx folder
	if err != nil {
		// debug output
		err = fmt.Errorf("(%s) error decompressing: %s", funcName, err.Error())
		return
	}

	// add sym link from cacheItemPath to itemPath
	err = os.Symlink(cacheindexpath+"/idx", indexpath+"/idx")
	if err != nil {
		// log.Fatalf("(%s) Unable to create symlink from %s to %s, %s", funcName, cacheindexpath, indexpath, err.Error())
		log.Printf("(%s) Unable to create symlink from %s to %s, %s", funcName, cacheindexpath, indexpath, err.Error())
		// return
	}

	return nil
}

// discardDownload removes a downloaded data file of uuid that failed the md5
// check, so that it is not served later: the data file link (only if it is a
// symlink into the node's cache dir) and the file in the cache dir.
func discardDownload(uuid string) {
	if conf.PATH_CACHE == "" || len(uuid) < 6 || cache.Pinned(uuid) {
		return
	}
	itemfile := path.Join(uuid2Path(uuid), uuid+".data")
	if cache.LinksInto(itemfile, uuid) {
		if err := os.Remove(itemfile); err != nil {
			logger.Errorf("(FMOpen) cannot remove link %s to a bad download: %s", itemfile, err.Error())
		}
	}
	cachefile := path.Join(uuid2CachePath(uuid), uuid+".data")
	if fi, err := os.Lstat(cachefile); err == nil && fi.Mode().IsRegular() {
		if err = os.Remove(cachefile); err != nil {
			logger.Errorf("(FMOpen) cannot remove bad download %s: %s", cachefile, err.Error())
		}
	}
}

// handleDataFile handle <uuid>.data files
// accept a file handle for the data file,
// unpack it into the right cache location for uuid
// create the directory infrastructure in Cache and Data and create symlinks
func handleDataFile(filename string, uuid string, funcName string) (err error) {

	//logger.Infof("(FMOpen-> handleDataFile) in ")

	// 4) Download the item from the bucket. If an error occurs, log it and exit. Otherwise, notify the user that the download succeeded.
	// needs to create a full path
	cacheitempath := uuid2CachePath(uuid)
	cacheitemfile := path.Join(cacheitempath, uuid+".data")

	itempath := uuid2Path(uuid)
	itemfile := path.Join(itempath, uuid+".data")

	// a pinned cache dir holds the data file of a copy node (see
	// Node.Delete); a download must not replace it
	if cache.Pinned(uuid) {
		return fmt.Errorf("(%s) cache directory %s is pinned for a copy node, not replacing %s", funcName, cacheitempath, cacheitemfile)
	}

	in, err := os.Open(filename)
	if err != nil {
		logger.Errorf("(%s) Cannot open file %s for reading [%s]", funcName, filename, err.Error())
		return
	}
	in.Close()

	//logger.Infof("(FMOpen-> handleDataFile) cacheFile: %s, itemfile: %s", cacheitemfile, itemfile)

	// create cache dir path
	err = os.MkdirAll(cacheitempath, 0700)
	if err != nil {
		logger.Errorf("(%s) Unable to create cache path for item %s [%s], %s", funcName, cacheitemfile, cacheitempath, err.Error())
		return
	}
	//logger.Infof("(FMOpen-> handleDataFile) created cache path ")

	err = os.MkdirAll(itempath, 0700)
	if err != nil {
		logger.Errorf("(%s) Unable to create path for item %s [%s], %s", funcName, itemfile, itempath, err.Error())
		return
	}

	//logger.Infof("(FMOpen-> handleDataFile) created item path ")

	// create a handle for the cache item here
	err = os.Rename(filename, cacheitemfile) // move the tmpfile into the correct cache path
	if err != nil {
		logger.Infof("(%s) moving tmpfile (%s) to new path (%s) failed: %s", funcName, filename, cacheitemfile, err.Error())
		return
	}
	//logger.Infof("(FMOpen-> handleDataFile) past create local Cache file for uuid: %s at Path: %s [Err: %s]", funcName, uuid, cacheitempath, err.Error())

	// add sym link from cacheItemPath to itemPath
	err = os.Symlink(cacheitemfile, itemfile)
	if err != nil {
		// log.Fatalf("(%s) Unable to create symlink from %s to %s, %s", funcName, cacheitemfile, itemfile, err.Error())
		log.Printf("(%s) Unable to create symlink from %s to %s, %s", funcName, cacheitemfile, itemfile, err.Error())
		// return
	}
	//logger.Infof("(FMOpen-> handleDataFile) created symlink")

	return nil
}

// // Transitlock - lock the mutex controlling access to the Transitlock
// func (node *Node) TransitMapLock() {
// 	TransitMapMutex.Lock()
// 	defer TransitMapMutex.Unlock()

// 	TransitMap[node.Id] = true
// 	return
// }

// // TransitUnlock - unlock the mutex controlling access to the Transitlock
// func (node *Node) TransitMapUnlock() {
// 	TransitMapMutex.Lock()
// 	defer TransitMapMutex.Unlock()

// 	delete(TransitMap, node.Id)
// 	return
// }

// CheckTransit - return true if Node is currently being uploaded to an external Location
func (node *Node) CheckTransit() (locked bool) {
	_, locked = conf.TransitMap[node.Id]
	return
}

// SetInTransit - return true if Node is currently being uploaded to an external Location
func (node *Node) SetInTransit() {

	conf.TransitMap[node.Id] = struct{}{}

	return
}

// UnSetInTransitLocked - return true if Node is currently being uploaded to an external Location
func (node *Node) UnSetInTransitLocked() {
	TransitMapMutex.Lock()
	defer TransitMapMutex.Unlock()

	delete(conf.TransitMap, node.Id)
	return
}

// s3Env returns the environment for the boto3 scripts: the server's own
// environment plus the credentials of location. An entry must be NAME=value
// with nothing around the "=", or boto3 does not see it.
func s3Env(location *conf.LocationConfig) []string {
	return append(os.Environ(),
		"AWS_ACCESS_KEY_ID="+location.AuthKey,
		"AWS_SECRET_ACCESS_KEY="+location.SecretKey)
}
