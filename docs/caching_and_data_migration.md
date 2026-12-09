# Shock Setup for caching and data migration (new options with v2.0)

Author: Folker Meyer (folker@anl.gov)


## Caching

If started with a `--cache_path=/usr/local/shock/cache` or configured with a `PATH_CACHE` Shock will attempt download data present in Mongo from remote locations e.g. an S3 server. For this to work the Locations.yaml needs to provide the required details (URL, Auth, Bucket, Region, etc) *and* the node has to have a location entry pointing to said remote store.

It is useful to start Shock with `--expire_wait=1 ` to avoid having to wait for hours until the NodeReaper starts moving files, removing cached items or expiring files.

### Example:

This example assumes _no AUTH_, not something you want to try outside testing scenarios.

##### Preparation

Locations.yaml content:
~~~~
Locations:
 -  ID: "S3test1"
    Type: "S3"
    Description: "Example S3 Service "
    URL: "https://s3.example.com"
    AuthKey: "some_key"
    SecretKey: "another_key"
    Bucket: "mybucket1"
    Persistent: true
    Region: "us-east-1"
    Priority: 100
    MinPriority: 7
    Tier: 5
    Cost: 0
~~~~

Return of the `curl -X GET "localhost:7445/location/anls3_mgrast/info" | jq .`
~~~~
{
  "status": 200,
  "data": {
    "ID": "anls3_mgrast",
    "Description": "Argonne S3 Service bucket for MG-RAST",
    "type": "S3",
    "url": "https://s3.it.anl.gov:18082",
    "persistent": true,
    "priority": 0,
    "minpriority": 7,
    "tier": 5,
    "cost": 0,
    "bucket": "mgrast",
    "region": "us-east-1",
    "recoverycommand": ""
  },
  "error": null
}
~~~~

#### Configure the node to be aware of the remote location
setting a remote location for node 96576d58-6e2d-4bf5-8edf-8224cf29291c on a Shock server running on localhost
~~~~
curl -X POST -H 'Authorization: <secret>'  -H "Content-Type: application/json"  "localhost:7445/node/96576d58-6e2d-4bf5-8edf-8224cf29291c/locations/" -d '{"id":"S3test1" }
~~~~

#### Move data manually to remote location
Now you need to ensure that the file 96576d58-6e2d-4bf5-8edf-8224cf29291c.data exist on _S3test1_ and the credentials and config in Locations.yaml is correct. 
If present any indix files should be uploaded as a zipped archive named 96576d58-6e2d-4bf5-8edf-8224cf29291c.idx.zip to the same location.

We provide scripts for the node data (and index movement) that you can adapt to your needs.

#### Remove the local files and observe the Shock server download the _missing_ data seamlessly
The following command will download the _missing_ data item and create a local copy in PATH_CACHE (default: /usr/local/shock/cache)
~~~~
curl -X GET "localhost:7445/node/96576d58-6e2d-4bf5-8edf-8224cf29291c?download"
~~~~

#### Cache maintenance

