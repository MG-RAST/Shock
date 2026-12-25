// Package conf parses start up args and config file
package conf

import (
	"errors"
	"flag"
	"fmt"
	"io/ioutil"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
)

// types Config
type TypeConfig struct {
	ID          string `bson:"id" json:"id" yaml:"ID" `                           // e.g. default or Image or Backup
	Description string `bson:"description" json:"description" yaml:"Description"` // e.g. some description
	Priority    int    `bson:"priority" json:"priority" yaml:"Priority"`          // e.g. location priority for pushing files upstream to remote locations, 0 is lowest, 100 highest
}

// Location set of storage locations
type LocationConfig struct {
	ID          string `bson:"ID" json:"ID" yaml:"ID" `                           // e.g. ANLs3 or local for local store
	Type        string `bson:"type" json:"type" yaml:"Type" `                     // e.g. S3
	URL         string `bson:"url" json:"url" yaml:"URL"`                         // e.g. http://s3api.invalid.org/download&id=
	Token       string `bson:"token" json:"-" yaml:"Token" `                      // e.g.  Key or password
	Description string `bson:"Description" json:"Description" yaml:"Description"` // e.g. ANL official S3 service
	Prefix      string `bson:"prefix" json:"-" yaml:"Prefix"`                     // e.g. any prefix needed
	AuthKey     string `bson:"AuthKey" json:"-" yaml:"AuthKey"`                   // e.g. AWS auth-key
	Persistent  bool   `bson:"persistent" json:"persistent" yaml:"Persistent"`    // e.g. is this a valid long term storage location
	Priority    int    `bson:"priority" json:"priority" yaml:"Priority"`          // e.g. f priority for pushing files upstream to this location, 0 is lowest, 100 highest
	MinPriority int    `bson:"minpriority" json:"minpriority" yaml:"MinPriority"` // e.g. minimum node priority level for this location (e.g. some stores will only handle non temporary files or high value files)
	Tier        int    `bson:"tier" json:"tier" yaml:"Tier"`                      // e.g. class or tier 0= cache, 3=ssd based backend, 5=disk based backend, 10=tape archive
	Cost        int    `bson:"cost" json:"cost" yaml:"Cost"`                      // e.g.  cost per GB for this store, default=0
	SecretKey   string `bson:"SecretKey" json:"-" yaml:"SecretKey" `              // e.g.g AWS secret-key
	Bucket      string `bson:"bucket" json:"bucket" yaml:"Bucket" `               // for AWS and GCloud
	Region      string `bson:"region" json:"region" yaml:"Region" `
	// KeepOnNodeDelete keeps the objects at this location when their node is
	// deleted or expires, also with [Cache] delete_remote (node.Delete)
	KeepOnNodeDelete bool `bson:"keep_on_node_delete" json:"keep_on_node_delete" yaml:"KeepOnNodeDelete"`

	AzureLocation   `bson:",inline" json:",inline" yaml:",inline"` // extensions specific to Microsoft Azure
	GCloudLocation  `bson:",inline" json:",inline" yaml:",inline"` // extension sspecific to IBM TSM
	IRodsLocation   `bson:",inline" json:",inline" yaml:",inline"` // extension sspecific to IRods
	GlacierLocation `bson:",inline" json:",inline" yaml:",inline"` // extension sspecific to Glacier
}

// GlacierLocation specific fields
type GlacierLocation struct {
	Vault string `bson:"vault" json:"vault" yaml:"Vault" `
}

// AzureLocation Microsoft Azure specific fields
type AzureLocation struct {
	Account   string `bson:"Account" json:"-" yaml:"Account" `             // e.g.g Account name
	Container string `bson:"Container" json:"Container" yaml:"Container" ` // e.g.g Azure ContainerName
}

// GCloudLocation specific fields
type GCloudLocation struct {
	Project string `bson:"Project" json:"-" yaml:"Project" `
}

// IRodsLocation specific fields
type IRodsLocation struct {
	Zone     string `bson:"Zone" json:"-" yaml:"Zone" `
	User     string `bson:"User" json:"-" yaml:"User" `
	Password string `bson:"Password" json:"-" yaml:"Password" `
	Hostname string `bson:"Hostname" json:"-" yaml:"Hostname" `
	Port     int    `bson:"Port" json:"-" yaml:"Port" `
}

// LocationsMap allow access to Location objects via Locations("ID")
var LocationsMap map[string]*LocationConfig

// TypesMap allow access to all types via Types("ID")
var TypesMap map[string]*TypeConfig

// TransitMap Map of UUIDs that are currently handled by FMOpen download
var TransitMap map[string]struct{} //bool

// Config contains an array of Location objects
type Config struct {
	Locations []LocationConfig `bson:"Locations" json:"Locations" yaml:"Locations" `
}

// TypesConfig contains an array of Type objects
type TConfig struct {
	Types []TypeConfig `bson:"Types" json:"Types" yaml:"Types" `
}

type idxOpts struct {
	unique   bool
	dropDups bool
	sparse   bool
}

// const VERSION string = "[% VERSION %]"
var VERSION string

var VERSIONS = map[string]int{
	"ACL":  2,
	"Auth": 1,
	"Node": 4,
}

var LOG_OUTPUTS = [3]string{"file", "console", "both"}

