package node

import (
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
)

var (
	UploadQueue   chan string
	uploadManager *UploadManager
)

type UploadManager struct {
	workers int
}

// A release (auto_upload_release) refused for a transient reason (file or
// index lock, node in transit, node lock not obtained, object not confirmed)
// is tried again: the node is queued again after releaseRetryDelay, up to
// releaseAttempts attempts in all. Replaced in tests.
var (
	releaseRetryDelay = 5 * time.Minute
	releaseAttempts   = 3
)

// releaseTries holds the release attempts (m) and the pending retry timers
// of the nodes queued again by retryRelease. A node has an entry in m only
// while a retry of it is pending or queued: every attempt that does not end
// in a retry removes it (forgetRelease).
var releaseTries = struct {
	sync.Mutex
	m      map[string]int
	timers map[string]*time.Timer
}{m: map[string]int{}, timers: map[string]*time.Timer{}}

// lockUploadNode takes the node lock for processUpload; replaced in tests.
var lockUploadNode = func(id string) error { return locker.NodeLockMgr.LockNode(id) }

// retryRelease queues nodeId again after releaseRetryDelay unless it has had
// releaseAttempts attempts; why is logged. While a retry of the node is
// pending, further calls (the node was queued more than once) do nothing.
func retryRelease(nodeId string, why string) {
	releaseTries.Lock()
	defer releaseTries.Unlock()
	if releaseTries.timers[nodeId] != nil {
		return
	}
	tries := releaseTries.m[nodeId] + 1
	if tries >= releaseAttempts {
		delete(releaseTries.m, nodeId)
		logger.Infof("(UploadManager) data file of node %s not released after %d attempts: %s", nodeId, tries, why)
		return
	}
	releaseTries.m[nodeId] = tries
	logger.Infof("(UploadManager) data file of node %s not released (%s), trying again in %s", nodeId, why, releaseRetryDelay)
	var timer *time.Timer
	timer = time.AfterFunc(releaseRetryDelay, func() {
		releaseTries.Lock()
		defer releaseTries.Unlock()
		if releaseTries.timers[nodeId] != timer {
			return // cancelled
		}
		delete(releaseTries.timers, nodeId)
		if !QueueUpload(nodeId) {
			delete(releaseTries.m, nodeId)
		}
	})
	releaseTries.timers[nodeId] = timer
}

// forgetRelease drops the attempt count of nodeId unless a retry is pending.
func forgetRelease(nodeId string) {
	releaseTries.Lock()
	if releaseTries.timers[nodeId] == nil {
		delete(releaseTries.m, nodeId)
	}
	releaseTries.Unlock()
}

// release runs releaseLocalData on n and queues it again if the release was
// refused for a transient reason (retry).
func release(n *Node) (retry bool) {
	if _, retry = releaseLocalData(n); retry {
		retryRelease(n.Id, "file or index lock, node in transit, or object not confirmed")
	}
	return retry
}

// InitUploader initializes the upload worker pool
func InitUploader() {
	if !conf.AUTO_UPLOAD || conf.DEFAULT_LOCATION == "" {
		logger.Info("(InitUploader) Auto-upload disabled or no default location configured")
		return
	}

	// Validate that the default location exists
	if _, ok := conf.LocationsMap[conf.DEFAULT_LOCATION]; !ok {
		logger.Errorf("(InitUploader) Default location '%s' not found in Locations.yaml", conf.DEFAULT_LOCATION)
		return
	}

	workers := conf.UPLOAD_WORKERS
	if workers <= 0 {
		workers = 4
	}

	// Create buffered channel for upload queue
	UploadQueue = make(chan string, 1000)

	uploadManager = &UploadManager{
		workers: workers,
	}

	// Start worker goroutines
	for i := 0; i < workers; i++ {
		go uploadManager.worker(i)
	}

	logger.Infof("(InitUploader) UploadManager started with %d workers, target location: %s", workers, conf.DEFAULT_LOCATION)
}

