package conf_test

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// TestBool tests the Bool function
func TestBool(t *testing.T) {
	// Test with "true"
	assert.True(t, conf.Bool("true"), "Bool should return true for 'true'")

	// Test with "True"
	assert.True(t, conf.Bool("True"), "Bool should return true for 'True'")

	// Test with "TRUE"
	assert.True(t, conf.Bool("TRUE"), "Bool should return true for 'TRUE'")

	// Test with "1"
	assert.True(t, conf.Bool("1"), "Bool should return true for '1'")

	// Test with "false"
	assert.False(t, conf.Bool("false"), "Bool should return false for 'false'")

	// Test with "False"
	assert.False(t, conf.Bool("False"), "Bool should return false for 'False'")

	// Test with "FALSE"
	assert.False(t, conf.Bool("FALSE"), "Bool should return false for 'FALSE'")

	// Test with "0"
	assert.False(t, conf.Bool("0"), "Bool should return false for '0'")

	// Test with invalid value
	assert.False(t, conf.Bool("invalid"), "Bool should return false for invalid value")

	// Test with empty string
	assert.False(t, conf.Bool(""), "Bool should return false for empty string")
}

// TestInitialize tests the Initialize function
func TestInitialize(t *testing.T) {
	// Save original command line arguments and restore them after the test
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()

	// Create a temporary directory for testing
	tempDir, err := os.MkdirTemp("", "conf-test")
	assert.NoError(t, err, "Creating temp directory should not error")
	defer os.RemoveAll(tempDir)

	// Create a test config file
	configFile := filepath.Join(tempDir, "shock-server.conf")
	configContent := `
[Admin]
email=admin@example.com
users=admin1,admin2

[Anonymous]
read=true
write=false
delete=false

[Address]
api-ip=127.0.0.1
api-port=7445

[Auth]
basic=true
globus_token_url=https://nexus.api.globusonline.org/goauth/token
globus_profile_url=https://nexus.api.globusonline.org/users
oauth_urls=https://api.example.com/user
oauth_bearers=oauth
cache_timeout=60
use_auth=true

[Runtime]
expire_wait=60
GOMAXPROCS=4
max_revisions=3

[Log]
perf_log=false
rotate=true
logoutput=both
trace=false
debuglevel=0

[Mongodb]
attribute_indexes=
database=ShockDB
hosts=localhost
password=
user=

[Node-Indices]
size=unique:true,dropDups:false,sparse:false

[Paths]
site=/usr/local/shock/site
data=/usr/local/shock/data
logs=/var/log/shock
local_paths=/var/tmp
pidfile=

[Cache]
cache_path=

[Migrate]
min_replica_count=2
node_migration=false
node_data_removal=false

[SSL]
enable=false
key=
cert=
`
	err = os.WriteFile(configFile, []byte(configContent), 0644)
	assert.NoError(t, err, "Writing test config file should not error")

	// Create a test Locations.yaml file
	locationsFile := filepath.Join(tempDir, "Locations.yaml")
	locationsContent := `
Locations:
  - ID: local
    Type: local
    URL: file:///
    Description: Local file system
    Persistent: true
    Priority: 0
    MinPriority: 0
    Tier: 0
    Cost: 0
`
	err = os.WriteFile(locationsFile, []byte(locationsContent), 0644)
	assert.NoError(t, err, "Writing test Locations.yaml file should not error")

	// Create a test Types.yaml file
	typesFile := filepath.Join(tempDir, "Types.yaml")
	typesContent := `
Types:
  - ID: default
    Description: Default type
    Priority: 0
`
	err = os.WriteFile(typesFile, []byte(typesContent), 0644)
	assert.NoError(t, err, "Writing test Types.yaml file should not error")

	// Set command line arguments to use the test config file
	os.Args = []string{"shock-server", "-conf=" + configFile}

	// Initialize the configuration
	err = conf.Initialize()
	assert.NoError(t, err, "Initialize should not error")

	// Verify that the configuration was loaded correctly
	assert.Equal(t, "admin@example.com", conf.ADMIN_EMAIL, "ADMIN_EMAIL should be set correctly")
	assert.Equal(t, "admin1,admin2", conf.ADMIN_USERS, "ADMIN_USERS should be set correctly")
	assert.Equal(t, true, conf.ANON_READ, "ANON_READ should be set correctly")
	assert.Equal(t, false, conf.ANON_WRITE, "ANON_WRITE should be set correctly")
	assert.Equal(t, false, conf.ANON_DELETE, "ANON_DELETE should be set correctly")
	assert.Equal(t, "127.0.0.1", conf.API_IP, "API_IP should be set correctly")
	assert.Equal(t, 7445, conf.API_PORT, "API_PORT should be set correctly")
	assert.Equal(t, true, conf.AUTH_BASIC, "AUTH_BASIC should be set correctly")
	assert.Equal(t, "https://nexus.api.globusonline.org/goauth/token", conf.AUTH_GLOBUS_TOKEN_URL, "AUTH_GLOBUS_TOKEN_URL should be set correctly")
	assert.Equal(t, "https://nexus.api.globusonline.org/users", conf.AUTH_GLOBUS_PROFILE_URL, "AUTH_GLOBUS_PROFILE_URL should be set correctly")
	assert.Equal(t, "https://api.example.com/user", conf.AUTH_OAUTH_URL_STR, "AUTH_OAUTH_URL_STR should be set correctly")
	assert.Equal(t, "oauth", conf.AUTH_OAUTH_BEARER_STR, "AUTH_OAUTH_BEARER_STR should be set correctly")
	assert.Equal(t, 60, conf.AUTH_CACHE_TIMEOUT, "AUTH_CACHE_TIMEOUT should be set correctly")
	assert.Equal(t, true, conf.USE_AUTH, "USE_AUTH should be set correctly")
	assert.Equal(t, 60, conf.EXPIRE_WAIT, "EXPIRE_WAIT should be set correctly")
	assert.Equal(t, "4", conf.GOMAXPROCS, "GOMAXPROCS should be set correctly")
	assert.Equal(t, 3, conf.MAX_REVISIONS, "MAX_REVISIONS should be set correctly")
	assert.Equal(t, false, conf.LOG_PERF, "LOG_PERF should be set correctly")
	assert.Equal(t, true, conf.LOG_ROTATE, "LOG_ROTATE should be set correctly")
	assert.Equal(t, "both", conf.LOG_OUTPUT, "LOG_OUTPUT should be set correctly")
	assert.Equal(t, false, conf.LOG_TRACE, "LOG_TRACE should be set correctly")
	assert.Equal(t, 0, conf.DEBUG_LEVEL, "DEBUG_LEVEL should be set correctly")
	assert.Equal(t, "", conf.MONGODB_ATTRIBUTE_INDEXES, "MONGODB_ATTRIBUTE_INDEXES should be set correctly")
	assert.Equal(t, "ShockDB", conf.MONGODB_DATABASE, "MONGODB_DATABASE should be set correctly")
	assert.Equal(t, "localhost", conf.MONGODB_HOSTS, "MONGODB_HOSTS should be set correctly")
	assert.Equal(t, "", conf.MONGODB_PASSWORD, "MONGODB_PASSWORD should be set correctly")
	assert.Equal(t, "", conf.MONGODB_USER, "MONGODB_USER should be set correctly")
	assert.Equal(t, "/usr/local/shock/site", conf.PATH_SITE, "PATH_SITE should be set correctly")
	assert.Equal(t, "/usr/local/shock/data", conf.PATH_DATA, "PATH_DATA should be set correctly")
	assert.Equal(t, "/var/log/shock", conf.PATH_LOGS, "PATH_LOGS should be set correctly")
	assert.Equal(t, "/var/tmp", conf.PATH_LOCAL, "PATH_LOCAL should be set correctly")
	assert.Equal(t, "", conf.PATH_PIDFILE, "PATH_PIDFILE should be set correctly")
	assert.Equal(t, "", conf.PATH_CACHE, "PATH_CACHE should be set correctly")
	assert.Equal(t, 2, conf.MIN_REPLICA_COUNT, "MIN_REPLICA_COUNT should be set correctly")
	assert.Equal(t, false, conf.NODE_MIGRATION, "NODE_MIGRATION should be set correctly")
	assert.Equal(t, false, conf.NODE_DATA_REMOVAL, "NODE_DATA_REMOVAL should be set correctly")
	assert.Equal(t, false, conf.SSL, "SSL should be set correctly")
	assert.Equal(t, "", conf.SSL_KEY, "SSL_KEY should be set correctly")
	assert.Equal(t, "", conf.SSL_CERT, "SSL_CERT should be set correctly")

	// Verify that the Locations and Types were loaded correctly
	assert.NotNil(t, conf.LocationsMap, "LocationsMap should not be nil")
	assert.Contains(t, conf.LocationsMap, "local", "LocationsMap should contain 'local'")
	assert.NotNil(t, conf.TypesMap, "TypesMap should not be nil")
	assert.Contains(t, conf.TypesMap, "default", "TypesMap should contain 'default'")
}

