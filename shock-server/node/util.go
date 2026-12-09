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

	nodeInstance, err := Load(uuid)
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

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		logger.Errorf("(%s) cannot create temporary file: %s [Err: %s]", functionName, uuid, err.Error())
		return
	}
	tmpfile.Close()
	defer os.Remove(tmpfile.Name()) // gone already once moved into place

	baseArgString := fmt.Sprintf("boto-s3-download.py --bucket=%s --region=%s --tmpfile=%s --s3endpoint=%s",
		location.Bucket, location.Region, tmpfile.Name(), location.URL)
	argString := fmt.Sprintf("%s --object=%s",
		baseArgString, itemkey)
	args := strings.Fields(argString)
	cmd := exec.Command(args[0], args[1:]...)

	// passing parameters to external program via ENV variables, see https://boto3.amazonaws.com/v1/documentation/api/latest/guide/configuration.html
	// this is more secure than cmd-line
	cmd.Env = s3Env(location)

	// run and capture the output
	out, err := cmd.Output()
	if err != nil {
		err = scriptErr(err)
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		//fmt.Printf("(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err.Error())
		return
	}

	//md5sum = fmt.Sprintf("%s", string(out))

	md5sum = string(out)
	md5sum = strings.TrimRight(md5sum, "\r\n")
	//fmt.Printf("node: %s DONE \n", itemkey)

	// move the bits into place
	err = handleDataFile(tmpfile.Name(), uuid, functionName)
	if err != nil {
		logger.Debug(3, "(%s) error moving directory structure and symkink into place for : %s [Err: %s]", functionName, uuid, err.Error())
		return
	}

	// IDX not implemented
	return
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

	argString := fmt.Sprintf("boto-s3-upload.py --bucket=%s --region=%s --filepath=%s --objectname=%s --s3endpoint=%s",
		location.Bucket, location.Region, filepath, itemkey, location.URL)
	args := strings.Fields(argString)
	cmd := exec.Command(args[0], args[1:]...)
	if kept != nil {
		cmd.ExtraFiles = []*os.File{kept}
	}

	// passing parameters to external program via ENV variables
	cmd.Env = s3Env(location)

	// run and capture the output
	out, err := cmd.Output()
	if err != nil {
		err = scriptErr(err)
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		return
	}

	// Parse the returned size
	sizeStr := strings.TrimRight(string(out), "\r\n")
	var uploadedSize int64
	_, err = fmt.Sscanf(sizeStr, "%d", &uploadedSize)
	if err != nil {
		logger.Debug(1, "(%s) failed to parse size from output: %s", functionName, sizeStr)
		return
	}

	// Verify by comparing sizes
	if uploadedSize == expectedSize {
		verified = true
		logger.Infof("(%s) successfully uploaded %s to %s (size: %d)", functionName, uuid, location.ID, uploadedSize)
	} else {
		logger.Errorf("(%s) size mismatch for %s: expected %d, got %d", functionName, uuid, expectedSize, uploadedSize)
	}

	return
}

// S3Verify verify a file exists in S3 and matches the node: its size and,
// where the ETag is the md5 of the object, its md5 (see s3Confirms)
func S3Verify(uuid string, node *Node, location *conf.LocationConfig) (verified bool) {
	functionName := "S3Verify"

	itemkey := fmt.Sprintf("%s.data", uuid)

	argString := fmt.Sprintf("boto-s3-upload.py --bucket=%s --region=%s --objectname=%s --s3endpoint=%s --verify-only",
		location.Bucket, location.Region, itemkey, location.URL)
	args := strings.Fields(argString)
	cmd := exec.Command(args[0], args[1:]...)

	// passing parameters to external program via ENV variables
	cmd.Env = s3Env(location)

	// run and capture the output
	out, err := cmd.Output()
	if err != nil {
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, scriptErr(err))
		return false
	}

	verified, why := s3Confirms(string(out), node.File.Size, node.File.Checksum["md5"])
	if verified {
		logger.Debug(2, "(%s) verified %s exists in %s (%s)", functionName, uuid, location.ID, strings.TrimSpace(string(out)))
	} else {
		logger.Errorf("(%s) %s not confirmed in %s: %s", functionName, uuid, location.ID, why)
	}

	return
}

// s3MD5ETag matches an ETag that is the md5 of the object (single-part
// upload); a multipart ETag ends in "-<parts>".
var s3MD5ETag = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// s3Confirms reports whether out, the output of boto-s3-upload.py
// --verify-only ("<size> <etag>", or only "<size>"), confirms an object of
// size bytes with the md5 md5sum; why says why not. The size must match. If
// the ETag is a plain md5 and the node has an md5 they must match too; a
// multipart ETag, no ETag or no md5 leave the check at the size.
func s3Confirms(out string, size int64, md5sum string) (ok bool, why string) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return false, "no output"
	}
	remoteSize, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return false, fmt.Sprintf("failed to parse size from output: %q", out)
	}
	if remoteSize != size {
		return false, fmt.Sprintf("size mismatch: expected %d, got %d", size, remoteSize)
	}
	if len(fields) > 1 && md5sum != "" && s3MD5ETag.MatchString(fields[1]) && !strings.EqualFold(fields[1], md5sum) {
		return false, fmt.Sprintf("md5 mismatch: expected %s, the ETag is %s", md5sum, fields[1])
	}
	return true, ""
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
