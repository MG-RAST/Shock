package node

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"gopkg.in/mgo.v2/bson"
)

const copyUUID = "7e5d1c2a-0b1f-4c3d-9e8f-123456789abc"

func TestPinCacheForTakeover(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	a := &Node{Id: testUUID}
	cacheDir, _ := cache.NodeDir(testUUID)
	os.MkdirAll(cacheDir, 0755)
	ioutil.WriteFile(filepath.Join(cacheDir, testUUID+".data"), []byte("x"), 0644)
	os.MkdirAll(getPath(copyUUID), 0755)
	moved := getPath(copyUUID) + "/" + copyUUID + ".data"

	pinned := func(f string) bool {
		t.Helper()
		p, _, err := a.pinCacheFor(f, moved)
		if err != nil {
			t.Fatalf("pinCacheFor(%s): %v", f, err)
		}
		return p
	}
	if pinned("") {
		t.Error("pinned without a data file")
	}
	// a regular data file does not need the cache dir
	ioutil.WriteFile(moved, []byte("x"), 0644)
	if pinned(moved) {
		t.Error("pinned for a regular file")
	}
	os.Remove(moved)
	// a symlink into another dir does not need this cache dir
	os.Symlink(filepath.Join(root, "elsewhere"), moved)
	if pinned(moved) {
		t.Error("pinned for a symlink elsewhere")
	}
	os.Remove(moved)
	// the data file a copy node will take over (os.Rename moves the symlink itself) points into this cache dir
	os.Symlink(filepath.Join(cacheDir, testUUID+".data"), moved)
	if !pinned(moved) {
		t.Fatal("takeover symlink not detected")
	}
	cache.CacheMap = map[string]*cache.Item{testUUID: {UUID: testUUID}}
	a.removeCacheDir() // RemoveNodeDir honours the pin
	if _, err := os.Stat(filepath.Join(cacheDir, testUUID+".data")); err != nil {
		t.Errorf("pinned cache dir removed: %v", err)
	}
	if b, err := ioutil.ReadFile(filepath.Join(cacheDir, testUUID+".pinned")); err != nil || string(b) != moved+"\n" {
		t.Errorf("pin marker %q, %v", b, err)
	}
}

func TestPinCacheForFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := tempPaths(t)
	defer os.RemoveAll(root)
	a := &Node{Id: testUUID}
	cacheDir, _ := cache.NodeDir(testUUID)
	os.MkdirAll(cacheDir, 0755)
	ioutil.WriteFile(filepath.Join(cacheDir, testUUID+".data"), []byte("x"), 0644)
	link := filepath.Join(root, "link.data")
	os.Symlink(filepath.Join(cacheDir, testUUID+".data"), link)
	os.Chmod(cacheDir, 0555)
	defer os.Chmod(cacheDir, 0755)
	if p, _, err := a.pinCacheFor(link, "/x"); err == nil || p {
		t.Errorf("pinCacheFor on a read-only cache dir = %v, %v; want an error", p, err)
	}
}

func TestDataFileRefQuery(t *testing.T) {
	q := dataFileRefQuery(testUUID)
	if ne, ok := q["id"].(bson.M); !ok || ne["$ne"] != testUUID {
		t.Errorf("id filter %v", q["id"])
	}
	fp, ok := q["file.path"].(bson.M)
	if !ok || len(fp) != 2 || fp["$gt"] != "" || fp["$regex"] != dataFileRefPattern(testUUID) {
		t.Fatalf("file.path filter %v", q["file.path"])
	}
	rx := regexp.MustCompile(dataFileRefPattern(testUUID)) // the pattern uses only syntax common to RE2 and PCRE
	for path, want := range map[string]bool{
		"/data/shock/data/60/90/b0/" + testUUID + "/" + testUUID + ".data": true,
		"/mnt/shock//data/60/90/b0/" + testUUID + "/" + testUUID + ".data": true,
		"data/60/90/b0/" + testUUID + "/" + testUUID + ".data":             true,
		"/data/60/90/b0/" + testUUID + "/x" + testUUID + ".data":           false,
		"/data/60/90/b0/" + testUUID + "/" + testUUID + ".data.bak":        false,
		"/data/60/90/b0/" + testUUID + "/" + testUUID + "xdata":            false,
		testUUID + ".data": false,
		"/data/7e/5d/1c/" + copyUUID + "/" + copyUUID + ".data": false,
		"": false,
	} {
		if got := rx.MatchString(path); got != want {
			t.Errorf("match(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRemoveCacheDirInTransit(t *testing.T) {
	root := tempPaths(t)
	defer os.RemoveAll(root)
	conf.TransitMap = map[string]bool{testUUID: true}
	defer func() { conf.TransitMap = map[string]bool{} }()
	cacheDir, _ := cache.NodeDir(testUUID)
	os.MkdirAll(filepath.Join(cacheDir, "idx"), 0755)
	n := &Node{Id: testUUID}
	n.removeCacheDir()
	if _, err := os.Stat(cacheDir); err != nil {
		t.Error("cache dir removed while in transit")
	}
	conf.TransitMap = map[string]bool{}
	n.removeCacheDir()
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Errorf("cache dir not removed: %v", err)
	}
	if _, err := os.Stat(getPath(testUUID)); !os.IsNotExist(err) {
		t.Error("data dir created")
	}
}

func TestCacheLockTransit(t *testing.T) {
	conf.TransitMap = map[string]bool{testUUID: true}
	defer func() { conf.TransitMap = map[string]bool{} }()
	if _, ok := cacheLockTransit(testUUID); ok {
		t.Fatal("locked a node in transit")
	}
	unlock, ok := cacheLockTransit(copyUUID)
	if !ok {
		t.Fatal("could not lock a node not in transit")
	}
	// while held, SetInTransit for the node must wait
	done := make(chan bool)
	go func() { done <- (&Node{Id: copyUUID}).SetInTransit() }()
	select {
	case <-done:
		t.Fatal("SetInTransit ran while the eviction held the transit map")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if !<-done {
		t.Error("SetInTransit failed after unlock")
	}
}

func TestTryLockNode(t *testing.T) {
	id := "tl-" + testUUID
	unlock, ok := cacheLockNode(id)
	if !ok {
		t.Fatal("free node not locked")
	}
	if _, ok := cacheLockNode(id); ok {
		t.Fatal("locked node locked twice")
	}
	unlock()
	if err := locker.NodeLockMgr.LockNode(id); err != nil {
		t.Fatal(err)
	}
	if _, ok := cacheLockNode(id); ok {
		t.Fatal("TryLockNode took a node held by LockNode")
	}
	locker.NodeLockMgr.UnlockNode(id)
	if unlock, ok = cacheLockNode(id); !ok {
		t.Fatal("node not lockable after UnlockNode")
	}
	unlock()
}