// TestPrint tests the Print function
func TestPrint(t *testing.T) {
	// This is a simple test to ensure that Print doesn't panic
	conf.Print()
}

// TestCleanPath tests the cleanPath function
func TestCleanPath(t *testing.T) {
	// Test with a path with trailing slash
	path := "/path/to/dir/"
	cleanedPath := conf.CleanPath(path)
	assert.Equal(t, "/path/to/dir", cleanedPath, "Path should be cleaned correctly")

	// Test with a path without trailing slash
	path = "/path/to/dir"
	cleanedPath = conf.CleanPath(path)
	assert.Equal(t, "/path/to/dir", cleanedPath, "Path should be cleaned correctly")

	// Test with a relative path (CleanPath uses filepath.Abs, so relative paths become absolute)
	path = "path/to/dir"
	cleanedPath = conf.CleanPath(path)
	expectedAbs, _ := filepath.Abs("path/to/dir")
	assert.Equal(t, expectedAbs, cleanedPath, "Relative path should be converted to absolute")

	// Test with an empty path
	path = ""
	cleanedPath = conf.CleanPath(path)
	assert.Equal(t, "", cleanedPath, "Path should be cleaned correctly")
}

// TestParseConfiguration tests the parseConfiguration function
func TestParseConfiguration(t *testing.T) {
	// Save original values and restore them after the test
	originalAdminUsers := conf.ADMIN_USERS
	originalAuthOAuthURLStr := conf.AUTH_OAUTH_URL_STR
	originalAuthOAuthBearerStr := conf.AUTH_OAUTH_BEARER_STR
	originalLogOutput := conf.LOG_OUTPUT
	originalPathSite := conf.PATH_SITE
	originalPathData := conf.PATH_DATA
	originalPathLogs := conf.PATH_LOGS
	originalPathLocal := conf.PATH_LOCAL
	originalPathPidfile := conf.PATH_PIDFILE
	originalPathCache := conf.PATH_CACHE
	originalCacheTTL, originalHigh, originalLow := conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK

	defer func() {
		conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = originalCacheTTL, originalHigh, originalLow
		conf.ADMIN_USERS = originalAdminUsers
		conf.AUTH_OAUTH_URL_STR = originalAuthOAuthURLStr
		conf.AUTH_OAUTH_BEARER_STR = originalAuthOAuthBearerStr
		conf.LOG_OUTPUT = originalLogOutput
		conf.PATH_SITE = originalPathSite
		conf.PATH_DATA = originalPathData
		conf.PATH_LOGS = originalPathLogs
		conf.PATH_LOCAL = originalPathLocal
		conf.PATH_PIDFILE = originalPathPidfile
		conf.PATH_CACHE = originalPathCache
	}()

	// Clear global state that may have been set by previous tests
	conf.AdminUsers = nil
	conf.AUTH_OAUTH = make(map[string]string)
	conf.OAUTH_DEFAULT = ""

	// Set up test values
	conf.ADMIN_USERS = "admin1,admin2, admin3"
	conf.AUTH_OAUTH_URL_STR = "https://api1.example.com/user,https://api2.example.com/user"
	conf.AUTH_OAUTH_BEARER_STR = "oauth1,oauth2"
	conf.LOG_OUTPUT = "both"
	conf.PATH_SITE = "/path/to/site/"
	conf.PATH_DATA = "/path/to/data/"
	conf.PATH_LOGS = "/path/to/logs/"
	conf.PATH_LOCAL = "/path/to/local/"
	conf.PATH_PIDFILE = "/path/to/pidfile/"
	conf.PATH_CACHE = "/path/to/cache/"
	conf.CACHE_TTL, conf.CACHE_HIGH_WATERMARK, conf.CACHE_LOW_WATERMARK = "24H", 95, 90

	// Parse the configuration
	err := conf.ParseConfiguration()
	assert.NoError(t, err, "ParseConfiguration should not error")

	// Verify that the configuration was parsed correctly
	assert.Len(t, conf.AdminUsers, 3, "AdminUsers should have 3 elements")
	assert.Contains(t, conf.AdminUsers, "admin1", "AdminUsers should contain 'admin1'")
	assert.Contains(t, conf.AdminUsers, "admin2", "AdminUsers should contain 'admin2'")
	assert.Contains(t, conf.AdminUsers, "admin3", "AdminUsers should contain 'admin3'")

	assert.Len(t, conf.AUTH_OAUTH, 2, "AUTH_OAUTH should have 2 elements")
	assert.Equal(t, "https://api1.example.com/user", conf.AUTH_OAUTH["oauth1"], "AUTH_OAUTH['oauth1'] should be set correctly")
	assert.Equal(t, "https://api2.example.com/user", conf.AUTH_OAUTH["oauth2"], "AUTH_OAUTH['oauth2'] should be set correctly")
	assert.Equal(t, "https://api1.example.com/user", conf.OAUTH_DEFAULT, "OAUTH_DEFAULT should be set correctly")

	assert.Equal(t, "/path/to/site", conf.PATH_SITE, "PATH_SITE should be cleaned")
	assert.Equal(t, "/path/to/data", conf.PATH_DATA, "PATH_DATA should be cleaned")
	assert.Equal(t, "/path/to/logs", conf.PATH_LOGS, "PATH_LOGS should be cleaned")
	assert.Equal(t, "/path/to/local", conf.PATH_LOCAL, "PATH_LOCAL should be cleaned")
	assert.Equal(t, "/path/to/pidfile", conf.PATH_PIDFILE, "PATH_PIDFILE should be cleaned")
	assert.Equal(t, "/path/to/cache", conf.PATH_CACHE, "PATH_CACHE should be cleaned")
}