var (
	// Admin
	ADMIN_EMAIL string
	ADMIN_USERS string
	AdminUsers  []string
	DELEGATES   string
	Delegates   []string

	// Permissions for anonymous user
	ANON_READ   bool
	ANON_WRITE  bool
	ANON_DELETE bool

	// Address
	API_IP   string
	API_PORT int
	API_URL  string // for external address only

	// CORS: comma-separated list of allowed origins; empty sends no CORS headers
	CORS_ORIGINS string

	// Debug
	DEBUG_PPROF bool // serve net/http/pprof on API_IP:6060

	// Auth
	AUTH_BASIC              bool
	AUTH_GLOBUS_TOKEN_URL   string
	AUTH_GLOBUS_PROFILE_URL string
	AUTH_OAUTH_URL_STR      string
	AUTH_OAUTH_BEARER_STR   string
	AUTH_CACHE_TIMEOUT      int
	AUTH_OAUTH              = make(map[string]string)
	OAUTH_DEFAULT           string // first value in AUTH_OAUTH_URL_STR
	USE_AUTH                bool

	// BV-BRC tokens and Shock-local service accounts
	AUTH_BVBRC               bool
	AUTH_BVBRC_ISSUERS       string // comma-separated key URLs whose tokens are accepted
	AUTH_SERVICE_TOKENS_FILE string
	AUTH_TRUSTED_PROXIES     string

	// OpenID Connect (e.g. Google) and account linking
	AUTH_OIDC_PROVIDERS string
	AUTH_OIDC_SIGNUP    bool
	AUTH_ACCOUNT_LINKS  bool

	AUTH_API_KEYS bool

	// Default Chunksize for size virtual index
	CHUNK_SIZE int64 = 1048576

	// Config File
	CONFIG_FILE string
	NO_CONFIG   bool

	// Runtime
	EXPIRE_WAIT   int // wait time for reaper in minutes
	GOMAXPROCS    string
	MAX_REVISIONS int // max number of node revisions to keep; values < 0 mean keep all

	// COLLECT_DATA_HOLDERS lets the node reaper remove data holders that no
	// node uses any more (node.SweepDataHolders)
	COLLECT_DATA_HOLDERS bool

	// limits of one archive unpack (unpack_node); 0 means no limit
	MAX_UNPACK_ENTRIES int // archive entries
	MAX_UNPACK_BYTES   int // uncompressed bytes written

	// limits of the API server; 0 means no limit
	MAX_REQUESTS     int // requests served at the same time
	MAX_UPLOAD_BYTES int // bytes of the files of one request, counted as stored (after decompression)
	IO_STALL_TIMEOUT int // seconds a client may neither send request body nor take response data

	// Logs
	LOG_PERF    bool // Indicates whether performance logs should be stored
	LOG_ROTATE  bool // Indicates whether logs should be rotated daily
	LOG_OUTPUT  string
	LOG_TRACE   bool // enable trace logging
	DEBUG_LEVEL int
	DEBUG_AUTH  bool // set this to disable auth checking in most functions

	// Mongo information
	MONGODB_HOSTS             string
	MONGODB_DATABASE          string
	MONGODB_USER              string
	MONGODB_PASSWORD          string
	MONGODB_PASSWORD_FILE     string // file holding the MongoDB password (preferred over password)
	MONGODB_ATTRIBUTE_INDEXES string

	// Node Indices
	NODE_IDXS map[string]idxOpts = nil

	// Paths
	PATH_SITE    string
	PATH_DATA    string
	PATH_LOGS    string
	PATH_LOCAL   string
	PATH_PIDFILE string

	// Reload
	RELOAD string

	// SSL
	SSL      bool
	SSL_KEY  string
	SSL_CERT string

	FORCE_YES    bool
	PRINT_HELP   bool // full usage
	SHOW_HELP    bool // simple usage
	SHOW_VERSION bool

	// change behavior of system from cache to backend store
	//IS_CACHE   bool   //
	PATH_CACHE        string //   path to cache directory, default is PATH_DATA
	HOST_MODE         string // [Cache] host_mode: HostModeMaster (default) or HostModeCache, see checkHostMode
	MIN_REPLICA_COUNT int    // minimum number of Locations required before enabling delete of local file in DATA_PATH
	NODE_MIGRATION    bool   // if true shock server will attempt to migrate data to remote Locations (see locations.yaml)
	NODE_DATA_REMOVAL bool   // if true shock server will attempt to remove local if at least MIN_REPLICA_COUNT copies exist

	// Cache TTL and auto-upload settings
	CACHE_TTL        string // TTL for cache items, e.g., "24H", "7D"
	UPLOAD_FTP       bool   // allow upload_url with ftp:// sources
	UPLOAD_URL       bool   // allow the server to fetch remote URLs (upload_url)
	DOWNLOAD_POST    bool   // allow the download_post feature
	AUTO_UPLOAD      bool   // enable automatic upload to remote location
	DEFAULT_LOCATION string // location ID for auto-upload target
	UPLOAD_WORKERS   int    // number of concurrent upload workers

	// after a verified auto-upload the local data file becomes a cached copy
	// (CheckAutoUploadRelease, node.releaseLocalData)
	AUTO_UPLOAD_RELEASE bool

	// with auto_upload to an S3 default location, also upload the node
	// archive <id>.node.zip (indexes, subset definition, node document) of
	// every node (node.InitNodeArchives)
	AUTO_UPLOAD_NODE_DIR bool

	// delete the object of a deleted or expired node at its S3 locations
	// (node.Delete, node.InitRemoteDeletes)
	DELETE_REMOTE bool
	// DELETE_REMOTE_DELAY is how long after the delete of a node its
	// objects are kept at the S3 locations (a duration like cache_ttl;
	// "" or 0: not kept). See DeleteRemoteDelay.
	DELETE_REMOTE_DELAY string
	// S3_GO_CLIENT makes the server talk to S3 locations itself (package
	// s3store) and not with the boto3 scripts
	S3_GO_CLIENT bool

	// Cache eviction for space
	CACHE_HIGH_WATERMARK int // usage (percent) of the cache filesystem at which copies are evicted for space
	CACHE_LOW_WATERMARK  int // usage (percent) at which eviction for space stops

	// internal config control
	FAKE_VAR = false
)

