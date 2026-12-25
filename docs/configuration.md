# Shock Configuration Guide

This document provides a comprehensive guide to configuring the Shock server, including all configuration options, file formats, and command-line arguments.

## Table of Contents

1. [Overview](#overview)
2. [Configuration File](#configuration-file)
3. [Command-line Arguments](#command-line-arguments)
4. [Locations Configuration](#locations-configuration)
5. [Types Configuration](#types-configuration)
6. [Data Migration and Caching](#data-migration-and-caching)
7. [Restore Functionality](#restore-functionality)
8. [Examples](#examples)

## Overview

The Shock configuration system consists of several components:

1. **Main Configuration File**: An INI-format file (typically `shock-server.conf`) that contains the core server settings
2. **Locations.yaml**: Defines storage locations for data migration and caching
3. **Types.yaml**: Defines node types and their priorities
4. **Command-line Arguments**: Override settings in the configuration files

Configuration files are typically located in the `/etc/shock.d/` directory, but can be specified with the `-conf` command-line argument.

## Configuration File

The main configuration file uses INI format with sections and key-value pairs. Below are the available sections and options:

### Syntax

- `key=value` or `key: value`; whitespace around keys and values, and indentation, is ignored.
- Lines starting with `#` or `;` are comments. Inside a value, `#` or `;` start a comment only when preceded by a space or tab (`password=abc#def` keeps the `#`).
- `%(name)s` is replaced by the value of `name` from the same section or from `[DEFAULT]`; `$VAR` and `${VAR}` in string values are replaced by environment variables.
- Quotes around values are kept as written (`key="x"` gives `"x"`), with two exceptions: a value starting with a backtick or with `"""` is quoted. The quotes are removed, and the value can span several lines up to the closing quote. If there is no closing quote, the file fails to load.
- A trailing `\` is part of the value; it does not continue the value on the next line.
- Booleans accept `t`, `true`, `y`, `yes`, `on`, `1` and `f`, `false`, `n`, `no`, `off`, `0` in any case. A boolean or integer value that cannot be parsed is logged as a warning and the default is used.
- Section and key names are case-sensitive. A section or key that is not listed below stops the server at startup with an error naming it. Exceptions: keys in `[DEFAULT]` (substitution variables) and in `[Node-Indices]`.

Changes from the parser used before Shock switched to go-ini:

- Lines starting with `rem` are no longer comments; earlier, such lines (including keys like `remote_...`) were ignored.
- Multi-line values are not supported. A line without `=` or `:` used to be appended to the previous value; now the file fails to load.
- Values starting with a backtick or `"""` are handled as described above; earlier they were taken literally.

### [Admin]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| email | string | "" | Administrator email address |
| users | string | "" | Comma-separated list of admin users |

### [Anonymous]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| read | bool | true | Allow anonymous read access |
| write | bool | false | Allow anonymous write access |
| delete | bool | false | Allow anonymous delete access |

### [Address]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| api-ip | string | "0.0.0.0" | IP address to bind the API server |
| api-port | int | 7445 | Port for the API server |
| cors_origins | string | "" | Comma-separated list of browser origins (e.g. `https://app.example.org`) allowed for CORS. A request whose `Origin` matches an entry exactly gets `Access-Control-Allow-Origin: <origin>` and `Vary: Origin`. Empty sends no CORS headers |

### [External]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| api-url | string | "http://localhost" | External URL for the API |

### [Auth]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| basic | bool | false | Enable basic authentication |
| bvbrc | bool | false | Accept signed BV-BRC tokens (`Authorization: OAuth\|Bearer <token>`) |
| bvbrc_issuers | string | the two production servers | Comma-separated https key URLs whose BV-BRC tokens are accepted. The BV-BRC alpha and beta servers are not accepted unless listed here, e.g. on a development server. With `bvbrc=true` an empty list or an invalid URL stops the server at start |
| service_tokens_file | string | "" | File with the keys of Shock-local service accounts, mode 0600; read again when it changes. See [Authorization](API/Authorization.md) |
| trusted_proxies | string | "" | Comma-separated addresses or networks of reverse proxies in front of Shock. For requests from them the client's address is the last one in `X-Forwarded-For`; used for the `from=` limits and the last use of service and personal API keys. List only proxies that set or extend this header themselves |
| oidc_providers | string | "" | OpenID Connect providers whose ID tokens are accepted: comma-separated `<label> <issuer URL> <client id> [<client id> ...]` entries, e.g. `google https://accounts.google.com 1234.apps.googleusercontent.com`. See [Authorization](API/Authorization.md) |
| oidc_signup | bool | false | Let every account of an oidc provider log in. When off, only accounts that have a user record here can: those granted access to a node, or linked to another account |
| account_links | bool | false | Let users link several logins to one account (`/user/links`) |
| api_keys | bool | false | Let users make personal API keys for their own programs (`/user/keys`). See [Authorization](API/Authorization.md) |
| globus_token_url | string | "" | Globus token URL for authentication |
| globus_profile_url | string | "" | Globus profile URL for authentication |
| oauth_urls | string | "" | Comma-separated list of OAuth URLs |
| oauth_bearers | string | "" | Comma-separated list of OAuth bearers |
| cache_timeout | int | 60 | Authentication cache timeout in minutes |
| use_auth | bool | true | Enable authentication (disable for debugging) |

### [Runtime]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| expire_wait | int | 60 | Wait time for reaper in minutes |
| collect_data_holders | bool | false | Let the NodeReaper remove data holders (deleted nodes kept because copy or subset nodes used their data file) that no node uses any more and that are older than a day. Such leftovers arise only when the removal with the last copy node could not run (crash, node busy). Off: they stay and are logged at the time. The pass reads the holders with a query on `data_holder_since`, which has no index: on a large collection create a sparse index on it first. Do not turn it on right after a `-reload` or a restore that reported failures: a holder whose copy nodes are not back in the database looks unused |
| GOMAXPROCS | string | "" | Number of CPU cores to use (empty uses Go default) |
| max_revisions | int | 3 | Maximum number of node revisions to keep (values < 0 mean keep all) |
| max_unpack_entries | int | 100000 | Most entries an archive unpacked into nodes (`POST /node` with `unpack_node`) may have. Every entry counts: files, directories, hidden files and links (the last two are skipped). An archive with more entries is refused with 400 and nothing is created. 0 means no limit; negative values stop the server at startup |
| max_unpack_bytes | int | 1099511627776 (1 TiB) | Most bytes one archive unpack may write, counted on the uncompressed data actually written (not on the sizes in the archive headers). When the limit is passed the unpack stops, the files written so far are removed, no node is created and the request gets 400. 0 means no limit; negative values stop the server at startup |
| max_requests | int | 0 | Most requests served at the same time. A further request is not queued; it is answered `503` with a `Retry-After` header. `0` means no limit. Long uploads and downloads count for as long as they run, so set it well above the number of transfers expected in parallel. |
| max_upload_bytes | int | 0 | Most bytes the files of one request may have together, counted on the data as stored (after decompression of a `gzip` or `bzip2` upload, and for a file fetched with `upload_url`). A larger upload is answered `413` and nothing of it is kept. It limits one request, not one node: a node uploaded in parts can be larger. `0` means no limit. |
| io_stall_timeout | int | 3600 | Seconds after which a request fails whose client neither sends request body nor takes response data. The time of a whole request is not limited, and time in which the server itself works (checking an upload, fetching a file from a remote location) does not count. `0` means no limit. Fixed and independent of this: a client has 30 seconds to send its request headers (64 KiB at most), and when the server answers a request whose body it has not read to the end (an early error answer), the client has 30 seconds to send the rest; then the connection is closed. |

### [Log]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| perf_log | bool | false | Enable performance logging |
| rotate | bool | true | Enable log rotation |
| logoutput | string | "both" | Log output destination: "console", "file", or "both" |
| trace | bool | false | Enable trace logging |
| debuglevel | int | 0 | Debug level (0-3) |

### [Mongodb]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| attribute_indexes | string | "" | Comma-separated list of attribute indexes |
| database | string | "ShockDB" | MongoDB database name |
| hosts | string | "mongo" | MongoDB host(s): comma-separated host:port list or mongodb:// / mongodb+srv:// URL (see mongodb.md) |
| password | string | "" | MongoDB password |
| user | string | "" | MongoDB username |

### [Node-Indices]
Custom node indices can be defined in this section. Each index can have the following options:
- unique: true/false
- dropDups: true/false
- sparse: true/false

Example:
```
[Node-Indices]
name=unique:true,dropDups:true,sparse:false
```

### [Paths]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| site | string | "/usr/local/shock/site" | Path to site files |
| data | string | "/usr/local/shock/data" | Path to data files |
| logs | string | "/var/log/shock" | Path to log files |
| local_paths | string | "/var/tmp" | Comma-separated allow-list of absolute directories from which files can be imported with server-side path uploads (`path=` with `action=copy_file`, `move_file` or `keep_file`). Symlinks are resolved and the resolved file must lie inside an allowed directory. Relative entries are ignored. Empty means path import is disabled |
| pidfile | string | "" | Path to PID file |

### [Uploads]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| url | bool | false | Allow `upload_url`: the server fetches the file from a remote URL. If false, requests with `upload_url` get 400 |
| ftp | bool | false | Also allow `ftp://` sources for `upload_url` (anonymous, binary mode) |
| download_post | bool | false | Allow `download_post`: the server posts node files to a remote Shock URL, without credentials. If false, such requests get 400 |

### [Debug]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| pprof | bool | false | Serve `net/http/pprof` under `/debug/pprof/` on a separate listener at `api-ip:6060`. It is never served on the API port |

### [Cache]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| cache_path | string | "" | Path to cache directory. If set, the system will function as a cache |
| cache_ttl | string | "24H" | Time without access after which the cached copy of a node's data file is evicted (data symlink and cache file only; idx/ and .bson stay). Only if the node exists, has md5 and a stored Persistent location of type S3 or Azure (Shock locations never count, in any spelling), no other node references its data file, and the node is not locked, in transit or pinned. Orphan cache dirs are never deleted by the reaper. Formats: `30M` (minutes), `24H` (hours), `7D` (days); a plain number (`1`) means hours. With `cache_path` set, an empty or invalid value stops the server at startup. The reaper runs every `min(cache_ttl/4, expire_wait minutes)`, at least once a minute |
| cache_high_watermark | int | 95 | Disk usage (percent, as `df` reports it) of the filesystem holding `cache_path` at which the reaper, after the TTL pass, evicts cached copies before their TTL: least recently used first (creation time if never read), each tried once per pass, with every condition of `cache_ttl` except the age, and never a copy used within the last hour. It stops as soon as usage falls below `cache_low_watermark` and logs a warning if it could not get there. Linux only; elsewhere the check is off |
| cache_low_watermark | int | 90 | Disk usage (percent) at which eviction for space stops. With `cache_path` set the server refuses to start unless 1 <= low < high <= 100 |
| auto_upload | bool | false | Automatically upload files to the default remote location after creation |
| auto_upload_release | bool | false | After a verified auto-upload, turn the local data file into a cached copy in `cache_path` (evictable, fetched again from S3 on read). Needs `auto_upload=true`, a `default_location` of type S3 with `Persistent: true` and `cache_path`, else the server does not start. See caching_and_data_migration.md |
| auto_upload_node_dir | bool | true | With `auto_upload` and a `default_location` of type S3: also upload one more object per node, `<id>.node.zip` (the node directory without the data file: `idx/`, `<id>.subset.idx`, `<id>.bson`), for every node type, and upload it again in the background when it changes. State in the collection `NodeArchives`; nodes stored before are marked with `PUT /node?archive_all` (admin). No effect without `auto_upload` or with a default location of another type. See caching_and_data_migration.md |
| default_location | string | "" | Location ID (from Locations.yaml) used as the target for auto-upload |
| upload_workers | int | 3 | Number of concurrent upload workers for auto-upload |
| delete_remote | bool | false | When a node is deleted or expires, delete its object `<id>.data` (and its node archive `<id>.node.zip`, see `auto_upload_node_dir`) in the background at every S3 location where it is stored, except locations with `KeepOnNodeDelete: true` (or with the bucket and URL of such a location) and nodes whose data file is shared (copy, subset and virtual nodes, nodes whose data file copy nodes use). Pending deletes are kept in the collection `RemoteDeletes`. See caching_and_data_migration.md |
| delete_remote_delay | string | (not kept) | With `delete_remote`: keep the objects of a deleted or expired node at the S3 locations for this long before they are deleted, e.g. `14D`, `24H`, `30M` or a number of hours. During that time the node's data file and archive are still in the bucket (see "Deleting remote objects with the node" in caching_and_data_migration.md for what a restore needs); a node record that exists again when the time is over keeps its objects. The delay of a queued delete is the one configured when the node was deleted. |
| s3_go_client | bool | false | Talk to S3 locations from the server itself (AWS SDK for Go): HEAD, delete, upload and download. Without it the scripts `boto-s3-upload.py`, `boto-s3-download.py` and `boto-s3-delete.py` do that. The outcomes are the same: the same multipart threshold and part size (so the same ETags), the same confirmation of an upload, the same time limit for node archives (a multipart upload that runs into it may take up to a minute longer to end, because it is aborted in the store). Differences: the location needs `AuthKey` and `SecretKey` in Locations.yaml, because the `AWS_*` environment variables, the shared AWS configuration files and instance roles are not used (so also no `AWS_CA_BUNDLE`; the system certificates are used); without the keys every request for that location fails as "no answer". A 307 or 308 redirect of the store is followed. The bucket is always addressed in path style (`URL/bucket/key`), and an empty `Region` means `us-east-1`. A download is one request (no parallel ranges). A try ends if no data arrives for 5 minutes; a failed try is started again from the beginning, three tries in all, except when the store answered that the object is missing or refused the request, or when the local file could not be written. The md5 is computed while writing, not by reading the file again. A plain download of the whole data file (`?download` or `?download_raw` without `seek`, `length`, `index`, and without a `filter` or `compression` the server knows; not a preauth download, not a subset or virtual node or a `keep_file` import; the node has an md5 and is not empty; `cache_path` is set) whose cached copy was evicted is answered while the file is fetched: the first bytes are sent as soon as the store sends them, not after the last. This happens only if the store announces the size of the node and the ETag this server recorded when it released the data file; otherwise, and for every other kind of read, the request waits until the file is in place, as without this option. The bytes are sent before the file is checked: the server sends the last byte only after the fetch has ended with the md5 of the node and the bytes of this response have the md5 (and the sha256, if the node has one) of the node. If not, or if the fetch fails, the connection is cut, so the client receives fewer bytes than the `Content-Length` and must treat the download as failed; a client should also compare the checksum itself. If a try of the fetch breaks off and starts again, the response pauses until the file has grown back to where it was. If the new try gets another object than recorded, or all tries at this location fail, the connection is cut, also when the node has a further location from which the fetch then succeeds: the client has to ask again. A client that does not compare the length of what it received with the `Content-Length` (some older HTTP libraries) takes such a response for complete; before, it got a 500. A reader that is slow keeps the space of a copy that is evicted meanwhile until it has finished. A multipart upload sends 4 parts at a time and is aborted if it fails; an upload ends as failed if the store takes no data for 10 minutes, and if the file has another size at the end than at the start. In the log, a failed request shows the answer of the store as the SDK reports it (one line, at most 500 bytes), not the stderr of a script |

### [Migrate]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| min_replica_count | int | 2 | Minimum number of locations required before enabling local Node file deletion |
| node_migration | bool | false | Enable node migration to remote locations |
| node_data_removal | bool | false | Enable removal of data for nodes with at least MIN_REPLICA_COUNT copies |

### [SSL]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| enable | bool | false | Enable SSL |
| key | string | "" | Path to SSL key file |
| cert | string | "" | Path to SSL certificate file |

### [Other]
| Option | Type | Default | Description |
|--------|------|---------|-------------|
| reload | string | "" | Path or URL to shock data (WARNING: this will drop all current data). Also migrates old installations, see [migration.md](./migration.md) |
| conf | string | "shock-server.conf" | Path to config file |
| no_config | bool | false | Do not use config file |
| force_yes | bool | false | Force yes to all prompts |
| version | bool | false | Show version |
| fullhelp | bool | false | Show detailed usage without "--" prefixes |
| help | bool | false | Show usage |
| debug_auth | bool | false | Enable more detailed reasons for rejected auth (for debugging) |

## Command-line Arguments

All configuration options can be overridden with command-line arguments. The format is:

```bash
shock-server --option=value
```

For example:

```bash
shock-server --conf=/path/to/shock-server.conf --api-port=8080
```

Common command-line arguments:

- `--conf`: Path to the configuration file
- `--no_config`: Do not use a configuration file
- `--api-port`: Port for the API server
- `--api-ip`: IP address to bind the API server
- `--node_migration`: Enable node migration to remote locations
- `--node_data_removal`: Enable removal of data for nodes with at least MIN_REPLICA_COUNT copies
- `--min_replica_count`: Minimum number of locations required before enabling local Node file deletion
- `--cache_path`: Path to cache directory
- `--expire_wait`: Wait time for reaper in minutes

## Locations Configuration

The Locations.yaml file defines storage locations for data migration and caching. It is located in the same directory as the main configuration file.

### Format

```yaml
Locations:
  - ID: "location_id"
    Type: "location_type"
    Description: "description"
    URL: "url"
    AuthKey: "auth_key"
    SecretKey: "secret_key"
    Bucket: "bucket_name"
    Persistent: true/false
    Region: "region"
    Priority: priority_value
    MinPriority: min_priority_value
    Tier: tier_value
    Cost: cost_value
    # Additional type-specific fields
```

### Common Fields

| Field | Description |
|-------|-------------|
| ID | Unique identifier for the location |
| Type | Type of storage location (S3, Shock, TSM, etc.) |
| Description | Human-readable description |
| URL | URL for the storage location |
| AuthKey | Authentication key |
| SecretKey | Secret key for authentication |
| Persistent | Whether this is a valid long-term storage location |
| Priority | Location priority for pushing files upstream (0 is lowest, 100 highest) |
| MinPriority | Minimum node priority level for this location |
| Tier | Storage tier (0=cache, 3=SSD, 5=disk, 10=tape archive) |
| Cost | Cost per GB for this store (default=0) |
| KeepOnNodeDelete | Keep the objects at this location when their node is deleted or expires, also with `[Cache] delete_remote = true` (default false). Also keeps the objects of any S3 location with the same bucket and URL. The key is case-sensitive; with `delete_remote` on, the startup log says per S3 location whether objects are deleted or kept |

### Type-Specific Fields

#### S3 Location
```yaml
Bucket: "bucket_name"
Region: "region"
```

#### Azure Location
```yaml
Account: "account_name"
Container: "container_name"
```

#### Google Cloud Location
```yaml
Project: "project_name"
```

The server does not fetch from Google Cloud Storage itself: a node whose only copy is there has to be restored with a script.

#### IRods Location
```yaml
Zone: "zone"
User: "user"
Password: "password"
Hostname: "hostname"
Port: port_number
```

#### Glacier Location
```yaml
Vault: "vault_name"
```

### Example Locations.yaml

```yaml
Locations:
  - ID: "S3"
    Type: "S3"
    Description: "Example S3 Service"
    URL: "https://s3.example.com"
    AuthKey: "some_key"
    SecretKey: "another_key"
    Bucket: "mybucket1"
    Persistent: true
    Region: "us-east-1"
    Priority: 0
    Tier: 5
    Cost: 0
    MinPriority: 7
  - ID: "S3SSD"
    Type: "S3"
    Description: "Example_S3_SSD Service"
    URL: "https://s3-ssd.example.com"
    AuthKey: "yet_another_key"
    SecretKey: "yet_another_nother_key"
    Bucket: "ssd"
    Persistent: true
    Region: "us-east-1"
    Priority: 0
    Tier: 3
    Cost: 0
  - ID: "shock"
    Type: "shock"
    Description: "shock service"
    URL: "shock.example.org"
    AuthKey: ""
    SecretKey: ""
    Prefix: ""
    Priority: 0
    Tier: 5
    Cost: 0
  - ID: "tsm"
    Type: "tsm_archive"
    Description: "archive service"
    URL: ""
    AuthKey: ""
    SecretKey: ""
    Prefix: ""
    Recoverycommand: "dsmc restore %ID% -latest"
    Priority: 0
    Tier: 10
    Cost: 0
```

## Types Configuration

The Types.yaml file defines node types and their priorities. It is located in the same directory as the main configuration file.

### Format

```yaml
Types:
  - ID: "type_id"
    Description: "description"
    Priority: priority_value
    Data-Types:
      - data_type1
      - data_type2
```

### Fields

| Field | Description |
|-------|-------------|
| ID | Unique identifier for the type |
| Description | Human-readable description |
| Priority | Priority value for the type (0 is lowest, higher values indicate higher priority) |
| Data-Types | List of data types associated with this type |

### Example Types.yaml

```yaml
Types:
  - ID: "default"
    Description: "default"
    Priority: 0
  - ID: "temp"
    Description: "temporary file"
    Priority: 0
  - ID: "metagenome"
    Description: "MG-RAST metagenome"
    Priority: 9
    Data-Types:
      - fa
      - fasta
      - fastq
      - fq
      - bam
      - sam
  - ID: "image"
    Description: "image file"
    Priority: 1
    Data-Types:
      - jpeg
      - jpg
      - gif
      - tif
      - png
```

## Data Migration and Caching

Shock supports data migration to remote locations and caching of data from remote locations.

### Data Migration

Data migration is controlled by the following configuration options:

- `node_migration`: Enable node migration to remote locations
- `node_data_removal`: Enable removal of data for nodes with at least MIN_REPLICA_COUNT copies
- `min_replica_count`: Minimum number of locations required before enabling local Node file deletion

When `node_migration` is enabled, Shock will attempt to migrate data to remote locations defined in Locations.yaml. The migration process is based on the following algorithm:

1. From the locations with the highest `Priority`, the lowest `Cost` location will be used first
2. For each Node, the `MinPriority` value is checked to ensure no temporary files are moved to remote locations
3. The `Tier` value describes the cost for staging the file back (lower tier values are faster)

### Caching

Caching is controlled by the `cache_path` configuration option. If this option is set, Shock will function as a cache and attempt to download nodes present in MongoDB that are not present on local disk from one of the configured Locations.

When a node is requested and not found locally, Shock will:

1. Check if the node exists in MongoDB
2. If it does, check if it has a location entry pointing to a remote location
3. Download the node data from the remote location
4. Store it in the `cache_path` directory
5. Serve the data to the client

Cached items are kept in the cache hierarchy for a configurable time period (default is 24 hours).

When the filesystem holding the cache fills up to `cache_high_watermark` (default 95%), the reaper also evicts cached copies that have not reached their TTL, least recently used first, until usage is below `cache_low_watermark` (default 90%). Copies used within the last hour, and copies the TTL reaper would keep (no md5 or fetchable location, referenced by another node, locked, in transit or pinned), are never evicted.

Requests that need the data file of a node whose cached copy was evicted:

- `copy_data` and `parent_node` (POST and PUT) lock the node that owns the data file and download it again before the new node is saved. If it cannot be downloaded (no fetchable location, or the cache dir is pinned), the request fails with 503 and no node is created; a source node that is gone, also an unknown id, gives 404; a database error looking it up gives 500.
- `DELETE` of a node whose data file is used by copy or subset nodes does not download or move anything, also when the data file is evicted: the node is gone for the API (404), and is kept internally as the *data holder* of that file until the last node using it is deleted (see "Data holder" in caching_and_data_migration.md). Count them with `db.Nodes.countDocuments({data_holder_since: {$exists: true}})`. A server older than this feature shows such nodes as ordinary nodes without owner and attributes: do not run one on a database that has data holders, and never old and new servers on one database.

Upgrade note: deploy the new binary before adding `cache_high_watermark`/`cache_low_watermark` to the configuration; also make sure `cache_ttl` is valid (or unset, for the 24H default) where `cache_path` is set, as the new binary refuses to start otherwise.

## Restore Functionality

Shock supports restoring data from archive locations like tape storage. This is controlled by the following node properties:

- `Restore`: Boolean flag indicating whether a node has been marked for restoring from an external location

When a node is marked for restore, Shock will attempt to retrieve it from the archive location. This is particularly useful for tape-based storage systems like IBM Tivoli Storage Manager (TSM).

### Restore Process

1. A node is marked for restore using the `SetRestore()` method
2. External scripts (like `tsm_restore.sh`) are used to retrieve the data from the archive location
3. Once the data is restored, the `UnSetRestore()` method is called to indicate that the restore has been completed

## Examples

### Basic Configuration

```ini
[Admin]
email = admin@example.com
users = admin1,admin2

[Address]
api-ip = 0.0.0.0
api-port = 7445

[Mongodb]
hosts = localhost
database = ShockDB

[Paths]
site = /usr/local/shock/site
data = /usr/local/shock/data
logs = /var/log/shock
```

### Enabling Data Migration

```ini
[Migrate]
min_replica_count = 2
node_migration = true
node_data_removal = true
```

### Enabling Caching

```ini
[Cache]
cache_path = /usr/local/shock/cache
cache_ttl = 24H
cache_high_watermark = 95
cache_low_watermark = 90
```

### Running Shock Server

To run the Shock server with a specific configuration file:

```bash
shock-server -conf /path/to/shock-server.conf
```

With Docker Compose (recommended):

```bash
docker-compose up -d
```

The included `docker-compose.yml` starts both Shock and MongoDB with the correct networking. For S3-compatible storage with MinIO, use `docker-compose.minio.yml` instead. See the [building guide](./building.md) for details.

### Data Migration Example

To enable data migration with a short expiration wait time:

```bash
shock-server --conf=/path/to/shock-server.conf --node_migration=true --expire_wait=1
```

This will start the Shock server with data migration enabled and set the expiration wait time to 1 minute, which is useful for testing as it avoids having to wait for hours until the NodeReaper starts moving files.