// TestGetConfiguration tests the getConfiguration function
func TestGetConfiguration(t *testing.T) {
	// Save and restore os.Args (GetConfiguration parses command-line flags)
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}

	// Create a test config
	c := conf.NewINI()

	// Get the configuration
	c_store, err := conf.GetConfiguration(c)
	assert.NoError(t, err, "GetConfiguration should not error")
	assert.NotNil(t, c_store, "Config store should not be nil")
}

// TestAnonymousDefaults verifies that anonymous write and delete are off unless configured.
func TestAnonymousDefaults(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}

	conf.ANON_WRITE, conf.ANON_DELETE = true, true
	_, err := conf.GetConfiguration(conf.NewINI())
	assert.NoError(t, err)
	assert.False(t, conf.ANON_WRITE, "anonymous write must default to false")
	assert.False(t, conf.ANON_DELETE, "anonymous delete must default to false")
}

// TestParseConfigurationLocalPaths verifies that each local_paths entry is cleaned on its own.
func TestParseConfigurationLocalPaths(t *testing.T) {
	originalAdminUsers := conf.ADMIN_USERS
	originalLogOutput := conf.LOG_OUTPUT
	originalPathLocal := conf.PATH_LOCAL
	defer func() {
		conf.ADMIN_USERS = originalAdminUsers
		conf.LOG_OUTPUT = originalLogOutput
		conf.PATH_LOCAL = originalPathLocal
	}()
	conf.ADMIN_USERS = ""
	conf.LOG_OUTPUT = "console"

	tests := []struct{ in, want string }{
		{"", ""},
		{" , ,", ""},
		{"/var/tmp", "/var/tmp"},
		{"/a/,/../b", "/a,/b"},
		{"import, /b/./c ,,/d/", "import,/b/c,/d"},
	}
	for _, tt := range tests {
		conf.PATH_LOCAL = tt.in
		assert.NoError(t, conf.ParseConfiguration())
		assert.Equal(t, tt.want, conf.PATH_LOCAL, "local_paths=%q", tt.in)
	}
}