// QueueUpload adds a node ID to the upload queue (non-blocking); it reports
// whether the node was queued
func QueueUpload(nodeId string) bool {
	if UploadQueue == nil {
		return false
	}

	select {
	case UploadQueue <- nodeId:
		logger.Debug(2, "(QueueUpload) Queued node %s for upload", nodeId)
		return true
	default:
		logger.Errorf("(QueueUpload) Upload queue full, dropping node %s", nodeId)
		return false
	}
}

// worker processes uploads from the queue
func (um *UploadManager) worker(id int) {
	logger.Debug(1, "(UploadManager) Worker %d started", id)

	for nodeId := range UploadQueue {
		um.processUpload(nodeId, id)
	}
}

// processUpload handles the actual upload of a node to S3
func (um *UploadManager) processUpload(nodeId string, workerId int) {
	logger.Debug(2, "(UploadManager) Worker %d processing node %s", workerId, nodeId)

	// an attempt that does not end in a retry is the node's last
	retry := false
	defer func() {
		if !retry {
			forgetRelease(nodeId)
		}
	}()

	// Lock the node
	err := lockUploadNode(nodeId)
	if err != nil {
		logger.Errorf("(UploadManager) Failed to lock node %s: %s", nodeId, err.Error())
		if conf.AUTO_UPLOAD_RELEASE {
			retry = true
			retryRelease(nodeId, "node lock: "+err.Error())
		}
		return
	}
	defer locker.NodeLockMgr.UnlockNode(nodeId)

	// Load the node
	node, err := Load(nodeId)
	if err != nil {
		logger.Errorf("(UploadManager) Failed to load node %s: %s", nodeId, err.Error())
		return
	}

	// Check if file exists
	if node.File.Size == 0 {
		logger.Debug(2, "(UploadManager) Node %s has no file, skipping", nodeId)
		return
	}

	// Check if already at the target location. The stored flag may have been
	// set through the locations API: without the object there the node is
	// uploaded like any other
	if node.storedAt(conf.DEFAULT_LOCATION) {
		loc, ok := conf.LocationsMap[conf.DEFAULT_LOCATION]
		if !ok || loc.Type != "S3" || s3Verify(nodeId, node, loc) {
			logger.Debug(2, "(UploadManager) Node %s already stored at %s, skipping upload", nodeId, conf.DEFAULT_LOCATION)
			retry = release(node)
			return
		}
		logger.Infof("(UploadManager) Node %s is marked stored at %s but the object could not be confirmed, uploading", nodeId, conf.DEFAULT_LOCATION)
	}

	// Get location config
	locationConfig, ok := conf.LocationsMap[conf.DEFAULT_LOCATION]
	if !ok {
		logger.Errorf("(UploadManager) Location %s not found", conf.DEFAULT_LOCATION)
		return
	}

	// Only handle S3 type locations for now
	if locationConfig.Type != "S3" {
		logger.Errorf("(UploadManager) Location type %s not supported for auto-upload", locationConfig.Type)
		return
	}

	// Perform the upload
	err, verified := s3Upload(nodeId, node, locationConfig)
	if err != nil {
		logger.Errorf("(UploadManager) Failed to upload node %s to %s: %s", nodeId, conf.DEFAULT_LOCATION, err.Error())
		return
	}

	if !verified {
		logger.Errorf("(UploadManager) Upload verification failed for node %s", nodeId)
		return
	}

	// Add location to node
	now := time.Now()
	newLocation := Location{
		ID:            conf.DEFAULT_LOCATION,
		Stored:        true,
		RequestedDate: &now,
	}

	err = node.AddLocation(newLocation)
	if err != nil {
		// the location exists (e.g. added with stored=false): mark it stored
		logger.Debug(2, "(UploadManager) AddLocation for node %s returned: %s", nodeId, err.Error())
		for i := range node.Locations {
			if node.Locations[i].ID == conf.DEFAULT_LOCATION {
				node.Locations[i].Stored = true
				node.Locations[i].RequestedDate = &now
			}
		}
	}

	// Save the node
	err = node.Save()
	if err != nil {
		logger.Errorf("(UploadManager) Failed to save node %s: %s", nodeId, err.Error())
		return
	}

	logger.Infof("(UploadManager) Successfully uploaded node %s to %s", nodeId, conf.DEFAULT_LOCATION)

	// verified and recorded: the local data file may become a cached copy
	retry = release(node)
}
