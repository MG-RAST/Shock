package cache_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/stretchr/testify/assert"
)

func TestMain(m *testing.M) {
	// Initialize logger to prevent nil pointer panics in cache functions
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

// TestItem tests the Item struct
func TestItem(t *testing.T) {
	// Create a new Item
	now := time.Now()
	item := cache.Item{
		UUID:      "test_uuid",
		Access:    now,
		Type:      "file",
		Size:      1024,
		CreatedOn: now,
	}

	// Verify the fields
	assert.Equal(t, "test_uuid", item.UUID, "UUID should match")
	assert.Equal(t, now, item.Access, "Access time should match")
	assert.Equal(t, "file", item.Type, "Type should match")
	assert.Equal(t, int64(1024), item.Size, "Size should match")
	assert.Equal(t, now, item.CreatedOn, "CreatedOn should match")
}

// TestPath2uuid tests the path2uuid function
func TestPath2uuid(t *testing.T) {
	// Test with a simple path
	path := "/path/to/uuid.data"
	uuid := cache.Path2uuid(path)
	assert.Equal(t, "uuid", uuid, "UUID should be extracted correctly")

	// Test with a path containing multiple extensions
	path = "/path/to/uuid.tar.gz.data"
	uuid = cache.Path2uuid(path)
	assert.Equal(t, "uuid.tar.gz", uuid, "UUID should be extracted correctly")

	// Test with a path containing no extension
	path = "/path/to/uuid"
	uuid = cache.Path2uuid(path)
	assert.Equal(t, "uuid", uuid, "UUID should be extracted correctly")

	// Test with a path containing only a filename
	path = "uuid.data"
	uuid = cache.Path2uuid(path)
	assert.Equal(t, "uuid", uuid, "UUID should be extracted correctly")
}

// TestInitialize tests the Initialize function
func TestInitialize(t *testing.T) {
	// Save original PATH_CACHE and restore it after the test
	originalPathCache := conf.PATH_CACHE
	defer func() { conf.PATH_CACHE = originalPathCache }()

	// Test with empty PATH_CACHE
	conf.PATH_CACHE = ""
	err := cache.Initialize()
	assert.NoError(t, err, "Initialize with empty PATH_CACHE should not error")

	// Create a temporary directory for testing
	tempDir, err := os.MkdirTemp("", "cache-test")
	assert.NoError(t, err, "Creating temp directory should not error")
	defer os.RemoveAll(tempDir)

	// Create a test cache structure
	cacheDir := filepath.Join(tempDir, "0", "0", "0", "0")
	err = os.MkdirAll(cacheDir, 0755)
	assert.NoError(t, err, "Creating cache directory should not error")

	// Create a test data file, written two hours ago
	dataFile := filepath.Join(cacheDir, "test_uuid.data")
	err = os.WriteFile(dataFile, []byte("test data"), 0644)
	assert.NoError(t, err, "Creating test data file should not error")
	mtime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	assert.NoError(t, os.Chtimes(dataFile, mtime, mtime))

	// Set PATH_CACHE to the temp directory
	conf.PATH_CACHE = tempDir

	// Initialize the cache
	err = cache.Initialize()
	assert.NoError(t, err, "Initialize with valid PATH_CACHE should not error")

	// Verify that the cache map contains the test UUID
	assert.Contains(t, cache.CacheMap, "test_uuid", "CacheMap should contain the test UUID")
	assert.Equal(t, "test_uuid", cache.CacheMap["test_uuid"].UUID, "UUID in CacheMap should match")
	assert.Equal(t, int64(9), cache.CacheMap["test_uuid"].Size, "Size in CacheMap should match")
	// the access time starts at the modification time of the cached file
	assert.True(t, mtime.Equal(cache.CacheMap["test_uuid"].Access), "Access should be the file mtime, got %s", cache.CacheMap["test_uuid"].Access)
}

// TestAdd tests the Add function
func TestAdd(t *testing.T) {
	// Initialize the cache map
	cache.CacheMap = make(map[string]*cache.Item)

	// Add an item to the cache
	uuid := "test_add_uuid"
	size := int64(1024)
	cache.Add(uuid, size)

	// Verify that the item was added
	assert.Contains(t, cache.CacheMap, uuid, "CacheMap should contain the added UUID")
	assert.Equal(t, uuid, cache.CacheMap[uuid].UUID, "UUID in CacheMap should match")
	assert.Equal(t, size, cache.CacheMap[uuid].Size, "Size in CacheMap should match")
	assert.WithinDuration(t, time.Now(), cache.CacheMap[uuid].CreatedOn, time.Second, "CreatedOn should be recent")
}

// TestRemove tests the Remove function
func TestRemove(t *testing.T) {
	// Save original PATH_CACHE and restore it after the test
	originalPathCache := conf.PATH_CACHE
	defer func() { conf.PATH_CACHE = originalPathCache }()

	// Test with empty PATH_CACHE
	conf.PATH_CACHE = ""
	err := cache.Remove("test_uuid")
	assert.NoError(t, err, "Remove with empty PATH_CACHE should not error")

	// Create a temporary directory for testing
	tempDir, err := os.MkdirTemp("", "cache-test")
	assert.NoError(t, err, "Creating temp directory should not error")
	defer os.RemoveAll(tempDir)

	// Set PATH_CACHE and PATH_DATA to separate directories
	originalPathData := conf.PATH_DATA
	defer func() { conf.PATH_DATA = originalPathData }()
	conf.PATH_CACHE = filepath.Join(tempDir, "cache")
	conf.PATH_DATA = filepath.Join(tempDir, "data")

	// Initialize the cache map
	cache.CacheMap = make(map[string]*cache.Item)

	// Add an item to the cache
	uuid := "test_remove_uuid"
	size := int64(1024)
	cache.Add(uuid, size)

	// Verify that the item was added
	assert.Contains(t, cache.CacheMap, uuid, "CacheMap should contain the added UUID")

	// Remove the item
	err = cache.Remove(uuid)
	assert.NoError(t, err, "Remove should not error")

	// Verify that the item was removed
	assert.NotContains(t, cache.CacheMap, uuid, "CacheMap should not contain the removed UUID")
}

// TestTouch tests the Touch function
func TestTouch(t *testing.T) {
	// Initialize the cache map
	cache.CacheMap = make(map[string]*cache.Item)

	// Add an item to the cache
	uuid := "test_touch_uuid"
	size := int64(1024)
	cache.Add(uuid, size)

	// Set the access time to a past time
	pastTime := time.Now().Add(-time.Hour)
	cache.CacheMap[uuid].Access = pastTime

	// Touch the item
	cache.Touch(uuid)

	// Verify that the access time was updated
	assert.WithinDuration(t, time.Now(), cache.CacheMap[uuid].Access, time.Second, "Access time should be updated")

	// Test touching a non-existent item
	cache.Touch("non_existent_uuid")
	// This should not error or panic
}

// TestConcurrentAccess tests concurrent access to the cache
func TestConcurrentAccess(t *testing.T) {
	// Initialize the cache map
	cache.CacheMap = make(map[string]*cache.Item)

	// Add an item to the cache
	uuid := "test_concurrent_uuid"
	size := int64(1024)
	cache.Add(uuid, size)

	// Concurrently touch and remove the item
	done := make(chan bool)
	go func() {
		cache.Touch(uuid)
		done <- true
	}()
	go func() {
		cache.Remove(uuid)
		done <- true
	}()

	// Wait for both goroutines to complete
	<-done
	<-done

	// This test is mainly to ensure that there are no race conditions or panics
}

// TestParseTTL tests the ParseTTL function
func TestParseTTL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected time.Duration
	}{
		{"minutes", "30M", 30 * time.Minute},
		{"hours", "24H", 24 * time.Hour},
		{"days", "7D", 7 * 24 * time.Hour},
		{"one minute", "1M", 1 * time.Minute},
		{"one hour", "1H", 1 * time.Hour},
		{"one day", "1D", 24 * time.Hour},
		{"large value", "365D", 365 * 24 * time.Hour},
		{"zero minutes", "0M", 0},
		{"zero hours", "0H", 0},
		{"zero days", "0D", 0},
		{"empty string", "", 0},
		{"lowercase unit", "24h", 0},
		{"plain number is hours", "24", 24 * time.Hour},
		{"production cache_ttl=1", "1", time.Hour},
		{"plain zero", "0", 0},
		{"no value", "H", 0},
		{"invalid string", "abc", 0},
		{"whitespace", " 24H ", 0},
		{"negative", "-1H", 0},
		{"decimal", "1.5H", 0},
		{"wrong unit", "24S", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cache.ParseTTL(tt.input)
			assert.Equal(t, tt.expected, result, "ParseTTL(%q) should return %v", tt.input, tt.expected)
		})
	}
}

// Initialized is closed once Initialize has returned (the recovery sweep of
// auto_upload_release waits for it before it releases files into the cache).
func TestInitializedAfterInitialize(t *testing.T) {
	assert.NoError(t, cache.Initialize())
	select {
	case <-cache.Initialized():
	default:
		t.Fatal("Initialized not closed after Initialize")
	}
	assert.NoError(t, cache.Initialize(), "a second call does not close it again")
}