// TestGetConfigurationFromFile checks that blank lines and indented comments
// after a value do not reset it to its default, and that values that cannot
// be parsed keep the default and are logged.
func TestGetConfigurationFromFile(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	origRead, origWrite, origDelete, origPort := conf.ANON_READ, conf.ANON_WRITE, conf.ANON_DELETE, conf.API_PORT
	defer func() {
		conf.ANON_READ, conf.ANON_WRITE, conf.ANON_DELETE, conf.API_PORT = origRead, origWrite, origDelete, origPort
	}()
	var logs bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(origLogger)

	path := filepath.Join(t.TempDir(), "shock-server.conf")
	content := "[Anonymous]\nread=maybe\nwrite=false\n    # disabled for prod\ndelete=false\n   \n" +
		"[Address]\napi-port=abc\n"
	if !assert.NoError(t, os.WriteFile(path, []byte(content), 0644)) {
		return
	}
	c, err := conf.ReadINI(path)
	if !assert.NoError(t, err) {
		return
	}
	_, err = conf.GetConfiguration(c)
	assert.NoError(t, err)

	assert.False(t, conf.ANON_WRITE)
	assert.False(t, conf.ANON_DELETE)
	assert.True(t, conf.ANON_READ, "unparseable bool keeps the default")
	assert.Equal(t, 7445, conf.API_PORT, "unparseable int keeps the default")
	assert.Contains(t, logs.String(), "level=WARN msg=\"config value is not a bool, using default\" section=Anonymous key=read")
	assert.Contains(t, logs.String(), "level=WARN msg=\"config value is not an int, using default\" section=Address key=api-port")
}