// Initialize is an explicit init. Enables outside use
// of shock-server packages. Parses config and populates
// the conf variables.
// MongoHostsForDisplay returns [Mongodb] hosts for output and logs, with the
// password of a mongodb:// or mongodb+srv:// connection string masked.
func MongoHostsForDisplay() string {
	h := MONGODB_HOSTS
	scheme, rest, ok := strings.Cut(h, "://")
	if !ok || (scheme != "mongodb" && scheme != "mongodb+srv") {
		return h
	}
	at := strings.LastIndex(rest, "@")
	if slash := strings.Index(rest, "/"); at < 0 || (slash >= 0 && slash < at) {
		return h
	}
	if user, _, hasPw := strings.Cut(rest[:at], ":"); hasPw {
		return scheme + "://" + user + ":xxxxx" + rest[at:]
	}
	return h
}

func Initialize() (err error) {

	USE_CONFIG := true
	for i, elem := range os.Args {

		if elem == "-no_config" || elem == "--no_config" {
			USE_CONFIG = false
		}
		if strings.HasPrefix(elem, "-conf") || strings.HasPrefix(elem, "--conf") {
			parts := strings.SplitN(elem, "=", 2)
			if len(parts) == 2 {
				CONFIG_FILE = parts[1]
			} else if i+1 < len(os.Args) {
				CONFIG_FILE = os.Args[i+1]
			} else {
				return errors.New("parsing command options, missing conf file")
			}
		}
	}

	var c *INI = nil
	if CONFIG_FILE == "" && USE_CONFIG { // use a default config file if none is specified
		CONFIG_FILE = "/etc/shock.d/shock-server.conf"
		fmt.Printf("Using default file: [%s].\n", CONFIG_FILE)
	}
	if CONFIG_FILE != "" && USE_CONFIG {
		c, err = ReadINI(CONFIG_FILE)
		if err != nil {
			return errors.New("error reading conf file: " + err.Error())
		}
		fmt.Printf("read %s\n", CONFIG_FILE)

	} else {
		fmt.Printf("No config file specified.\n")
		c = NewINI()
	}

	CONFIG_PATH := path.Dir(CONFIG_FILE)
	fmt.Printf("CONFIG_PATH %s\n", CONFIG_PATH)

	c_store, err := GetConfiguration(c) // from config file and command line arguments
	if err != nil {
		return errors.New("error reading conf file: " + err.Error())
	}

	// ####### at this point configuration variables are set ########

	err = ParseConfiguration()
	if err != nil {
		return errors.New("error parsing conf file: " + err.Error())
	}

	if FAKE_VAR == false {
		return errors.New("config was not parsed")
	}
	if PRINT_HELP || SHOW_HELP {
		c_store.PrintHelp()
		os.Exit(0)
	}
	if SHOW_VERSION {
		fmt.Printf("Shock version: %s\n", VERSION)
		os.Exit(0)
	}

	// read Locations.yaml file from same directory as config file
	LocationsPath := path.Join(CONFIG_PATH, "Locations.yaml")

	// we should check the YAML config file for correctness and schema compliance
	// TOBEADDED --> https://github.com/santhosh-tekuri/jsonschema/issues/5
	err = readYAMLConfig(LocationsPath)
	if err != nil {
		// if we are trying to cache or migrate data we need a locations.yaml file
		if (PATH_CACHE != "") || (NODE_MIGRATION == true) {
			fmt.Printf("trying to read Locations file: %s\n[CONFIG_FILE:%s]", LocationsPath, CONFIG_FILE)
			return errors.New("error reading locations file: " + err.Error())
		}
	}
	fmt.Printf("read %s\n", LocationsPath)

	// needs the locations
	if err = CheckAutoUploadRelease(); err != nil {
		return
	}

	typesPath := path.Join(CONFIG_PATH, "Types.yaml")
	// we should check the YAML config file for correctness and schema compliance
	// TOBEADDED --> https://github.com/santhosh-tekuri/jsonschema/issues/5
	err = readYAMLTypesConfig(typesPath)
	if err != nil {
		// if we are trying to cache or migrate data we need a types.yaml file
		if (PATH_CACHE != "") || (NODE_MIGRATION != false) {
			fmt.Printf("We need a types.yaml file to enable data migration and or chaching")
			return errors.New("error reading types file: " + err.Error())
		}
	}
	fmt.Printf("read %s\n", typesPath)

	TransitMap = make(map[string]struct{}) //bool)

	err = nil

	return
}

// Bool is a convenience wrapper around strconv.ParseBool
func Bool(s string) bool {
	b, _ := strconv.ParseBool(s)
	return b
}

