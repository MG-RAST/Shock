package node

import (
	"archive/zip"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/option"

	"cloud.google.com/go/storage"

	"github.com/Azure/azure-storage-blob-go/azblob"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/archive"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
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

// FMOpen drop in replacement for os.Open that attempts to download files from locations stored in MongoDB

func GetFileHandle(filepath string) (f *os.File, err error) {

	// Function name - shorthand
	fn := "GetFileHandle"

	// Check if node is in transit
	// if in transit wait until not in transit and open and return file handle
	// else check if file is there
	// if file is there return file handle
	// else set in transit and retrieve file
	// remove transit lock and open and return file handle

	// extract UUID from path(should be path2UUID function really)
	// extended functionally compared to FMOpen, open indices as well
	// determine node ID based on path
	// ${node_dir}/${subset_or_data_file}/idx/${index_file}

	// get node id from path: 6090b071-424a-465b-8443-fc1d881a8082
	re := regexp.MustCompile(`(\w{8}-\w{4}-\w{4}-\w{4}-\w{12})`)
	match := re.FindAllString(filepath, -1)

	if match == nil {
		err = fmt.Errorf("(%s) Can not devine node id from path: %s", fn, filepath)
		return
	}

	uuid := match[0]
	nodeInstance, lerr := loadNode(uuid)

	if lerr != nil {
		err = fmt.Errorf("(%s) cannot load node %s for %s: %s", fn, uuid, filepath, lerr.Error())
		logger.Errorf("%s", err.Error())
		return
	}

	logger.Errorf("(%s) Trying to open file for %s (%s) [logger]", fn, uuid, filepath)
	// 1. Check if node is in transit , if not return

	// try to read file from disk

	f, err = os.Open(filepath) // this will also open a sym link from the cache location

	// if file is present check if in transit - wait till transit done and return
	// else set in transit and retrieve file from location
	if err == nil {
		logger.Errorf("(%s) No error opening file %s [logger]", fn, uuid)
		if !nodeInstance.CheckTransit() {

			logger.Errorf("(%s) File for %s present and not in transit [logger]", fn, uuid)
			return f, err
		} else {
			logger.Errorf("(%s) File in transit - check in transit loop  %s  [logger]", fn, uuid)
			for true {

				if !nodeInstance.CheckTransit() {
					logger.Errorf("(%s) Checking transit [1]: %s not in transit any more [logger]", fn, uuid)
					f, err = os.Open(filepath)

					// check if we encounter an error
					if err != nil {
						err = fmt.Errorf("(FMOpen) error opening file %s, after transit done: %s [logger]", filepath, err.Error())
						return
					} else {
						return
					}
				}

				logger.Errorf("(%s) Checking transit [1]: sleep for 10s (%s) [logger]", fn, uuid)
				time.Sleep(10 * time.Second)
			}
		}
	} else {
		// file not found or not in transit
		logger.Errorf("(%s) Error opening file %s: %v [logger]", fn, uuid, err)

		if nodeInstance.SetInTransit() {
			logger.Errorf("(%s) File for  %s  not found and not in transit - setting in transit [logger]", fn, uuid)
			defer nodeInstance.UnSetInTransitLocked() // this is locked internally

		} else {

			logger.Errorf("(%s) File for  %s  already in transit - someone was faster [logger]", fn, uuid)

			for true {

				if !nodeInstance.CheckTransit() {
					logger.Errorf("(%s) Checking transit [2]: %s not in transit any more [logger]", fn, uuid)
					f, err = os.Open(filepath)

					// check if we encounter an error
					if err != nil {
						err = fmt.Errorf("(FMOpen) error opening file %s, after transit done: %s [logger]", filepath, err.Error())
						return
					} else {
						return
					}
				}

				logger.Errorf("(%s) Checking transit [2]: sleep for 10s (%s) [logger]", fn, uuid)
				time.Sleep(10 * time.Second)
			}

		}

	}

	// get file from location
	logger.Errorf("(%s) Retrieve %s from external source [logger]", fn, uuid)

	log.Printf("(%s) No file in %s [log]", fn, filepath)
	logger.Errorf("(%s) No file in %s [logger]", fn, filepath)

	// update cache LRU info
	logger.Errorf("(%s) Updating cache for %s [logger]", fn, uuid)
	cache.Touch(uuid)

	// a pinned cache dir holds another node's data file: a download would overwrite it in place
	if err = refusePinnedDownload(fn, uuid, filepath); err != nil {
		return
	}

	// create the directory infrastructure for node and index
	err = nodeInstance.Mkdir()
	if err != nil {
		logger.Errorf("(%s) Can not create directory for %s", fn, uuid)
		return
	}

	success := false

	log.Printf("(FMOpen) No file for %s , checking locations [log]", uuid)
	logger.Errorf("(FMOpen) No file for %s , checking locations [logger]", uuid)

LocationLoop:
	for _, location := range nodeInstance.Locations {

		log.Printf("(FMOpen) [%s] Checking for location %s [log]\n", uuid, location.ID)
		logger.Errorf("(%s) [%s] Checking for location %s [logger]\n", fn, uuid, location.ID)
		locationConfig, ok := conf.LocationsMap[location.ID]
		if !ok {
			err = fmt.Errorf("(%s) [%s] location unknown %s", fn, uuid, location.ID)
			logger.Errorf("(%s) %v [logger]", fn, err)
			// return
		} else {

			var md5sum string
			begin := time.Now()

			// below are the location types that will allow streaming download, there are also batch
			// download location types that are handled by external scripts
			switch locationConfig.Type {
			case "S3":
				// err, md5sum = S3Download(uuid, nodeInstance, locationConfig)
				logger.Errorf("(%s) Starting S3Import for %s [%v] [logger]", fn, uuid, begin)
				err, md5sum = S3Import(uuid, nodeInstance, locationConfig, filepath)

			case "Azure":
				err, md5sum = AzureDownload(uuid, nodeInstance, locationConfig)

			case "Shock":
				// this should be expanded to handle Shock servers sharing the same Mongo instance
				logger.Errorf("(%s) Starting ShockDownload for %s [%v] [logger]", fn, uuid, begin)
				// err, md5sum = ShockDownload(uuid, nodeInstance, locationConfig)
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

			if md5sum != "" {
				if md5sum != nodeMd5 {
					logger.Errorf("(FMOpen) %s download returned: %s", locationConfig.Type, err.Error())
					continue LocationLoop
				}
			} else {
				log.Printf("Missing md5sum, continue without verification\n")
			}

			success = true
			duration := time.Now().Sub(begin)
			logger.Infof("(FMOpen) %s downloaded, UUID: %s, duration: %d, size:%d", locationConfig.Type, uuid, int(duration.Seconds()), int(nodeInstance.File.Size))
			// exit the loop
			break LocationLoop
		}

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

	// notify the Cache of the new local file
	cache.Add(uuid, nodeInstance.File.Size)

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

func FMOpen(filepath string) (f *os.File, err error) {

	// Function name - shorthand
	fn := "FMOpen"

	// Check if node is in transit
	// if in transit wait until not in transit and open and return file handle
	// else check if file is there
	// if file is there return file handle
	// else set in transit and retrieve file
	// remove transit lock and open and return file handle

	// extract UUID from path(should be path2UUID function really)
	ext := path.Ext(filepath)                     // identify extension
	filename := strings.TrimSuffix(filepath, ext) // find filename
	uuid := path.Base(filename)                   // implement basename cmd
	nodeInstance, lerr := loadNode(uuid)

	if lerr != nil {
		// e.g. the source node of a copy is gone; there is nothing to check transit or download for
		err = fmt.Errorf("(%s) cannot load node %s for %s: %s", fn, uuid, filepath, lerr.Error())
		logger.Errorf("%s", err.Error())
		return
	}

	logger.Errorf("(%s) Trying to open file for %s (%s) [logger]", fn, uuid, filepath)
	// 1. Check if node is in transit , if not return

	// try to read file from disk

	f, err = os.Open(filepath) // this will also open a sym link from the cache location

	// if file is present check if in transit - wait till transit done and return
	// else set in transit and retrieve file from location
	if err == nil {
		logger.Errorf("(%s) No error opening file %s [logger]", fn, uuid)
		cache.Touch(uuid) // before the transit check: an eviction holding the transit map sees this access
		if !nodeInstance.CheckTransit() {
			// the file can have been evicted between the open and the transit check; then fetch it again
			if _, err = os.Stat(filepath); err == nil {
				logger.Errorf("(%s) File for %s present and not in transit [logger]", fn, uuid)
				return f, err
			}
			f.Close()
			f = nil
		} else {
			logger.Errorf("(%s) File in transit - check in transit loop  %s  [logger]", fn, uuid)
			for true {

				if !nodeInstance.CheckTransit() {
					logger.Errorf("(%s) Checking transit [1]: %s not in transit any more [logger]", fn, uuid)
					f, err = os.Open(filepath)

					// check if we encounter an error
					if err != nil {
						err = fmt.Errorf("(FMOpen) error opening file %s, after transit done: %s [logger]", filepath, err.Error())
						return
					} else {
						return
					}
				}

				logger.Errorf("(%s) Checking transit [1]: sleep for 10s (%s) [logger]", fn, uuid)
				time.Sleep(10 * time.Second)
			}
		}
	}
	if err != nil {
		// file not found or not in transit
		logger.Errorf("(%s) Error opening file %s: %v [logger]", fn, uuid, err)

		if nodeInstance.SetInTransit() {
			logger.Errorf("(%s) File for  %s  not found and not in transit - setting in transit [logger]", fn, uuid)
			defer nodeInstance.UnSetInTransitLocked() // this is locked internally

		} else {

			logger.Errorf("(%s) File for  %s  already in transit - someone was faster [logger]", fn, uuid)

			for true {

				if !nodeInstance.CheckTransit() {
					logger.Errorf("(%s) Checking transit [2]: %s not in transit any more [logger]", fn, uuid)
					f, err = os.Open(filepath)

					// check if we encounter an error
					if err != nil {
						err = fmt.Errorf("(FMOpen) error opening file %s, after transit done: %s [logger]", filepath, err.Error())
						return
					} else {
						return
					}
				}

				logger.Errorf("(%s) Checking transit [2]: sleep for 10s (%s) [logger]", fn, uuid)
				time.Sleep(10 * time.Second)
			}

		}

	}

	// get file from location
	logger.Errorf("(%s) Retrieve %s from external source [logger]", fn, uuid)

	log.Printf("(%s) No file in %s [log]", fn, filepath)
	logger.Errorf("(%s) No file in %s [logger]", fn, filepath)

	// update cache LRU info
	logger.Errorf("(%s) Updating cache for %s [logger]", fn, uuid)
	cache.Touch(uuid)

	// a pinned cache dir holds another node's data file: a download would overwrite it in place
	if err = refusePinnedDownload(fn, uuid, filepath); err != nil {
		return
	}

	// create the directory infrastructure for node and index
	err = nodeInstance.Mkdir()
	if err != nil {
		logger.Errorf("(%s) Can not create directory for %s", fn, uuid)
		return
	}

	success := false

	log.Printf("(FMOpen) No file for %s , checking locations [log]", uuid)
	logger.Errorf("(FMOpen) No file for %s , checking locations [logger]", uuid)

LocationLoop:
	for _, location := range nodeInstance.Locations {

		log.Printf("(FMOpen) [%s] Checking for location %s [log]\n", uuid, location.ID)
		logger.Errorf("(%s) [%s] Checking for location %s [logger]\n", fn, uuid, location.ID)
		locationConfig, ok := conf.LocationsMap[location.ID]
		if !ok {
			err = fmt.Errorf("(%s) [%s] location unknown %s", fn, uuid, location.ID)
			logger.Errorf("(%s) %v [logger]", fn, err)
			// return
		} else {

			var md5sum string
			begin := time.Now()

			// below are the location types that will allow streaming download, there are also batch
			// download location types that are handled by external scripts
			switch locationConfig.Type {
			case "S3":
				// err, md5sum = S3Download(uuid, nodeInstance, locationConfig)
				logger.Errorf("(%s) Starting S3Import for %s [%v] [logger]", fn, uuid, begin)
				err, md5sum = S3Import(uuid, nodeInstance, locationConfig, filepath)

			case "Azure":
				err, md5sum = AzureDownload(uuid, nodeInstance, locationConfig)

			case "Shock":
				// this should be expanded to handle Shock servers sharing the same Mongo instance
				logger.Errorf("(%s) Starting ShockDownload for %s [%v] [logger]", fn, uuid, begin)
				// err, md5sum = ShockDownload(uuid, nodeInstance, locationConfig)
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

			if md5sum != "" {
				if md5sum != nodeMd5 {
					logger.Errorf("(FMOpen) %s download returned: %s", locationConfig.Type, err.Error())
					continue LocationLoop
				}
			} else {
				log.Printf("Missing md5sum, continue without verification\n")
			}

			success = true
			duration := time.Now().Sub(begin)
			logger.Infof("(FMOpen) %s downloaded, UUID: %s, duration: %d, size:%d", locationConfig.Type, uuid, int(duration.Seconds()), int(nodeInstance.File.Size))
			// exit the loop
			break LocationLoop
		}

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

	// notify the Cache of the new local file
	cache.Add(uuid, nodeInstance.File.Size)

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

// S3Download download a file and its indices from an S3 source
func S3Download(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	itemkey := fmt.Sprintf("%s.data", uuid)
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		err = fmt.Errorf("(S3Download)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	// return error if file not found in S3bucket
	//fmt.Printf("(S3Download) attempting download, UUID: %s, nodeID: %s from: %s\n", uuid, nodeInstance.Id, location.URL)

	Bucket := location.Bucket
	logger.Debug(1, "(S3Download) attempting download, UUID: %s, nodeID: %s, Bucket:%s", uuid, nodeInstance.Id, Bucket)

	//logger.Infof("(S3Download) attempting download, UUID: %s, nodeID: %s, Bucket:%s", uuid, nodeInstance.Id, Bucket)

	// 2) Create an AWS session
	s3Config := &aws.Config{
		Credentials: credentials.NewStaticCredentials(location.AuthKey, location.SecretKey, ""),
		Endpoint:    aws.String(location.URL),
		Region:      aws.String(location.Region),

		//DisableSSL:       aws.Bool(true),
		S3ForcePathStyle: aws.Bool(true),
	}
	//logger.Infof("(S3Download) creating S3 session failed with Endpoint: %s, Region: %s, Bucket: %s, Authkey: %s, SessionKey: %s ",
	//	location.URL, location.Region, location.Bucket, location.AuthKey, location.SecretKey)

	sess, err := session.NewSession(s3Config)
	if err != nil {
		logger.Errorf("(S3Download) creating S3 session failed with Endpoint: %s, Region: %s, Bucket: %s, Authkey: %s, SessionKey: %s (err: %s)",
			location.URL, location.Region, location.Bucket, location.AuthKey, location.SecretKey, err.Error())
		return
	}

	//logger.Infof("(S3Download) Session established")

	// 3) Create a new AWS S3 downloader
	downloader := s3manager.NewDownloader(sess)

	_, err = downloader.Download(tmpfile,
		&s3.GetObjectInput{
			Bucket: aws.String(Bucket),
			Key:    aws.String(itemkey),
		})

	//logger.Infof("(S3Download) downloaded %d Bytes for %s into %s", numBytes, itemkey, tmpfile.Name())

	if err != nil {
		err = fmt.Errorf("(S3Download) Unable to download item %q for %s, %s", itemkey, uuid, err.Error())
		//	logger.Infof("(S3Download) Unable to download item %q for %s, %s", itemkey, uuid, err.Error())

		return
	}

	//var dst io.Writer
	md5h := md5.New()

	_, err = io.Copy(md5h, tmpfile)
	if err != nil {
		// md5 checksum creation did not work
		return
	}
	//	tmpfile.Close()

	//logger.Infof("(S3Download) md5checked %d Bytes for %s", newNumBytes, itemkey)

	md5sum = fmt.Sprintf("%x", md5h.Sum(nil))

	//logger.Infof("(S3Download) MD5 for %s, %s", itemkey, md5sum)

	tmpFileName := tmpfile.Name()
	functionName := "S3Download"
	err = handleDataFile(tmpFileName, uuid, functionName)
	if err != nil {
		logger.Debug(3, "(S3Download) error moving directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}
	tmpfile.Close()

	//index bits now
	tmpfile, err = ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		err = fmt.Errorf("(S3Download) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	_, err = downloader.Download(tmpfile,
		&s3.GetObjectInput{
			Bucket: aws.String(Bucket),
			Key:    aws.String(indexfile),
		})

	if err != nil {
		// check if S3 tells us there is no file
		if strings.HasPrefix(err.Error(), "NoSuchKey") {
			// we did not find an index
			//	logger.Infof("no index for %s", uuid)
			err = nil
			return
		}
		err = fmt.Errorf("(S3Download) Unable to download item %q for %s, %s", indexfile, uuid, err.Error())
		return
	}
	//logger.Infof("Downloaded: %s (%d Bytes) \n", file.Name(), numBytes)
	err = handleIdxZipFile(tmpfile, uuid, "S3Download")
	if err != nil {
		logger.Debug(3, "(S3Download) error moving index directory structure and symkink into place for : %s [Err: %s]", uuid, err.Error())
		return
	}
	tmpfile.Close()
	return
}

// S3Download download a file and its indices from an S3 source
func S3Import(uuid string, nodeInstance *Node, location *conf.LocationConfig, filepath string) (err error, md5sum string) {

	functionName := "S3Import"

	log.Printf("(%s) Downloading %s\n", functionName, uuid)
	baseArgString := fmt.Sprintf("shockS3 --bucket=%s import %s",
		location.Bucket, uuid)

	args := strings.Fields(baseArgString)
	cmd := exec.Command(args[0], args[1:]...)

	lock_file := conf.PATH_CACHE + "/" + uuid + ".s3.import"
	_, lock_err := os.Stat(lock_file)

	// if lockfile wait till removed and verify what the other import left, otherwise create and proceed with import
	if lock_err == nil {

		counter := 0
		waited_too_long := false
		for {
			_, lock_err = os.Stat(lock_file)

			if counter >= s3ImportLockWaits {
				log.Printf("(S3Import) [%v] reached max wait %v [%v]\n", uuid, counter, waited_too_long)
				waited_too_long = true
			}

			if os.IsNotExist(lock_err) || waited_too_long {
				log.Printf("(S3Import) [%v] either no lock file [%v] or waited too long [%v]\n", uuid, lock_err, waited_too_long)
				break
			} else {
				log.Printf("(S3Import) [%v] Waiting for %v", uuid, s3ImportLockInterval)
				time.Sleep(s3ImportLockInterval)
				counter = counter + 1
			}

		}

		if !os.IsNotExist(lock_err) {
			err = fmt.Errorf("(%s) [%s] another import holds %s (waited %v)", functionName, uuid, lock_file, time.Duration(counter)*s3ImportLockInterval)
			log.Printf("%s\n", err.Error())
			return
		}
		// the other import is done; its result is checked like our own (FMOpen compares the md5)
		return s3ImportMD5(functionName, uuid, filepath)
	}

	lf, err := os.Create(lock_file)
	lf.Close()
	if err != nil {
		return
	} else {
		log.Printf("(%s) [%s] Creating lock file %s\n", functionName, uuid, lock_file)
	}

	log.Printf("(%s) [%s] Command: %s\n", functionName, uuid, cmd)
	// passing parameters to external program via ENV variables, see https://boto3.amazonaws.com/v1/documentation/api/latest/guide/configuration.html
	// this is more secure than cmd-line
	envS3Access := fmt.Sprintf("S3_ACCESS_KEY=%s", location.AuthKey)
	envS3Secret := fmt.Sprintf("S3_SECRET_KEY=%s", location.SecretKey)
	envS3URL := fmt.Sprintf("S3_ENDPOINT_URL=%s", location.URL)
	envShockData := fmt.Sprintf("SHOCK_DATA_DIR=%s", conf.PATH_DATA)
	envShockCache := fmt.Sprintf("SHOCK_CACHE_DIR=%s", conf.PATH_CACHE)
	newEnv := append(os.Environ(), envS3Access, envS3Secret, envS3URL, envShockData, envShockCache)
	cmd.Env = newEnv

	// run and capture the output

	logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
	out, err := cmd.Output()
	log.Printf("(%s) Output:%s\n", functionName, out)

	if err != nil {
		logger.Debug(1, "(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err)
		log.Printf("(%s) [%s] Error: %s\n", functionName, uuid, err)
		//fmt.Printf("(%s) cmd.Run(%s) failed with %s\n", functionName, cmd, err.Error())
		// remove lock file
		os.Remove(lock_file)
		return
	}

	logger.Debug(1, "(%s) Status: %s\n", functionName, out)

	//md5sum = fmt.Sprintf("%s", string(out))

	// md5 command

	err = os.Remove(lock_file)

	if err != nil {
		log.Printf("(%s) Error %v removing lock file %v\n", functionName, err, lock_file)
	}
	return s3ImportMD5(functionName, uuid, filepath)
}

// how long S3Import waits for another import's lock file (variables for the tests)
var (
	s3ImportLockInterval = 300 * time.Second
	s3ImportLockWaits    = 5
)

// s3ImportMD5 computes the md5 of the imported file; an error if there is none
func s3ImportMD5(functionName string, uuid string, filepath string) (err error, md5sum string) {
	cmd := exec.Command("md5sum", filepath)
	out, err := cmd.Output()
	if err != nil {
		log.Printf("(%s) Error compute md5 sum for %s : %v", functionName, uuid, err)
		log.Printf("(%s) Command %s", functionName, cmd)
	}
	re := regexp.MustCompile(`^([^\s]+)`)
	match := re.FindAll([]byte(out), -1)

	// md5sum, _ = regexp.MatchString(`, out)
	if len(match) == 0 || len(match[0]) < 32 {
		err = fmt.Errorf("(%s) no md5 sum for %s (%s): output %q", functionName, uuid, filepath, out)
		log.Printf("%s\n", err.Error())
		return
	}
	md5sum = strings.TrimRight(string(match[0][0:32]), "\r\n")
	log.Printf("(%s) md5 for %s: %s (%s)\n", functionName, uuid, out, err)
	log.Printf("(%s) md5 command: %s\n", functionName, cmd)

	// remove lock file

	return nil, md5sum
}

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************
//  ************************ ************************ ************************ ************************ ************************ ************************ ************************ ************************

// AzureDownload support for downloading off https://github.com/daos-stack
func AzureDownload(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	itemkey := fmt.Sprintf("%s.data", uuid)
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		err = fmt.Errorf("(GCloudStoreDownload)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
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
		err = fmt.Errorf("(GCloudStoreDownload) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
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
		err = fmt.Errorf("(GCloudStoreDownload)  cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	// GCS specific part
	ctx := context.Background()
	client, err := storage.NewClient(ctx, option.WithAPIKey(location.SecretKey))
	if err != nil {
		err = fmt.Errorf("(GCloudStoreDownload)Failed to create GCloud client: %s", err)
		return
	}

	//  a Bucket handle
	bucket := client.Bucket(location.Bucket)

	//	a handle for our file
	obj := bucket.Object(itemkey)

	// read an object
	reader, err := obj.NewReader(ctx)
	if err != nil {
		err = fmt.Errorf("(GCloudStoreDownload)  blob not found: %s [Err: %s]", uuid, err.Error())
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
		err = fmt.Errorf("(GCloudStoreDownload) cannot create temporary file: %s [Err: %s]", uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	//	a handle for our file
	obj = bucket.Object(indexfile)

	// read an object
	reader, err = obj.NewReader(ctx)
	if err != nil {
		err = fmt.Errorf("(GCloudStoreDownload) blob not found: %s [Err: %s]", indexfile, err.Error())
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

// ShockDownload download a file from a Shock server
func ShockDownload(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	// Shorthand for print statements
	fn := "ShockDownload"

	itemkey := fmt.Sprintf("%s.data", uuid)
	indexfile := fmt.Sprintf("%s.idx.zip", uuid) // the zipped contents of the idx directory in S3

	tmpfile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		log.Fatalf("(%s)  cannot create temporary file: %s [Err: %s]", fn, uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	var dst io.Writer
	md5h := md5.New()
	dst = io.MultiWriter(tmpfile, md5h)

	// a transport helps with proxies, TLS configuration, keep-alives, compression, and other settings
	transport := &http.Transport{
		MaxIdleConns:       10,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: false,
	}
	client := &http.Client{Transport: transport}

	// we expect the form "authorization: mgrast 12345678A123456789012345" the auth has to make sense for the remote Shock instance
	authkey := fmt.Sprintf("%s", location.AuthKey)

	url := fmt.Sprintf("%s/%s?download", location.URL, uuid)

	// create a request to enable adding auth to header

	request, err := http.NewRequest("GET", url, nil)
	// ...
	request.Header.Add("authorization", authkey)

	log.Printf("(%s) Request %s", fn, url)
	resp, err := client.Do(request)

	// For control over proxies, TLS configuration, keep-alives, compression, and other settings, create a Transport:

	// tr := &http.Transport{
	// 	MaxIdleConns:       10,
	// 	IdleConnTimeout:    30 * time.Second,
	// 	DisableCompression: true,
	// }
	// client := &http.Client{Transport: tr}
	// resp, err := client.Get("https://example.com")

	// Get the data

	if err != nil {
		return
	}
	defer resp.Body.Close()

	// Check server response
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("(%s) bad status: %s", fn, resp.Status)
		return
	} else {
		log.Printf("(%s) Request status: %v", fn, resp.Status)
	}

	// Writer the body to file
	_, err = io.Copy(dst, resp.Body)
	if err != nil {
		log.Fatalf("(%s) Unable to download item %q for %s, %v", fn, itemkey, uuid, err)
		return
	}

	md5sum = fmt.Sprintf("%x", md5h.Sum(nil))

	log.Printf("(%s) moving file in place [%s]", fn, tmpfile.Name)
	err = handleDataFile(tmpfile.Name(), uuid, "ShockDownload")
	if err != nil {
		logger.Debug(3, "(%s) error moving directory structure and symkink into place for : %s [Err: %s]", fn, uuid, err.Error())
		return
	}
	// end of SHOCK specific part

	// now download the indices
	tmpfile.Close()

	// SKIP INDEX - not supported
	return

	tmpfile, err = ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		log.Fatalf("(%s) cannot create temporary file: %s [Err: %s]", fn, uuid, err.Error())
		return
	}
	defer tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	url = fmt.Sprintf("%s/%s.?download", location.URL, indexfile)

	// Get the data
	resp, err = http.Get(url)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	// Check server response
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("bad status: %s", resp.Status)
		return
	}

	// Writer the body to file
	_, err = io.Copy(tmpfile, resp.Body)
	if err != nil {
		logger.Debug(1, "(%s) Unable to download item %q for %s, %v", fn, indexfile, indexfile, err)
		return
	}
	// unzip the index file
	err = handleIdxZipFile(tmpfile, uuid, "ShockDownload")
	if err != nil {
		logger.Debug(3, "(%s) error moving index directory structures and symkink into place for : %s [Err: %s]", fn, uuid, err.Error())
		return
	}

	return
}

// ShockDownload download a file from a Shock server
func ShockImport(uuid string, nodeInstance *Node, location *conf.LocationConfig) (err error, md5sum string) {

	// Shorthand for print statements
	fn := "ShockImport"

	if uuid == "" || nodeInstance == nil {
		logger.Errorf("(%s) FATAL: Missing uuid or node refenerence", fn)
		err = fmt.Errorf("(%s) Missing uuid or node refenerence", fn)
		return
	}

	// temporary dest for zip file
	tmpNodeFile, err := ioutil.TempFile(conf.PATH_CACHE, "")
	if err != nil {
		err = fmt.Errorf("(%s) cannot create temporary file: %s [Err: %s]", fn, uuid, err.Error())
		return
	}
	defer tmpNodeFile.Close()
	defer os.Remove(tmpNodeFile.Name())

	// a transport helps with proxies, TLS configuration, keep-alives, compression, and other settings
	transport := &http.Transport{
		MaxIdleConns:       10,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: false,
	}
	client := &http.Client{Transport: transport}

	// we expect the form "authorization: mgrast 12345678A123456789012345" the auth has to make sense for the remote Shock instance
	authkey := fmt.Sprintf("%s", location.AuthKey)

	url := fmt.Sprintf("%s/%s?export", location.URL, uuid)

	// create a request to enable adding auth to header
	request, err := http.NewRequest("GET", url, nil)
	request.Header.Add("authorization", authkey)

	log.Printf("(%s) Request %s", fn, url)
	resp, err := client.Do(request)

	if err != nil {
		logger.Errorf("(%s) Request error for %s: %v", fn, uuid, err)
		return
	}
	defer resp.Body.Close()

	// Check server response
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("(%s) bad status for %s: %s", fn, uuid, resp.Status)
		return
	} else {
		// log.Printf("(%s) Request status (%s): %v", fn, uuid, resp.Status)
		// logger.Errorf("(%s) Request status (%s): %v", fn, uuid, resp.Status)
	}

	// Writer the body to temp file
	_, err = io.Copy(tmpNodeFile, resp.Body)
	if err != nil {
		logger.Errorf("(%s) Unable to download archive for %s, %v", fn, uuid, err)
		err = fmt.Errorf("(%s) Unable to download archive for %s, %v", fn, uuid, err)
		return
	}

	// Open a zip archive for reading.
	zipReader, err := zip.OpenReader(tmpNodeFile.Name())
	if err != nil {
		return
	}
	defer zipReader.Close()

	// Create dir path
	re := regexp.MustCompile(`^(?P<1>\w{2})(?P<2>\w{2})(\w{2})\w{2}`)
	match := re.FindAll([]byte(uuid), -1)
	relNodeDir := filepath.Join(string(match[0][0:2]), string(match[0][2:4]), string(match[0][4:6]), uuid)
	dataNodeDir := filepath.Join(conf.PATH_DATA, relNodeDir)
	cacheNodeDir := filepath.Join(conf.PATH_CACHE, relNodeDir)

	err = os.MkdirAll(filepath.Join(dataNodeDir, "idx"), 0775)
	err = os.MkdirAll(filepath.Join(cacheNodeDir, "idx"), 0775)

	// refuse the whole archive if any entry would land outside the node dir
	for _, f := range zipReader.File {
		if _, err = archive.EntryPath(dataNodeDir, f.Name); err != nil {
			return
		}
	}

	// Iterate through the files in the archive,
	// printing some of their contents.
	md5 := ""
	log.Printf("(%s) Host mode: %v", fn, conf.HOST_MODE)
	logger.Errorf("(%s) Host mode: %v", fn, conf.HOST_MODE)

	for _, f := range zipReader.File {

		if conf.HOST_MODE == "master" {

			dest, derr := os.Create(filepath.Join(dataNodeDir, f.Name))

			if derr != nil {
				return derr, md5
			}

			log.Printf("(%s) %s : extracting %s\n", fn, uuid, f.Name)
			zipFileContent, err := f.Open()
			if err != nil {
				dest.Close()
				return err, md5
			}

			_, err = io.Copy(dest, zipFileContent)
			if err != nil {
				zipFileContent.Close()
				dest.Close()
				return err, md5
			}
			zipFileContent.Close()
			dest.Close()
		} else {

			// import data into cache and link
			dest, derr := os.Create(filepath.Join(cacheNodeDir, f.Name))
			os.Symlink(filepath.Join(cacheNodeDir, f.Name), filepath.Join(dataNodeDir, f.Name))

			if derr != nil {
				return derr, md5
			}

			log.Printf("(%s) %s : extracting  %s \n", fn, uuid, f.Name)
			zipFileContent, err := f.Open()
			if err != nil {
				dest.Close()
				return err, md5
			}

			_, err = io.Copy(dest, zipFileContent)
			if err != nil {
				zipFileContent.Close()
				dest.Close()
				return err, md5
			}
			zipFileContent.Close()
			dest.Close()
		}
	}

	if err == nil && conf.HOST_MODE == "master" {
		localLoc := Location{}
		localLoc.ID, _ = os.Hostname()
		localLoc.Stored = true
		nodeInstance.AddLocation(localLoc)
		nodeInstance.Save()
	}

	return err, md5
}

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
			os.MkdirAll(fpath, os.ModePerm)
			continue
		}

		// Make File
		if err = os.MkdirAll(filepath.Dir(fpath), os.ModePerm); err != nil {
			return filenames, err
		}

		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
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

	// a new temp file in Shock's own temp dir (data_path/temp), not in local_paths: that is a list, and
	// importing users can write there
	file, err := ioutil.TempFile(conf.PATH_DATA+"/temp", indexfile+".")
	if err != nil {
		logger.Infof("(%s) attempting create index temp file in %s/temp: FAILED: %s", funcName, conf.PATH_DATA, err.Error())
		return
	}
	indextemppath := file.Name()
	defer os.Remove(indextemppath)
	defer file.Close()

	if _, err := io.Copy(file, fp); err != nil {
		logger.Debug(3, "(%s) error coipying file: %s [Err: %s]", funcName, indexfile, err.Error())
	}
	file.Close()

	_, err = Unzip(indextemppath, cacheindexpath) // unzip into idx folder
	if err != nil {
		// debug output
		err = fmt.Errorf("(%s) error decompressing d: %s", funcName, err.Error())
		return
	}
	// remove the zip file
	err = os.Remove(indextemppath)
	if err != nil {
		// debug output
		err = fmt.Errorf("(%s) error removing temp file d: %s", funcName, err.Error())
		return
	}

	// add sym link from cacheItemPath to itemPath
	err = os.Symlink(cacheindexpath+"/idx", indexpath+"/idx")
	if err != nil {
		log.Printf("(%s) ERROR Unable to create symlink from %s to %s, %s", funcName, cacheindexpath, indexpath, err.Error())
		return
	}

	return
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

	in, err := os.Open(filename)
	if err != nil {
		err = fmt.Errorf("(%s) Cannot open file %s for reading [%s]", funcName, filename, err.Error())
		return
	}
	defer in.Close()

	//logger.Infof("(FMOpen-> handleDataFile) cacheFile: %s, itemfile: %s", cacheitemfile, itemfile)

	// create cache dir path
	err = os.MkdirAll(cacheitempath, 0777)
	if err != nil {
		err = fmt.Errorf("(%s) Unable to create cache path for item %s [%s], %s", funcName, cacheitemfile, cacheitempath, err.Error())
		return
	}
	//logger.Infof("(FMOpen-> handleDataFile) created cache path ")

	err = os.MkdirAll(itempath, 0777)
	if err != nil {
		err = fmt.Errorf("(%s) Unable to create path for item %s [%s], %s", funcName, itemfile, itempath, err.Error())
		return
	}

	//logger.Infof("(FMOpen-> handleDataFile) created item path ")

	// create a handle for the cache item here
	file, err := os.Create(cacheitemfile)
	if err != nil {
		logger.Infof("(%s) attempting cache item file: %s FAILED", funcName, cacheitemfile)
		return
	}
	defer file.Close()

	//logger.Infof("(FMOpen-> handleDataFile) created cache file  ")

	_, err = io.Copy(file, in)
	//logger.Infof("(%s) copied %d Bytes", funcName, numBytes)

	if err != nil {
		logger.Debug(3, "(%s)  cannot create local Cache file for uuid: %s at Path: %s [Err: %s]", funcName, uuid, cacheitempath, err.Error())
		//	logger.Infof("(%s)  cannot create local Cache file for uuid: %s at Path: %s [Err: %s]", funcName, uuid, cacheitempath, err.Error())

		return
	}

	//logger.Infof("(FMOpen-> handleDataFile) past create local Cache file for uuid: %s at Path: %s [Err: %s]", funcName, uuid, cacheitempath, err.Error())

	file.Close()
	in.Close()
	//logger.Infof("(FMOpen-> handleDataFile) closed file ")

	// add sym link from cacheItemPath to itemPath
	err = os.Symlink(cacheitemfile, itemfile)
	if err != nil {
		log.Printf("(%s) ERROR Unable to create symlink from %s to %s, %s", funcName, cacheitemfile, itemfile, err.Error())
		return
	}
	//logger.Infof("(FMOpen-> handleDataFile) created symlink")

	return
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
	TransitMapMutex.RLock()
	locked, found := node.checkTransit()
	TransitMapMutex.RUnlock()
	node.logTransit(locked, found)
	return locked
}

// checkTransit - CheckTransit for callers that already hold TransitMapMutex; no logging under the lock
func (node *Node) checkTransit() (locked bool, found bool) {
	val, found := conf.TransitMap[node.Id]
	return val, found
}

// logTransit logs the result of a transit check (called without holding TransitMapMutex)
func (node *Node) logTransit(locked bool, found bool) {
	logger.Errorf("(CheckTransit) %s ", node.Id)
	if !found {
		logger.Errorf("(CheckTransit) ERROR: %s not in TransitMap", node.Id)
	}
	logger.Errorf("(CheckTransit) %s = %v", node.Id, locked)
}

// SetInTransit - return true if Node is currently being uploaded to an external Location
func (node *Node) SetInTransit() (success bool) {
	TransitMapMutex.Lock()
	locked, found := node.checkTransit()
	if locked == true {
		success = false

	} else {
		conf.TransitMap[node.Id] = true
		success = true
	}
	TransitMapMutex.Unlock()
	node.logTransit(locked, found)

	return success
}

// UnSetInTransitLocked - return true if Node is currently being uploaded to an external Location
func (node *Node) UnSetInTransitLocked() {
	TransitMapMutex.Lock()
	defer TransitMapMutex.Unlock()
	delete(conf.TransitMap, node.Id)
	return
}