// TestMongoHostsForDisplay checks that the password of a connection string in
// [Mongodb] hosts is masked and that host lists are shown unchanged.
func TestMongoHostsForDisplay(t *testing.T) {
	saved := conf.MONGODB_HOSTS
	t.Cleanup(func() { conf.MONGODB_HOSTS = saved })
	for in, want := range map[string]string{
		"h1:27017,h2:27017":                            "h1:27017,h2:27017",
		"mongodb://h1,h2/ShockDB?replicaSet=rs0":       "mongodb://h1,h2/ShockDB?replicaSet=rs0",
		"mongodb://shock@h1/ShockDB":                   "mongodb://shock@h1/ShockDB",
		"mongodb://shock:s3cr@t@h1,h2/db?replicaSet=r": "mongodb://shock:xxxxx@h1,h2/db?replicaSet=r",
		"mongodb+srv://u:pw@cluster.example.org/":      "mongodb+srv://u:xxxxx@cluster.example.org/",
		"mongodb://h1/db?x=a@b":                        "mongodb://h1/db?x=a@b",
	} {
		conf.MONGODB_HOSTS = in
		assert.Equal(t, want, conf.MongoHostsForDisplay(), in)
	}
}

// resetConfig restores the registered defaults after a test loaded a config file.
func resetConfig(t *testing.T) {
	t.Cleanup(func() {
		originalArgs := os.Args
		os.Args = []string{"shock-server"}
		conf.GetConfiguration(conf.NewINI())
		os.Args = originalArgs
		conf.AdminUsers = nil
		conf.Delegates = nil
	})
}

// TestDeployExampleConfig loads test/shock-server-deploy-example.conf and
// checks the effective values.
func TestDeployExampleConfig(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	c, err := conf.ReadINI("../../test/shock-server-deploy-example.conf")
	if !assert.NoError(t, err) {
		return
	}
	_, err = conf.GetConfiguration(c)
	if !assert.NoError(t, err) {
		return
	}
	conf.AdminUsers = nil
	if !assert.NoError(t, conf.ParseConfiguration()) {
		return
	}

	assert.Equal(t, "127.0.0.1", conf.API_IP)
	assert.Equal(t, 7445, conf.API_PORT)
	assert.Equal(t, "", conf.CORS_ORIGINS)
	assert.False(t, conf.ANON_READ)
	assert.False(t, conf.ANON_WRITE)
	assert.False(t, conf.ANON_DELETE)
	assert.False(t, conf.AUTH_BASIC)
	assert.True(t, conf.AUTH_BVBRC)
	assert.Equal(t, "/qdrant/shock/conf/service-tokens", conf.AUTH_SERVICE_TOKENS_FILE)
	assert.Equal(t, []string{"awilke@bvbrc"}, conf.AdminUsers)
	assert.True(t, conf.IsDelegate("gowe"))
	assert.True(t, conf.IsDelegate("ragstack"))
	assert.False(t, conf.IsDelegate("awilke@bvbrc"))
	assert.Equal(t, "/qdrant/shock/site", conf.PATH_SITE)
	assert.Equal(t, "/qdrant/shock/data", conf.PATH_DATA)
	assert.Equal(t, "/qdrant/shock/logs", conf.PATH_LOGS)
	assert.Equal(t, "/proc/shock-no-import", conf.PATH_LOCAL)
	assert.Equal(t, "/qdrant/shock/shock-server.pid", conf.PATH_PIDFILE)
	assert.Equal(t, "", conf.PATH_CACHE)
	assert.Equal(t, "32", conf.GOMAXPROCS)
	assert.Equal(t, "file", conf.LOG_OUTPUT)
	assert.Equal(t, "127.0.0.1:27017", conf.MONGODB_HOSTS)
	assert.False(t, conf.UPLOAD_URL)
	assert.False(t, conf.UPLOAD_FTP)
	assert.False(t, conf.DOWNLOAD_POST)
	assert.False(t, conf.DEBUG_PPROF)
	assert.False(t, conf.SSL)
}