// Print prints the configuration loads to stdout
func Print() {
	fmt.Printf("####### Anonymous ######\nread:\t%v\nwrite:\t%v\ndelete:\t%v\n\n", ANON_READ, ANON_WRITE, ANON_DELETE)
	if AUTH_BVBRC || AUTH_SERVICE_TOKENS_FILE != "" {
		fmt.Printf("##### Auth #####\nbvbrc:\t%v\nbvbrc_issuers:\t%s\nservice_tokens_file:\t%s\n\n", AUTH_BVBRC, AUTH_BVBRC_ISSUERS, AUTH_SERVICE_TOKENS_FILE)
	}
	if AUTH_API_KEYS {
		fmt.Printf("api_keys:\t%v\n\n", AUTH_API_KEYS)
	}
	if AUTH_OIDC_PROVIDERS != "" || AUTH_ACCOUNT_LINKS {
		fmt.Printf("oidc_providers:\t%s\noidc_signup:\t%v\naccount_links:\t%v\n\n", AUTH_OIDC_PROVIDERS, AUTH_OIDC_SIGNUP, AUTH_ACCOUNT_LINKS)
	}
	if (AUTH_GLOBUS_TOKEN_URL != "" && AUTH_GLOBUS_PROFILE_URL != "") || len(AUTH_OAUTH) > 0 {
		fmt.Printf("##### Auth #####\n")
		if AUTH_GLOBUS_TOKEN_URL != "" && AUTH_GLOBUS_PROFILE_URL != "" {
			fmt.Printf("type:\tglobus\ntoken_url:\t%s\nprofile_url:\t%s\n\n", AUTH_GLOBUS_TOKEN_URL, AUTH_GLOBUS_PROFILE_URL)
		}
		if len(AUTH_OAUTH) > 0 {
			fmt.Printf("type:\toauth\n")
			for b, u := range AUTH_OAUTH {
				fmt.Printf("bearer: %s\turl: %s\n", b, u)
			}
			fmt.Printf("\n")
		}
	}
	fmt.Printf("##### Admin #####\nusers:\t%s\ndelegates:\t%s\n\n", ADMIN_USERS, DELEGATES)
	fmt.Printf("##### Paths #####\nsite:\t%s\ndata:\t%s\nlogs:\t%s\nlocal_paths:\t%s\ncache_path:\t%s\n\n", PATH_SITE, PATH_DATA, PATH_LOGS, PATH_LOCAL, PATH_CACHE)
	if SSL {
		fmt.Printf("##### SSL enabled #####\n")
		fmt.Printf("##### SSL key:\t%s\n##### SSL cert:\t%s\n\n", SSL_KEY, SSL_CERT)
	} else {
		fmt.Printf("##### SSL disabled #####\n\n")
	}
	fmt.Printf("##### Mongodb #####\nhost(s):\t%s\ndatabase:\t%s\nattribute_indexes:\t%s\n\n", MongoHostsForDisplay(), MONGODB_DATABASE, MONGODB_ATTRIBUTE_INDEXES)
	fmt.Printf("##### Address #####\nip:\t%s\nport:\t%d\n\n", API_IP, API_PORT)
	if LOG_PERF {
		fmt.Printf("##### PerfLog enabled #####\n\n")
	}
	if LOG_ROTATE {
		fmt.Printf("##### Log rotation enabled #####\n\n")
	} else {
		fmt.Printf("##### Log rotation disabled #####\n\n")
	}
	fmt.Printf("##### Expiration #####\nexpire_wait:\t%d minutes\n\n", EXPIRE_WAIT)
	fmt.Printf("##### Minimum Replica Count in other Locations #####\nmin_replica_count:\t%d (before removing local files)\n\n", MIN_REPLICA_COUNT)
	fmt.Printf("##### Max Revisions #####\nmax_revisions:\t%d\n\n", MAX_REVISIONS)
	fmt.Printf("##### Node migration #####\nnode_migration::\t%t\n\n", NODE_MIGRATION)
	fmt.Printf("##### Node file deletion (after migration) #####\nnode_data_removal::\t%t\n\n", NODE_DATA_REMOVAL)
	if PATH_CACHE != "" {
		fmt.Printf("##### Cache #####\nhost_mode:\t%s\ncache_ttl:\t%s\ncache_high_watermark:\t%d%%\ncache_low_watermark:\t%d%%\n\n", HOST_MODE, CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK)
	}
	if AUTO_UPLOAD {
		fmt.Printf("##### Auto Upload #####\nauto_upload:\t%t\nauto_upload_release:\t%t\nauto_upload_node_dir:\t%t\ndefault_location:\t%s\nupload_workers:\t%d\n\n", AUTO_UPLOAD, AUTO_UPLOAD_RELEASE, AUTO_UPLOAD_NODE_DIR, DEFAULT_LOCATION, UPLOAD_WORKERS)
	}
	if DELETE_REMOTE {
		fmt.Printf("##### Remote delete #####\ndelete_remote:\t%t\ndelete_remote_delay:\t%s\n\n", DELETE_REMOTE, DELETE_REMOTE_DELAY)
	}
	if S3_GO_CLIENT {
		fmt.Printf("##### S3 client #####\ns3_go_client:\t%t\n\n", S3_GO_CLIENT)
	}
	fmt.Printf("API_PORT: %d\n", API_PORT)
}