Cached items (and their index files) are kept in the cache hierarchy for the duration specified by `cache_ttl` (default: 24 hours). The CacheReaper runs every `min(cache_ttl/4, expire_wait minutes)` (at least once a minute) and removes cached copies not used within their TTL. It also evicts copies early when the cache filesystem is too full (see [Disk usage watermarks](#disk-usage-watermarks)).

### Cache TTL

The `cache_ttl` configuration option controls how long cached files remain before they are eligible for eviction. It supports three time unit suffixes:

| Format | Meaning | Example |
|--------|---------|---------|
| `M` | Minutes | `30M` = 30 minutes |
| `H` | Hours | `24H` = 24 hours (default) |
| `D` | Days | `7D` = 7 days |

Set `cache_ttl` in the `[Cache]` section of the configuration file:

```ini
[Cache]
cache_path = /usr/local/shock/cache
cache_ttl = 24H
```

With `cache_path` set, an empty or malformed `cache_ttl` stops the server at startup.

Only the data symlink and the cache file are removed; `idx/` and the `.bson` stay. A copy is evicted only if the node exists, has an md5 and a stored Persistent location of type `S3` or `Azure` (a `Shock` location never counts, in any spelling; reading a node still downloads from it), no other node references its data file, and the node is not locked, in transit or pinned. Orphan cache directories are never deleted by the reaper.

### Disk usage watermarks

| Option | Default | Meaning |
|--------|---------|---------|
| `cache_high_watermark` | 95 | Usage (percent, as `df` computes it) of the filesystem holding `cache_path` at which eviction for space starts |
| `cache_low_watermark` | 90 | Usage at which it stops |

After the TTL pass, if usage is at or above the high watermark, the reaper evicts cached copies least recently used first (by last access, or creation time if never read), trying each copy once per pass and measuring usage again after each eviction. It stops as soon as usage is below the low watermark, logs what it evicted and skipped, and warns if usage is still at or above the low watermark. All conditions of the TTL reaper apply except the TTL itself; copies used within the last hour are never evicted. The check needs Linux (`statfs`); on other systems it is off. With `cache_path` set the server refuses to start unless 1 <= low < high <= 100.

```ini
[Cache]
cache_high_watermark = 95
cache_low_watermark = 90
```

### Requests needing an evicted data file

- `copy_data` / `parent_node` (POST and PUT): Shock locks the node owning the data file and downloads it again before the new node is saved. If that is not possible (no fetchable location, or the cache directory is pinned), or the node owning the data file stays locked by another request for about 5 seconds, the request fails with **503** and no node is created. A source that is deleted meanwhile gives **404**.
- `DELETE` of a node whose data file copy nodes use: Shock does not download. If the data file is missing (e.g. evicted) the delete is refused with **409** naming the nodes that use it; read the node once (`GET /node/<id>?download`) and retry. If its cache directory is pinned for a copy node, reading cannot restore the file and the message says so; an administrator has to restore it.

Upgrade note: deploy the binary before the configuration that sets the watermark keys.

### Auto-Upload

When `auto_upload` is enabled, Shock automatically uploads newly created node files to a remote storage location. This is configured with the following options in the `[Cache]` section:

```ini
[Cache]
auto_upload = true
default_location = s3
upload_workers = 3
```

- `auto_upload`: Enable automatic upload of files to the default remote location.
- `default_location`: The Location ID (as defined in `Locations.yaml`) that receives the uploaded files.
- `upload_workers`: Number of concurrent upload workers (default: 3).

When a file is uploaded to Shock, the auto-upload workers will asynchronously copy it to the configured remote location. The node's `locations` field is updated once the upload completes.

### S3 as primary store (`auto_upload_release`)

With `auto_upload_release = true` the S3 location becomes the primary home of node data and the local disk only a cache. After an auto-upload has been verified (the uploaded size matches) and the node has been saved with `{"id": <default_location>, "stored": true}`, the worker moves the local data file into the cache. A worker that finds the node already marked stored at `default_location` (the flag can also be set with `POST /node/{id}/locations`) first confirms the object with a HEAD request (`boto-s3-upload.py --verify-only`): if it is there, the upload is skipped and the file released; if it cannot be confirmed, the node is uploaded like any other. Right before every release the worker confirms the object again; if that fails, the file stays for now (logged at info level) and the release is tried again later (see below). The file goes to `cache_path/aa/bb/cc/<id>/<id>.data`, the data path becomes a symlink to it, and the copy is registered with the cache. This is the same state a download from S3 leaves, so from then on the file is a cached copy. Reads go through the symlink. The CacheReaper evicts the copy after `cache_ttl`, or when disk usage passes the watermark, under the usual conditions (for example, no copy node references it). After an eviction, the next read downloads the file from S3 again.

```ini
[Cache]
cache_path = /usr/local/shock/cache
auto_upload = true
default_location = s3
auto_upload_release = true
```

- Requirements (checked at startup, the server refuses to start otherwise): `auto_upload = true`, a `default_location` defined in `Locations.yaml` with `Type: S3` and `Persistent: true` (without it a copy could never be evicted, so nothing would be released), and a `cache_path`.
- What "confirmed" means: `--verify-only` prints `<size> <ETag>` of the object (only the size if the store returns no ETag). The size must equal the node's. For an object uploaded in one part the ETag is the md5 of its content: if the ETag is 32 hex digits, it must also equal the node's md5, otherwise the object is not confirmed. A multipart ETag (`<hex>-<parts>`; boto3 uploads files of 8 MB and more in parts) says nothing about the content, so these objects are confirmed by size only. Note: with SSE-KMS or SSE-C encryption the ETag of a single-part object is 32 hex digits but not the md5; objects in such a bucket are never confirmed, so `auto_upload_release` does not release anything there.
- Limitation: the upload itself compares only the size, and for multipart objects so does the check before a release. A download checks the md5 of what it received against the node, so a corrupt multipart object is detected only when the file is read again after an eviction, and is then not served.
- When a boto3 script fails, the end of what it wrote to stderr (at most 500 bytes) is part of the logged error. The scripts do not print credentials.
- A file stays where it is (logged at debug level) if the node has no md5, is virtual, does not own its data file (copy/subset node, `keep_file` import), its data file is not a regular file in the data directory, the node's size does not match the file, an upload or index build holds a lock on the node, or the node's cache directory is pinned. Nothing is released when the upload failed or could not be verified. A release refused because of an upload or index lock, because the node is being transferred, because the worker could not get the node lock, or because the object could not be confirmed (which may be a network error) is tried again after 5 minutes, up to 3 attempts in all; the other reasons are final. A retry of a node whose object still cannot be confirmed uploads it again.
- Index files (`idx/`) are not uploaded and stay in the data directory.
- On one filesystem the file gets its cache name by a hard link. Across filesystems it is copied to a temporary file in the cache directory and its size is checked. Then the data file is replaced by the symlink in one rename. The data path always holds the complete file. The cache file gets the current time as modification time, which the cache counts the TTL from after a restart. If the server stops in between, the cache directory may hold an extra name of the file or a temporary `.release-*.tmp` file; the next release attempt of the node (only if it is queued again) removes the temporary files, completes the release with a leftover cache file that is the data file itself (the hard link) or has its size and the node's md5 (the copy), and removes any other file at that name.
- Limitation: the upload queue lives only in memory (1000 entries). Nodes still queued when the server stops, or dropped because the queue was full (logged as `Upload queue full`), are never uploaded and so never released. They stay as regular files in the data directory. Only regular uploads (also `upload_url` and archive unpacking), path imports (`copy_file`, `move_file`, `keep_file`) and completed parts uploads are queued.
- After an eviction, a read downloads the file again: downloads, index builds (also `bai`), `?index=bai` samtools requests, `download_post` and archive unpacking. `?export` of the node returns 404 until such a read has restored the file. A peer that pulls the node through a `Shock` location therefore fails meanwhile.

### MinIO as S3 Backend

[MinIO](https://min.io/) is an S3-compatible object store that can be used as a local development and testing backend for Shock's S3 storage features. The repository includes a ready-to-use Docker Compose stack:

```bash
docker-compose -f docker-compose.minio.yml up -d shock-mongo shock-minio shock-minio-init shock-server
```

This starts:
- **MinIO** on port 9000 (API) and 9001 (console) with default credentials `minioadmin`/`minioadmin`
- **MongoDB** for metadata storage
- **Shock** configured with cache-to-S3 auto-upload pointing at MinIO

The MinIO Locations.yaml entry looks like:

```yaml
Locations:
  - ID: "s3"
    Type: "S3"
    Description: "Local MinIO S3"
    URL: "http://shock-minio:9000"
    AuthKey: "minioadmin"
    SecretKey: "minioadmin"
    Bucket: "shock-data"
    Persistent: true
    Region: "us-east-1"
    Priority: 100
    MinPriority: 0
    Tier: 5
    Cost: 0
```

See `test/config.d-minio/` for example configuration files used in integration testing.

## Data migration
Turn on _NODE_MIGRATION_ (e.g.  `--node_migration=true`) to create sets of files to be uploaded to remote locations.

Looking at the Location definition above (Locations.yaml):
~~~~
    Priority: 0
    MinPriority: 7
    Tier: 5
    Cost: 0
~~~~
Four settings determine the behavior of the node Migration.

Algorithm:
* From the locations with the highest `Priority` the lowest `Cost` location will be used first. If uploading failes, the next location will be tried.
* For each Node, the `MinPriority` value is checked to ensure no temporary files are moved to remote locations (unless desired). 
* The tier value describes the cost for staging the file back e.g. `Tier: 5 ` stores is slower than e.g. a `Tier: 3 ` store.



## Data file deletion
Turn on _NODE_DATA_REMOVAL_ (e.g. `--node_data_removal==true`).

If there are at least *MIN_REPLICA_COUNT* copies in the *Persistent* Locations, nodes (and their indices) can be removed from the the local disk. 
The NodeReaper will after expiring nodes that have reached their TTL and outputting nodes for migration, remove data matching the requirements above.

## Data migration

To migrate data a plug-in architecture is used (see `/scripts` in this repo). We provide a number of generic scripts but expect adopters to create their own/modify these scripts. 
The status of each node is (as usual) maintained in the Mongo database.

The location resource provides four calls to support a set of external migration tools. We provide tools for S3 and TSM at this time.

We note that externalizing the data migration we enabled massive scaling and allowed for the Shock server to remain lean.


### Server resources
#### `curl -X GET "localhost:7445/location/S3/info"`

will yield a JSON dump  information on the location itself
~~~~
{
  "status": 200,
  "data": {
    "ID": "S3",
    "Description": "Example S3 Service ",
    "type": "S3",
    "url": "https://s3.example.com",
    "persistent": true,
    "priority": 0,
    "minpriority": 7,
    "tier": 5,
    "cost": 0,
    "bucket": "mgrast",
    "region": "us-east-1",
    "recoverycommand": ""
  },
  "error": null
}
~~~~
#### `curl -X GET "localhost:7445/location/S3/missing`
This is the most important call for the data migration system. It lists all nodes that are eligible for migration to this resource (based on the priority and the resources minpriority).

The output will look something like the following:
~~~~
curl -s -X GET "localhost:7445/location/S3/missing" | jq .
{
  "status": 200,
  "data": [
    {
 
    {
      "id": "bc84d333-5158-43e5-b299-527128138e75",
      "version": "f29b9e1808fa5d3f05f4aea553ea35fa",
      "file": {
        "name": "",
        "size": 0,
        "checksum": {},
        "format": "",
        "virtual": false,
        "virtual_parts": [],
        "created_on": "0001-01-01T00:00:00Z",
        "locked": null
      },
      "attributes": null,
      "indexes": {},
      "version_parts": {
        "acl_ver": "b46701cc24139e5cca2100e09ec48c19",
        "attributes_ver": "2d7c3414972b950f3d6fa91b32e7920f",
        "file_ver": "804eb8573f5653088e50b14bbf4f634f",
        "indexes_ver": "99914b932bd37a50b983c5e7c90ae93b"
      },
      "tags": [],
      "linkage": [],
      "priority": 0,
      "created_on": "2019-09-06T16:46:01.548Z",
      "last_modified": "2019-09-06T17:18:25.508Z",
      "expiration": "0001-01-01T00:00:00Z",
      "type": "basic",
      "parts": null,
      "locations": [
        {
          "id": "S3"
          "stored: "false"
        }
      ]
    }
  ],
  "error": null
}
~~~~
The command `curl -s -X GET "localhost:7445/location/S3/missing" | jq .data[].id | tr -d \" ` will be useful as it returns just the IDs of nodes that need to be stored.

#### `curl -X GET "localhost:7445/location/S3/inflight`
This call will produce a list of all flights currently in flight, for a non batch system like S3 it would typically return an empty list. This is primarily intended for batched locations e.g. TSM.


#### `curl -X GET "localhost:7445/location/S3 /present`

This will list all nodes that have presently been stored on the S3 resource. We note that the primary purpose for this call is house cleaning. In the case of TSM this will generate a catalogue of files on tape.


### Scripts for data migration

### TSM
The TSM (batch mode) scripts require access to the DATA_PATH (note NOT the cache path) of the filesystem on the primary Shock server.

##### TSM Backup (`tsm_backup.sh`)
The script in `/scripts/tsm_backup.sh` will submit data to an already installed IBM Tivoli client (`dsmc`). It needs to be run with systems priviledges on a node with access to the file systems underlying the Shock data store and access to Tivoli.

The script will connect to Shock to retrieve list of ("missing") files to be moved to TSM. It will also connect to TSM to get list of files already in TSM. Once downloaded it will loop over the list of "missing" files and for each file in Shock list,
check if file is already in TSM (with `JSON{"id": "${LOCATION_NAME}", "stored": = "true" }` ). Files truly missing will be submitted via `dsmc` for backup and JSON to `/node/${id}/location/${LOCATION_NAME}/` with `{ "id": "${LOCATION_NAME}", "stored": "false" }`.


##### TSM Restore (`tsm_restore.sh`)
The script in `/scripts/tsm_restore.sh` will restore data from tape via the IBM Tivoli client (`dsmc`). 

This is intended to be either called directly by the Shock serve or called at defined intervals (once a day, once per hour) with a list of node IDs to be restored. It will restore <node_id>.data and the <node_id>/idx directory with its contents (if present).



#### S3, Azure, Shock and GoogleCloudStorage migration

~~~~
TBA by Andreas
~~~~