// TestHardeningDefaults checks the defaults of options that enable optional
// network features.
func TestHardeningDefaults(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	conf.UPLOAD_URL, conf.DOWNLOAD_POST, conf.DEBUG_PPROF, conf.CORS_ORIGINS = true, true, true, "x"
	_, err := conf.GetConfiguration(conf.NewINI())
	assert.NoError(t, err)
	assert.False(t, conf.UPLOAD_URL)
	assert.False(t, conf.DOWNLOAD_POST)
	assert.False(t, conf.DEBUG_PPROF)
	assert.Equal(t, "", conf.CORS_ORIGINS)
	assert.Equal(t, "https://user.patricbrc.org/public_key,https://user.bv-brc.org/public_key", conf.AUTH_BVBRC_ISSUERS)
}

// TestUnknownConfigKeys checks that unknown sections and keys are rejected
// with an error naming them, and that [DEFAULT] and [Node-Indices] keys are
// accepted.
func TestUnknownConfigKeys(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	load := func(content string) error {
		path := filepath.Join(t.TempDir(), "shock-server.conf")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := conf.ReadINI(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conf.GetConfiguration(c)
		return err
	}

	err := load("[Anonymous]\nread=false\nwirte=true\n")
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "unknown config key [Anonymous] wirte")
	}

	err = load("[Adress]\napi-port=1\n[Address]\napi-ip=127.0.0.1\n")
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "unknown config section [Adress]")
	}

	err = load("[Uploads]\nURL=true\n[Debug]\npprof=false\n[Auth]\nbvbrc_=true\n")
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "unknown config key [Uploads] URL")
		assert.Contains(t, err.Error(), "unknown config key [Auth] bvbrc_")
		assert.NotContains(t, err.Error(), "pprof")
	}

	// a key before the first section header belongs to [DEFAULT]
	assert.NoError(t, load("dir=/x\n[DEFAULT]\nhost=h\n[Node-Indices]\nname=unique:true\n[Paths]\ndata=%(dir)s/data\n"))
}

// TestParseConfigurationDelegates verifies [Admin] delegates parsing and IsDelegate.
func TestParseConfigurationDelegates(t *testing.T) {
	originalAdminUsers := conf.ADMIN_USERS
	originalDelegates := conf.DELEGATES
	originalLogOutput := conf.LOG_OUTPUT
	defer func() {
		conf.ADMIN_USERS = originalAdminUsers
		conf.DELEGATES = originalDelegates
		conf.LOG_OUTPUT = originalLogOutput
		conf.Delegates = nil
	}()
	conf.ADMIN_USERS = ""
	conf.LOG_OUTPUT = "console"

	conf.DELEGATES = " gowe, ragstack ,,"
	assert.NoError(t, conf.ParseConfiguration())
	assert.Equal(t, []string{"gowe", "ragstack"}, conf.Delegates)
	assert.True(t, conf.IsDelegate("gowe"))
	assert.True(t, conf.IsDelegate("ragstack"))
	assert.False(t, conf.IsDelegate("Gowe"))
	assert.False(t, conf.IsDelegate("awilke@bvbrc"))
	assert.False(t, conf.IsDelegate(""))

	// parsing again replaces the list
	conf.DELEGATES = ""
	assert.NoError(t, conf.ParseConfiguration())
	assert.Empty(t, conf.Delegates)
	assert.False(t, conf.IsDelegate("gowe"))
	assert.False(t, conf.IsDelegate(""))
}

// TestDelegatesDefault verifies that [Admin] delegates defaults to empty.
// GetConfiguration resets every configuration global, so the check runs in a
// child test process and leaves this process's configuration untouched.
func TestDelegatesDefault(t *testing.T) {
	if os.Getenv("SHOCK_CONF_TEST_CHILD") == "1" {
		os.Args = []string{"shock-server"}
		conf.DELEGATES = "x"
		_, err := conf.GetConfiguration(conf.NewINI())
		assert.NoError(t, err)
		assert.Equal(t, "", conf.DELEGATES)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDelegatesDefault$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "SHOCK_CONF_TEST_CHILD=1")
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: TestDelegatesDefault")
}