func GetConfiguration(c *INI) (c_store *Config_store, err error) {
	c_store = NewCS(c)

	// Admin
	c_store.AddString(&ADMIN_EMAIL, "", "Admin", "email", "", "")
	c_store.AddString(&ADMIN_USERS, "", "Admin", "users", "", "")
	c_store.AddString(&DELEGATES, "", "Admin", "delegates", "", "users that may create nodes owned by another user (POST /node owner=<username>)")

	// Access-Control
	c_store.AddBool(&ANON_READ, true, "Anonymous", "read", "", "")
	c_store.AddBool(&ANON_WRITE, false, "Anonymous", "write", "", "")
	c_store.AddBool(&ANON_DELETE, false, "Anonymous", "delete", "", "")

	// Address
	c_store.AddString(&API_IP, "0.0.0.0", "Address", "api-ip", "", "")
	c_store.AddInt(&API_PORT, 7445, "Address", "api-port", "", "")
	c_store.AddString(&CORS_ORIGINS, "", "Address", "cors_origins", "", "comma-separated list of origins allowed for CORS; empty sends no CORS headers")

	// URLs
	c_store.AddString(&API_URL, "http://localhost", "External", "api-url", "", "")

	// Auth
	c_store.AddBool(&AUTH_BASIC, false, "Auth", "basic", "", "")
	c_store.AddBool(&AUTH_BVBRC, false, "Auth", "bvbrc", "", "accept signed BV-BRC tokens (Authorization: OAuth|Bearer <token>)")
	c_store.AddString(&AUTH_BVBRC_ISSUERS, "https://user.patricbrc.org/public_key,https://user.bv-brc.org/public_key", "Auth", "bvbrc_issuers", "", "comma-separated https key URLs (SigningSubject) whose BV-BRC tokens are accepted; the default is the production servers, without the alpha and beta ones")
	c_store.AddString(&AUTH_SERVICE_TOKENS_FILE, "", "Auth", "service_tokens_file", "", "file of \"<name> <sha256 of secret> [from=<address or network>,...]\" lines for Shock-local service accounts; mode 0600; read again when it changes")
	c_store.AddString(&AUTH_TRUSTED_PROXIES, "", "Auth", "trusted_proxies", "", "comma-separated addresses or networks of reverse proxies whose X-Forwarded-For names the client; used for the from= limits and the last use of service and API keys")
	c_store.AddString(&AUTH_OIDC_PROVIDERS, "", "Auth", "oidc_providers", "", "comma-separated \"<label> <issuer URL> <client id> ...\" entries whose OpenID Connect ID tokens are accepted; users are named <sub>@<label>")
	c_store.AddBool(&AUTH_OIDC_SIGNUP, false, "Auth", "oidc_signup", "", "let any account of an oidc provider log in; off: only accounts that have a user record here (granted access to a node, or linked)")
	c_store.AddBool(&AUTH_ACCOUNT_LINKS, false, "Auth", "account_links", "", "let a user link several logins to one account (/user/links)")
	c_store.AddBool(&AUTH_API_KEYS, false, "Auth", "api_keys", "", "let users make personal API keys for their programs (/user/keys)")
	c_store.AddString(&AUTH_GLOBUS_TOKEN_URL, "", "Auth", "globus_token_url", "", "")
	c_store.AddString(&AUTH_GLOBUS_PROFILE_URL, "", "Auth", "globus_profile_url", "", "")
	c_store.AddString(&AUTH_OAUTH_URL_STR, "", "Auth", "oauth_urls", "", "")
	c_store.AddString(&AUTH_OAUTH_BEARER_STR, "", "Auth", "oauth_bearers", "", "")
	c_store.AddInt(&AUTH_CACHE_TIMEOUT, 60, "Auth", "cache_timeout", "", "")
	c_store.AddBool(&USE_AUTH, true, "Auth", "use_auth", "", "for debugging purposes, removes auth requirements for most functions")

	// Runtime
	c_store.AddInt(&EXPIRE_WAIT, 60, "Runtime", "expire_wait", "", "")
	c_store.AddBool(&COLLECT_DATA_HOLDERS, false, "Runtime", "collect_data_holders", "", "let the node reaper remove deleted nodes kept as data holders once no node uses their data file any more (older than a day)")
	c_store.AddString(&GOMAXPROCS, "", "Runtime", "GOMAXPROCS", "", "")
	c_store.AddInt(&MAX_REVISIONS, 3, "Runtime", "max_revisions", "", "")
	c_store.AddInt(&MAX_UNPACK_ENTRIES, 100000, "Runtime", "max_unpack_entries", "", "most entries (files, directories and others) an archive unpacked into nodes (unpack_node) may have; 0 means no limit")
	c_store.AddInt(&MAX_UNPACK_BYTES, 1<<40, "Runtime", "max_unpack_bytes", "", "most uncompressed bytes one archive unpack (unpack_node) may write; 0 means no limit")
	c_store.AddInt(&MAX_REQUESTS, 0, "Runtime", "max_requests", "", "most requests served at the same time; a further request is answered 503 with Retry-After; 0 means no limit")
	c_store.AddInt(&MAX_UPLOAD_BYTES, 0, "Runtime", "max_upload_bytes", "", "most bytes the files of one request may have together, counted as stored (after decompression); a larger upload is answered 413; 0 means no limit")
	c_store.AddInt(&IO_STALL_TIMEOUT, 3600, "Runtime", "io_stall_timeout", "", "seconds after which a request fails whose client neither sends request body nor takes response data; 0 means no limit")

	// Log
	c_store.AddBool(&LOG_PERF, false, "Log", "perf_log", "", "")
	c_store.AddBool(&LOG_ROTATE, true, "Log", "rotate", "", "")
	c_store.AddString(&LOG_OUTPUT, "both", "Log", "logoutput", "console, file or both", "")
	c_store.AddBool(&LOG_TRACE, false, "Log", "trace", "", "")
	c_store.AddInt(&DEBUG_LEVEL, 0, "Log", "debuglevel", "debug level: 0-3", "")

	// Mongodb
	c_store.AddString(&MONGODB_ATTRIBUTE_INDEXES, "", "Mongodb", "attribute_indexes", "", "")
	c_store.AddString(&MONGODB_DATABASE, "ShockDB", "Mongodb", "database", "", "")
	c_store.AddString(&MONGODB_HOSTS, "mongo", "Mongodb", "hosts", "", "")
	c_store.AddString(&MONGODB_PASSWORD, "", "Mongodb", "password", "", "")
	c_store.AddString(&MONGODB_PASSWORD_FILE, "", "Mongodb", "password_file", "", "file containing the MongoDB password")
	c_store.AddString(&MONGODB_USER, "", "Mongodb", "user", "", "")

	// parse Node-Indices
	NODE_IDXS = map[string]idxOpts{}
	nodeIdx := c.Keys("Node-Indices")
	for _, opt := range nodeIdx {
		val, _ := c.String("Node-Indices", opt)
		opts := idxOpts{}
		for _, parts := range strings.Split(val, ",") {
			p := strings.Split(parts, ":")
			if p[0] == "unique" {
				if p[1] == "true" {
					opts.unique = true
				} else {
					opts.unique = false
				}
			} else if p[0] == "dropDups" {
				if p[1] == "true" {
					opts.dropDups = true
				} else {
					opts.dropDups = false
				}
			} else if p[0] == "sparse" {
				if p[1] == "true" {
					opts.sparse = true
				} else {
					opts.sparse = false
				}
			}
		}
		NODE_IDXS[opt] = opts
	}

	// Paths
	c_store.AddString(&PATH_SITE, "/usr/local/shock/site", "Paths", "site", "", "")
	c_store.AddString(&PATH_DATA, "/usr/local/shock/data", "Paths", "data", "", "")
	c_store.AddString(&PATH_LOGS, "/var/log/shock", "Paths", "logs", "", "")
	c_store.AddString(&PATH_LOCAL, "", "Paths", "local_paths", "", "comma separated directories that path uploads may import from; empty disables path uploads")
	c_store.AddString(&PATH_PIDFILE, "", "Paths", "pidfile", "", "")

	// cache
	c_store.AddString(&PATH_CACHE, "", "Cache", "cache_path", "", "cache directory path, default is nil, if this is set the system will function as a cache")
	c_store.AddString(&HOST_MODE, HostModeMaster, "Cache", "host_mode", "", "master (default): data files fetched from a Shock location become regular files in the data directory; cache: they go to cache_path, with symlinks in the data directory (needs cache_path)")
	c_store.AddString(&CACHE_TTL, "24H", "Cache", "cache_ttl", "", "TTL for cache items, e.g., 24H, 7D, 30M or a number of hours")
	c_store.AddInt(&CACHE_HIGH_WATERMARK, 95, "Cache", "cache_high_watermark", "", "usage (percent) of the cache filesystem at which cached copies are evicted for space, least recently used first")
	c_store.AddInt(&CACHE_LOW_WATERMARK, 90, "Cache", "cache_low_watermark", "", "usage (percent) of the cache filesystem at which eviction for space stops")
	c_store.AddBool(&UPLOAD_FTP, false, "Uploads", "ftp", "", "allow upload_url with ftp:// sources (anonymous, binary mode)")
	c_store.AddBool(&UPLOAD_URL, false, "Uploads", "url", "", "allow the server to fetch remote URLs (upload_url)")
	c_store.AddBool(&DOWNLOAD_POST, false, "Uploads", "download_post", "", "allow download_post (server sends node files to a remote URL)")
	c_store.AddBool(&AUTO_UPLOAD, false, "Cache", "auto_upload", "", "enable automatic upload to remote location after file upload")
	c_store.AddBool(&AUTO_UPLOAD_RELEASE, false, "Cache", "auto_upload_release", "", "after a verified auto-upload, keep the local data file only as a cached copy in cache_path (needs auto_upload, an S3 default_location and cache_path)")
	c_store.AddBool(&AUTO_UPLOAD_NODE_DIR, true, "Cache", "auto_upload_node_dir", "", "with auto_upload to an S3 default_location, also upload <id>.node.zip (idx/, <id>.subset.idx, <id>.bson) of every node and upload it again when it changes")
	c_store.AddString(&DEFAULT_LOCATION, "", "Cache", "default_location", "", "location ID for auto-upload target")
	c_store.AddBool(&DELETE_REMOTE, false, "Cache", "delete_remote", "", "when a node is deleted or expires, delete its object <id>.data at the S3 locations where it is stored, in the background (not for copy/subset/virtual nodes, nodes whose data file other nodes use, or locations with KeepOnNodeDelete: true)")
	c_store.AddString(&DELETE_REMOTE_DELAY, "", "Cache", "delete_remote_delay", "", "with delete_remote: keep the objects of a deleted or expired node at the S3 locations for this long before they are deleted, e.g. 14D, 24H, 30M or a number of hours (default: not kept)")
	c_store.AddBool(&S3_GO_CLIENT, false, "Cache", "s3_go_client", "", "talk to S3 locations from the server itself (HEAD, delete, upload, download), not with the boto3 scripts; needs AuthKey and SecretKey in Locations.yaml")
	c_store.AddInt(&UPLOAD_WORKERS, 4, "Cache", "upload_workers", "", "number of concurrent upload workers")

	// migrate
	c_store.AddInt(&MIN_REPLICA_COUNT, 2, "Migrate", "min_replica_count", "", "minimum number of locations required before enabling local Node file deletion")
	c_store.AddBool(&NODE_MIGRATION, false, "Migrate", "node_migration", "", "migrate nodes to remote locations")
	c_store.AddBool(&NODE_DATA_REMOVAL, false, "Migrate", "node_data_removal", "", "remove data for nodes with at least MIN_REPLICA_COUNT copies")

	// Debug
	c_store.AddBool(&DEBUG_PPROF, false, "Debug", "pprof", "", "serve net/http/pprof on api-ip:6060")

	// SSL
	c_store.AddBool(&SSL, false, "SSL", "enable", "", "")
	c_store.AddString(&SSL_KEY, "", "SSL", "key", "", "")
	c_store.AddString(&SSL_CERT, "", "SSL", "cert", "", "")

	// Other - thses option are CLI only
	c_store.AddString(&RELOAD, "", "Other", "reload", "path or url to shock data. WARNING this will drop all current data.", "")
	c_store.AddString(&CONFIG_FILE, "shock-server.conf", "Other", "conf", "path to config file", "")
	c_store.AddBool(&NO_CONFIG, false, "Other", "no_config", "do not use config file", "")
	c_store.AddBool(&FORCE_YES, false, "Other", "force_yes", "show version", "")
	c_store.AddBool(&SHOW_VERSION, false, "Other", "version", "show version", "")
	c_store.AddBool(&PRINT_HELP, false, "Other", "fullhelp", "show detailed usage without \"--\"-prefixes", "")
	c_store.AddBool(&SHOW_HELP, false, "Other", "help", "show usage", "")
	c_store.AddBool(&DEBUG_AUTH, false, "Other", "debug_auth", "", "for debugging purposes, returns more detailed reasons for rejected auth")

	if err = c_store.CheckKeys(); err != nil {
		return
	}
	c_store.Parse()
	// whether host_mode was given, in the config file or on the command line
	hostModeGiven = c != nil && c.Has("Cache", "host_mode")
	c_store.Fs.Visit(func(f *flag.Flag) {
		if f.Name == "host_mode" {
			hostModeGiven = true
		}
	})
	return
}