// TestCacheSettings checks the [Cache] defaults (cache_ttl 24H, watermarks
// 95/90) and that a configuration with cache_path is rejected for an invalid
// TTL or watermarks; without cache_path they are not checked.
func TestCacheSettings(t *testing.T) {
	originalArgs := os.Args
	defer func() { os.Args = originalArgs }()
	os.Args = []string{"shock-server"}
	resetConfig(t)

	load := func(content string) error {
		path := filepath.Join(t.TempDir(), "shock-server.conf")
		if err := os.WriteFile(path, []byte("[Log]\nlogoutput=console\n"+content), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := conf.ReadINI(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conf.GetConfiguration(c); err != nil {
			return err
		}
		return conf.ParseConfiguration()
	}

	_, err := conf.GetConfiguration(conf.NewINI())
	assert.NoError(t, err)
	assert.Equal(t, "24H", conf.CACHE_TTL)
	assert.Equal(t, 95, conf.CACHE_HIGH_WATERMARK)
	assert.Equal(t, 90, conf.CACHE_LOW_WATERMARK)

	cache := "[Cache]\ncache_path=" + t.TempDir() + "\n"
	assert.NoError(t, load(cache))
	assert.NoError(t, load(cache+"cache_ttl=1\ncache_high_watermark=100\ncache_low_watermark=1\n"))
	assert.Equal(t, 100, conf.CACHE_HIGH_WATERMARK)
	assert.Equal(t, 1, conf.CACHE_LOW_WATERMARK)

	for _, bad := range []struct{ content, msg string }{
		{"cache_ttl=24S\n", "cache_ttl"},
		{"cache_ttl=0H\n", "cache_ttl"},
		{"cache_ttl=999999999999H\n", "cache_ttl"},
		{"cache_ttl=\n", "cache_ttl"},
		{"cache_high_watermark=90\ncache_low_watermark=90\n", "watermarks"},
		{"cache_high_watermark=80\ncache_low_watermark=90\n", "watermarks"},
		{"cache_high_watermark=101\n", "watermarks"},
		{"cache_low_watermark=0\n", "watermarks"},
	} {
		err := load(cache + bad.content)
		if assert.Error(t, err, bad.content) {
			assert.Contains(t, err.Error(), bad.msg, bad.content)
		}
	}

	// without cache_path the cache settings are not used and not checked
	assert.NoError(t, load("[Cache]\ncache_ttl=24S\ncache_low_watermark=0\n"))
}

func TestParseTTL(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"30M": 30 * time.Minute, "24H": 24 * time.Hour, "7D": 7 * 24 * time.Hour, "1": time.Hour,
		"": 0, "24h": 0, "-1H": 0, "1.5H": 0, "24S": 0,
		// too large for a time.Duration, also where the product would wrap to a positive value
		"999999999999H": 0, "106752D": 0, "2562048H": 0, "153722868M": 0, "99999999999999999999H": 0,
		"106751D": 106751 * 24 * time.Hour,
	} {
		assert.Equal(t, want, conf.ParseTTL(in), in)
	}
}

func TestDeleteRemoteDelay(t *testing.T) {
	prev := conf.DELETE_REMOTE_DELAY
	t.Cleanup(func() { conf.DELETE_REMOTE_DELAY = prev })
	for value, want := range map[string]time.Duration{
		"": 0, "0": 0, "0D": 0, "00H": 0, "14D": 14 * 24 * time.Hour, "36": 36 * time.Hour, "30M": 30 * time.Minute,
	} {
		conf.DELETE_REMOTE_DELAY = value
		if err := conf.CheckDeleteRemoteDelay(); err != nil {
			t.Errorf("%q: %v", value, err)
		}
		if got := conf.DeleteRemoteDelay(); got != want {
			t.Errorf("%q: %s, want %s", value, got, want)
		}
	}
	for _, value := range []string{"14 days", "2W", "-1D", "1.5H", "d", "99999999999999999999D", "9999999999999D"} {
		conf.DELETE_REMOTE_DELAY = value
		if err := conf.CheckDeleteRemoteDelay(); err == nil {
			t.Errorf("%q is accepted (as %s)", value, conf.DeleteRemoteDelay())
		}
	}
}