func ParseConfiguration() (err error) {
	// get admin users
	if ADMIN_USERS != "" {
		for _, name := range strings.Split(ADMIN_USERS, ",") {
			AdminUsers = append(AdminUsers, strings.TrimSpace(name))
		}
	}

	// get delegates
	Delegates = nil
	for _, name := range strings.Split(DELEGATES, ",") {
		if name = strings.TrimSpace(name); name != "" {
			Delegates = append(Delegates, name)
		}
	}

	// parse OAuth settings if used
	if AUTH_OAUTH_URL_STR != "" && AUTH_OAUTH_BEARER_STR != "" {
		ou := strings.Split(AUTH_OAUTH_URL_STR, ",")
		ob := strings.Split(AUTH_OAUTH_BEARER_STR, ",")
		if len(ou) != len(ob) {
			return errors.New("number of items in oauth_urls and oauth_bearers are not the same")
		}
		for i := range ob {
			AUTH_OAUTH[ob[i]] = ou[i]
		}
		OAUTH_DEFAULT = ou[0] // first url is default for "oauth" bearer token
	}

	// validate LOG_OUTPUT
	vaildLogout := false
	for _, logout := range LOG_OUTPUTS {
		if LOG_OUTPUT == logout {
			vaildLogout = true
		}
	}
	if !vaildLogout {
		return errors.New("invalid option for logoutput, use one of: file, console, both")
	}

	// clean paths
	PATH_SITE = CleanPath(PATH_SITE)
	PATH_DATA = CleanPath(PATH_DATA)
	PATH_LOGS = CleanPath(PATH_LOGS)
	PATH_LOCAL = CleanPathList(PATH_LOCAL)
	PATH_PIDFILE = CleanPath(PATH_PIDFILE)
	PATH_CACHE = CleanPath(PATH_CACHE)

	if PATH_CACHE != "" {
		if err = checkCacheSettings(); err != nil {
			return
		}
	}

	if err = CheckDeleteRemoteDelay(); err != nil {
		return err
	}
	if err = checkHostMode(); err != nil {
		return
	}

	if err = checkLocalPaths(); err != nil {
		return
	}

	if MAX_UNPACK_ENTRIES < 0 || MAX_UNPACK_BYTES < 0 {
		return errors.New("invalid [Runtime] max_unpack_entries or max_unpack_bytes: must be 0 (no limit) or positive")
	}
	if MAX_REQUESTS < 0 || MAX_UPLOAD_BYTES < 0 || IO_STALL_TIMEOUT < 0 {
		return errors.New("invalid [Runtime] max_requests, max_upload_bytes or io_stall_timeout: must be 0 (no limit) or positive")
	}

	return
}

// checkLocalPaths refuses a local_paths entry that contains or lies inside
// the data path or the cache path: a path upload could import Shock's own
// files (other nodes' data), and move_file or keep_file would hand them to
// the importing user. Entries and paths are compared as configured and with
// symlinks resolved. Relative entries are ignored, as for path uploads.
func checkLocalPaths() error {
	for _, l := range strings.Split(PATH_LOCAL, ",") {
		l = strings.TrimSpace(l)
		if !filepath.IsAbs(l) {
			continue
		}
		for _, p := range []struct{ name, path string }{{"data", PATH_DATA}, {"cache_path", PATH_CACHE}} {
			if p.path == "" {
				continue
			}
			if pathsOverlap(l, p.path) {
				return fmt.Errorf("invalid [Paths] local_paths entry %q: it contains or lies inside the %s directory %q; path uploads must not reach Shock's own files", l, p.name, p.path)
			}
		}
	}
	return nil
}

// pathsOverlap reports whether a and b (absolute) are equal or one lies below
// the other, compared cleaned and, where they exist, with symlinks resolved.
func pathsOverlap(a, b string) bool {
	below := func(x, y string) bool {
		return x == y || y == string(filepath.Separator) || strings.HasPrefix(x, y+string(filepath.Separator))
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if below(a, b) || below(b, a) {
		return true
	}
	ra, aerr := filepath.EvalSymlinks(a)
	rb, berr := filepath.EvalSymlinks(b)
	if aerr != nil {
		ra = a
	}
	if berr != nil {
		rb = b
	}
	return below(ra, rb) || below(rb, ra)
}

// Values of [Cache] host_mode.
const (
	HostModeMaster = "master"
	HostModeCache  = "cache"
)

// hostModeGiven reports whether [Cache] host_mode was set in the config file
// or on the command line; set by GetConfiguration.
var hostModeGiven bool

// HostModeNotice returns the line to log at startup if a cache_path is set
// but host_mode is not given (it defaults to master), "" otherwise.
func HostModeNotice() string {
	if PATH_CACHE == "" || hostModeGiven {
		return ""
	}
	return "[Cache] host_mode is not set: data files fetched from Shock locations are stored as regular files in the data directory (host_mode=master) and are not evicted; set host_mode=cache to keep them in cache_path"
}

// checkHostMode validates [Cache] host_mode: HostModeMaster or HostModeCache,
// the latter only with a cache_path.
func checkHostMode() error {
	switch HOST_MODE {
	case HostModeMaster:
		return nil
	case HostModeCache:
		if PATH_CACHE == "" {
			return fmt.Errorf("invalid [Cache] host_mode %q: needs [Cache] cache_path", HOST_MODE)
		}
		return nil
	}
	return fmt.Errorf("invalid [Cache] host_mode %q: use %q or %q", HOST_MODE, HostModeMaster, HostModeCache)
}

// checkCacheSettings validates the [Cache] settings used with a cache_path:
// cache_ttl must parse to a positive duration (the reaper, and with it the
// eviction for space, would not run otherwise) and the watermarks must
// satisfy 1 <= cache_low_watermark < cache_high_watermark <= 100.
func checkCacheSettings() error {
	if ParseTTL(CACHE_TTL) <= 0 {
		return fmt.Errorf("invalid [Cache] cache_ttl %q: expected a positive duration such as 24H, 7D, 30M or a number of hours", CACHE_TTL)
	}
	if CACHE_LOW_WATERMARK < 1 || CACHE_LOW_WATERMARK >= CACHE_HIGH_WATERMARK || CACHE_HIGH_WATERMARK > 100 {
		return fmt.Errorf("invalid [Cache] watermarks: need 1 <= cache_low_watermark (%d) < cache_high_watermark (%d) <= 100", CACHE_LOW_WATERMARK, CACHE_HIGH_WATERMARK)
	}
	return nil
}

// CheckAutoUploadRelease validates [Cache] auto_upload_release: when true
// it needs auto_upload=true, a default_location that Locations.yaml defines
// with type S3 and Persistent: true, and a cache_path. Initialize calls it
// after reading Locations.yaml.
func CheckAutoUploadRelease() error {
	if !AUTO_UPLOAD_RELEASE {
		return nil
	}
	if !AUTO_UPLOAD {
		return errors.New("invalid [Cache] auto_upload_release=true: needs [Cache] auto_upload=true")
	}
	if DEFAULT_LOCATION == "" {
		return errors.New("invalid [Cache] auto_upload_release=true: needs [Cache] default_location naming an S3 location of Locations.yaml")
	}
	loc, ok := LocationsMap[DEFAULT_LOCATION]
	if !ok || loc == nil {
		return fmt.Errorf("invalid [Cache] auto_upload_release=true: default_location %q is not defined in Locations.yaml", DEFAULT_LOCATION)
	}
	if loc.Type != "S3" {
		return fmt.Errorf("invalid [Cache] auto_upload_release=true: default_location %q has type %q, needs type S3", DEFAULT_LOCATION, loc.Type)
	}
	if !loc.Persistent {
		return fmt.Errorf("invalid [Cache] auto_upload_release=true: default_location %q is not Persistent: true in Locations.yaml (a copy whose only remote location is not persistent is never evicted, so nothing would be released)", DEFAULT_LOCATION)
	}
	if PATH_CACHE == "" {
		return errors.New("invalid [Cache] auto_upload_release=true: needs [Cache] cache_path (released data files are kept there as cached copies)")
	}
	return nil
}

// DeleteRemoteDelay is [Cache] delete_remote_delay as a duration, 0 if it is
// not set.
func DeleteRemoteDelay() time.Duration {
	return ParseTTL(DELETE_REMOTE_DELAY)
}

// CheckDeleteRemoteDelay validates [Cache] delete_remote_delay: empty, or a
// duration in the format of cache_ttl (0 is allowed and means no delay).
func CheckDeleteRemoteDelay() error {
	if DELETE_REMOTE_DELAY == "" {
		return nil
	}
	if m := TTLRegex.FindStringSubmatch(DELETE_REMOTE_DELAY); m == nil || (ParseTTL(DELETE_REMOTE_DELAY) == 0 && strings.Trim(m[1], "0") != "") {
		return fmt.Errorf("invalid [Cache] delete_remote_delay %q: expected a duration such as 14D, 24H, 30M or a number of hours", DELETE_REMOTE_DELAY)
	}
	return nil
}

// TTLRegex matches a cache TTL: a number with unit M, H or D, or a plain
// number of hours (the format of cache_ttl in older configurations).
var TTLRegex = regexp.MustCompile(`^(\d+)(M|H|D)?$`)

// ParseTTL parses a TTL string like "24H", "7D", "30M" into a time.Duration;
// a plain number ("1") means hours. It returns 0 for anything else, also for
// a value too large for a time.Duration (about 292 years).
func ParseTTL(ttlStr string) time.Duration {
	matches := TTLRegex.FindStringSubmatch(ttlStr)
	if matches == nil {
		return 0
	}
	value, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil {
		return 0
	}
	var unit time.Duration
	switch matches[2] {
	case "M":
		unit = time.Minute
	case "H", "":
		unit = time.Hour
	case "D":
		unit = 24 * time.Hour
	default:
		return 0
	}
	if value > int64(math.MaxInt64/unit) {
		return 0
	}
	return time.Duration(value) * unit
}

// IsDelegate reports whether username is listed in [Admin] delegates.
func IsDelegate(username string) bool {
	if username == "" {
		return false
	}
	for _, d := range Delegates {
		if d == username {
			return true
		}
	}
	return false
}

func CleanPath(p string) string {
	if p != "" {
		p, _ = filepath.Abs(p)
	}
	return p
}

// CleanPathList cleans each entry of a comma separated path list on its own.
// Empty entries are dropped; relative entries are kept relative.
func CleanPathList(list string) string {
	var cleaned []string
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, filepath.Clean(p))
		}
	}
	return strings.Join(cleaned, ",")
}

// readYAMLConfig read a YAML style config file with Shock configuration
// the file has to be a yaml file, currently for Locations only
func readYAMLConfig(filename string) (err error) {

	var conf Config

	source, err := ioutil.ReadFile(filename)
	if err != nil {
		return (err)
	}
	err = yaml.Unmarshal(source, &conf)
	if err != nil {
		return (err)
	}

	// create a global
	//var Locations Locations
	LocationsMap = make(map[string]*LocationConfig)

	for i, _ := range conf.Locations {
		loc := &conf.Locations[i]

		LocationsMap[loc.ID] = loc
	}

	return
}

// readYAMLTypesConfig read a YAML style config file with Shock configuration
// the file has to be a yaml file, currently for types only
func readYAMLTypesConfig(filename string) (err error) {

	var conf TConfig

	source, err := ioutil.ReadFile(filename)
	if err != nil {
		return (err)
	}
	err = yaml.Unmarshal(source, &conf)
	if err != nil {
		return (err)
	}

	// create a global
	//var Locations Locations
	TypesMap = make(map[string]*TypeConfig)

	for i, _ := range conf.Types {
		typeentry := &conf.Types[i]

		TypesMap[typeentry.ID] = typeentry
	}

	return
}
