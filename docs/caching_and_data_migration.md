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
- `DELETE` of a node whose data file copy or subset nodes use: Shock does not download or move anything, also if the data file is evicted. The node is gone for the API and is kept internally as the data holder of that file until the last node using it is deleted (see "Data holder" below).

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

With `auto_upload_release = true` the S3 location becomes the primary home of node data and the local disk only a cache. After an auto-upload has been verified (size and ETag of the object match the local file, see below) and the node has been saved with `{"id": <default_location>, "stored": true}`, the worker moves the local data file into the cache. A worker that finds the node already marked stored at `default_location` (the flag can also be set with `POST /node/{id}/locations`) first confirms the object with a HEAD request (`boto-s3-upload.py --verify-only`): if it is there, the upload is skipped and the file released; if it cannot be confirmed, the node is uploaded like any other. Right before every release the worker confirms the object again; if that fails, the file stays for now (logged at info level) and the release is tried again later (see below). The file goes to `cache_path/aa/bb/cc/<id>/<id>.data`, the data path becomes a symlink to it, and the copy is registered with the cache. This is the same state a download from S3 leaves, so from then on the file is a cached copy. Reads go through the symlink. The ETag of the object confirmed right before the release is recorded in the node's location entry (stored in MongoDB, not shown or settable through the API). The CacheReaper evicts the copy after `cache_ttl`, or when disk usage passes the watermark, under the usual conditions (for example, no copy node references it) and only after it has checked the object in S3 (see below). After an eviction, the next read downloads the file from S3 again.

```ini
[Cache]
cache_path = /usr/local/shock/cache
auto_upload = true
default_location = s3
auto_upload_release = true
```

- Requirements (checked at startup, the server refuses to start otherwise): `auto_upload = true`, a `default_location` defined in `Locations.yaml` with `Type: S3` and `Persistent: true` (without it a copy could never be evicted, so nothing would be released), and a `cache_path`.
- What "confirmed" means: `boto-s3-upload.py` prints `<size> <ETag>` of the object after an upload and with `--verify-only` (a HEAD request; exit status 3 means the store answered "no such object", 4 that it answered the request for this object with another client error, HTTP 4xx such as 403 or 400, except 408 and 429; anything else means no answer). The size must equal the node's and the ETag must be the one computed from the content, for single-part and multipart objects alike, which works with any S3-compatible store (no `x-amz-checksum` features needed). The server tells the script the multipart threshold and the part size of every upload (`--multipart-threshold`, `--multipart-chunksize`: 8 MiB, the part size doubled until the file has at most 10000 parts, which are boto3's defaults) and computes the expected ETag with the same numbers: below the threshold the md5 of the content (the node's md5), otherwise the md5 of the concatenated binary md5s of the parts followed by `-<parts>`, computed by reading the local file once. An object uploaded with another part size (another tool) is therefore not confirmed and is uploaded again by the worker. If the ETag right after the worker's own successful upload has the right form but not the expected value (on AWS with SSE-KMS or SSE-C encryption the ETag is 32 hex digits but not the md5; some stores compute multipart ETags differently), the worker uploads the file once more in the same attempt; if the ETag still does not match, it treats the store like one whose ETags cannot be verified. An ETag of neither form (some non-AWS stores) or no ETag at all means the content cannot be verified at once. In both cases the upload is not confirmed (logged as an error naming the node and, for a mismatch, the expected and the received ETag), the node is not marked stored, its recovery mark is cleared and the file stays a normal local file; this is final for the node, so in such a bucket `auto_upload_release` releases nothing.
- Without `auto_upload_release`, `auto_upload` confirms as before: an upload by the size the script reports (the location is recorded as stored), and a node already marked stored by a HEAD request showing its size and, if the ETag is an md5, the node's md5 (a multipart ETag or none are accepted by the size). The local file is not read for that; the ETag rules above apply only with `auto_upload_release`.
- Check before an eviction (only with `auto_upload_release`): before the CacheReaper evicts a cached copy whose node it would fetch again from an S3 location (the first stored persistent S3 or Azure location in the node's list, if it has type S3), it sends one HEAD request (timeout 1 minute) and evicts only if the object exists with the node's size and the ETag recorded at the release. Without a recorded ETag (files released by an older version) it accepts an md5 ETag equal to the node's md5, and for any other ETag computes the expected one from the cached copy (one read of the file). A missing object, another size or another ETag, or a client error of the store for this one request (exit status 4, e.g. 403 for one key or 400 for an SSE-C object) keeps the copy and is logged as an error; the pass goes on with the next candidate, so such a copy, which stays the least recently used one, does not keep the others from being evicted for space. A check without an answer (store unreachable, DNS, TLS, timeout, server error or throttling, the script cannot run) keeps the copy, is logged as an error, and stops these checks for the rest of the reaper pass: no further copy that needs one is evicted in that pass, so a pass waits at most one timeout on an unreachable store. Deployments without `auto_upload_release` evict as before, without asking S3.
- When a boto3 script fails, the end of what it wrote to stderr (at most 500 bytes) is part of the logged error. (With `[Cache] s3_go_client` the server sends these requests itself and no script runs; what this section says about the scripts holds for it as well, see configuration.md.) The scripts do not print credentials.
- A file stays where it is (logged at debug level) if the node has no md5, is virtual, does not own its data file (copy/subset node, `keep_file` import), its data file is not a regular file in the data directory, the node's size does not match the file, an upload or index build holds a lock on the node, or the node's cache directory is pinned. Nothing is released when the upload failed or could not be verified. A release refused because of an upload or index lock, because the node is being transferred, because the worker could not get the node lock, or because the object could not be confirmed (which may be a network error) is tried again after 5 minutes, up to 3 attempts in all; the other reasons are final. A retry of a node whose object still cannot be confirmed uploads it again. A node whose retries ran out, whose upload failed or was not confirmed, whose upload script could not run at all (e.g. the interpreter is missing), or whose file could not be moved into the cache (e.g. no space, a failed copy) keeps its mark and is queued again by the recovery sweep (below).
- Index files (`idx/`) are not part of the data object and stay in the data directory; with `auto_upload_node_dir` (on by default) they are uploaded in the node archive `<id>.node.zip` (see below). A release does not wait for the node archive.
- On one filesystem the file gets its cache name by a hard link. Across filesystems it is copied to a temporary file in the cache directory and its size is checked. Then the data file is replaced by the symlink in one rename. The data path always holds the complete file. The cache file gets the current time as modification time, which the cache counts the TTL from after a restart. If the server stops in between, the cache directory may hold an extra name of the file or a temporary `.release-*.tmp` file; the next release attempt of the node (the recovery sweep queues it again) removes the temporary files, completes the release with a leftover cache file that is the data file itself (the hard link) or has its size and the node's md5 (the copy), and removes any other file at that name. A leftover hard link that the cache registers at startup is not evicted meanwhile: the data path is not yet a link to it.
- Recovery sweep: the upload queue lives only in memory (1000 entries), so nodes still queued when the server stops, or dropped because the queue was full (logged as `Upload queue full`), would never be uploaded and released. With `auto_upload_release` the save that records a node's data file also marks it (`upload_pending`, the time it was queued; not part of the JSON); the attempt that releases the file, or ends for good (e.g. no md5, copy node, unverifiable ETag, no local file), clears the mark. A background sweep queues the nodes still marked: once at startup, after the cache has registered the files in `cache_path` (all nodes marked before the start, without delaying the start), and then every hour (nodes marked more than an hour ago). A node that is still queued, being processed by a worker or waiting for a release retry is not queued again (the server keeps these node ids in memory). The sweep reads the sparse index `upload_pending_1`, which holds only marked nodes. It checks with `listIndexes` that the index exists; if not, it starts building it in the background (with its own time limit of 24 hours, not the one of other database calls; on a large collection the first build reads every node once) and skips the sweep with one log line, reading no node; while that build runs every sweep is skipped the same way, and a failed build is started again by the next sweep. It reads 100 nodes at a time (only id and mark, oldest mark first, time limit 1 minute per batch) and queues them only while the queue holds fewer than 100 entries. Trade-off: one more field and index, and one more save per released node (the recorded ETag and the cleared mark). Only regular uploads (also `upload_url` and archive unpacking), path imports (`copy_file`, `move_file`, `keep_file`) and completed parts uploads are queued and marked. Nodes stored before the server ran with this version or before `auto_upload_release` was turned on carry no mark and are not swept. A node whose upload keeps failing (e.g. bad credentials) is queued again by every sweep.
- Cost: a multipart file is read once more locally for every confirmation (after the upload, right before the release, and when a worker finds the node already stored); an eviction reads it only without a recorded ETag. While the eviction check runs (at most the 1-minute HEAD timeout, plus that read), the node is locked and reads of it wait.
- Remaining ways to lose data (not closed): the object is deleted or overwritten in S3 after the eviction (bucket lifecycle rules, another client, versioning off); a store that returns the ETag of a previous object version or serves stale HEAD answers; an MD5 collision; nodes whose refetch location is not of type S3 (Azure) are evicted on the stored flag alone, as without `auto_upload_release`; a crash between the release and its save leaves no recorded ETag (the fallback check above applies).
- After an eviction, a read downloads the file again: downloads, index builds (also `bai`), `?index=bai` samtools requests, `download_post` and archive unpacking. `?export` of the node returns 404 until such a read has restored the file. A peer that pulls the node through a `Shock` location therefore fails meanwhile.

### Node archives (`auto_upload_node_dir`)

With `auto_upload` on and a `default_location` of type S3, every node gets one more object at the default location besides `<id>.data`: `<id>.node.zip`, the rest of its node directory. It is on by default and can be turned off:

```ini
[Cache]
auto_upload = true
default_location = s3
auto_upload_node_dir = false
```

- What it holds: a zip of `<id>.bson` (the node document as the server wrote it next to the data), `<id>.subset.idx` if present (the subset definition of a subset node) and every regular file below `idx/` as `idx/<path>` (built and uploaded indexes). Not the data file, not `parts/`, not temporary index files (`*.tmp`). If `idx` is a symlink to the node's directory in `cache_path` (as a download of `<id>.idx.zip` leaves it), that directory is archived; any other symlink and anything that is not a regular file is left out, so nothing outside the node directory and the node's cache directory is read. Entries are sorted by name, deflated, with mode 0600 and the fixed modification time 1980-01-01, so the same content gives the same bytes. The archive is built in `<data>/temp` and removed after the upload.
- Every node type has one: also virtual nodes (index over the combined file), subset nodes (which have no data object), copy nodes, `keep_file` imports and nodes without a file.
- When: every successful save of a node marks it in the MongoDB collection `NodeArchives` (one record per node: `id`, `location`, `bucket`, `url`, `sha256`, `size`, `etag`, `uploaded_at` of the archive uploaded last, `dirty_since` the time of the first save since then, `saves` a count of saves, and `tries`, `last_error`, `next_try` of failed attempts; unique index on `id`, sparse index on `dirty_since`). The node document gets no new field. A marking that fails is logged and does not fail the save. A background worker (one per server, after the cache has been initialized) runs every 10 minutes and takes the nodes marked more than a minute ago, oldest mark first, 100 at a time until none is due or the pass has run for 10 minutes (the rest waits for the next pass), four nodes in parallel. For each it first restores files of the node that are missing locally from the archive uploaded last (as under "Restore on demand"); if that archive holds one of them and it could not be restored (or the archive could not be downloaded to find out), nothing is uploaded and the try counts as failed, so that the archive in the bucket is not replaced by one without the file. A file the archive does not hold (an index whose build failed), or an archive that is no longer in the bucket or is not the recorded one, does not hold the upload up. Then it takes the node lock, builds the archive, releases the lock, and compares the archive's sha256 with the one uploaded last: if it is the same (and the default location has the same bucket and URL), only the mark is cleared; otherwise the archive is uploaded with `boto-s3-upload.py` and confirmed like a data file (size and ETag with `auto_upload_release`, the size alone without it, see above), then recorded. One run of the upload script for an archive is stopped after 10 minutes and counts as a failed upload (data uploads have no such limit). The mark is cleared only if no save was counted since the worker read the record, so a save during the upload leaves the node marked for the next pass. A failed upload keeps the mark, counts the try with its error and is tried again after 5 minutes, doubling up to 24 hours; it also ends the pass (the store may be unreachable), unless the upload of this one object did not finish in time. A record whose node is gone is removed.
- At once: after an index is built, uploaded (`?upload`), replaced or deleted, and after a subset or virtual node is created, the worker is woken for that node and handles it right away (whatever the age of its mark). The wake queue holds 1000 node ids; requests beyond that are dropped and the node waits for the next pass.
- Existing nodes: nodes saved before this setting was on have no record. An administrator marks every node with `PUT /node?archive_all` (admin only; 401 otherwise). The server reads the node ids 1000 at a time (only the ids, from the index `id_1`) and marks them, keeping the time of an existing mark, and responds with `{"marked": <count>}`. The call also works while node archives are off, to prepare turning them on. The worker then uploads 100 nodes per 10-minute pass, plus the nodes it is woken for.
- Cost of an upload: the node document is part of the archive, so every save changes the archive and the whole `idx/` directory is packed (under the node lock) and uploaded again. Nodes with very large index files that are saved often are the expensive case.
- Cost: one more database write (an upsert on `NodeArchives` by `id`) per node save while node archives are on; none while they are off. Deleting a node removes its record (one more write per delete), with `delete_remote` one more read.
- Delete: with `delete_remote` on, deleting a node queues `<id>.node.zip` for deletion at the location where its record shows it was uploaded (without such a record, while node archives are on, at the default location: the object may exist although the record is new, for example after a reload), unless that location is kept (`KeepOnNodeDelete`, same rules as for data) or now has another bucket or URL. The archive belongs to the node id alone: it is deleted also when the node's data file is kept (copy or subset node). The archive of a node kept as data holder stays until the holder is removed. A node deleted while its archive is being uploaded: the worker finds the record gone and queues the uploaded object itself.
- Restore on demand: when the server needs an index file (`idx/...`) or the subset definition (`<id>.subset.idx`) of a node and the file is missing in the data directory, it downloads `<id>.node.zip`, checks its size and sha256 against the record in `NodeArchives`, and unpacks the files that are missing and that the node has now (the files of its indexes, its `bai`, its subset definition: an index deleted since the upload does not come back). This covers index reads (`?download&index=...`, also `bai`), downloads of subset nodes (also through preauth), index builds and node creation that read another node's index (subset nodes, subset and chunkrecord indexes, `copy_data` with `copy_indexes`), and `?export` / `?download_idx`. Rules: only if the record shows an uploaded archive at a location that is still configured with type S3 and the same bucket and URL; only entries named `idx/<path>` and `<id>.subset.idx` are unpacked (never `<id>.bson`: MongoDB holds the node; never the data file); a file that exists locally is never replaced; at most 10000 entries and, if set, `[Runtime] max_unpack_bytes`; one restore per node at a time (other requests for the node wait for it); the download is stopped after 2 minutes; after a restore that did not bring the file back, none is tried for that node for 5 minutes; nothing is restored while node archives are off. If the restore is not possible or fails (logged), the request gets the same error as before for the missing file. A download that finds `<id>.idx.zip` (see "Move data manually") still unpacks that.

### Restoring from the S3 location

After a loss of the data directory and of MongoDB, the node records, indexes and subset nodes can be rebuilt from the node archives, and the data files are then fetched from the location on first read.

1. Unpack the node archives into an empty data directory. The script takes the credentials from the environment (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`) like the scripts in `shock-server/plug-ins`, needs boto3, and does not touch MongoDB:

   ```
   scripts/restore-node-archives.py --bucket <bucket> --s3endpoint <url> --region <region> --data-dir <[Paths] data>
   ```

   `--dry-run` lists the archives only, `--id <node id>` restores one node, `--overwrite` replaces files that exist (without it they are kept). It unpacks only `<id>.bson`, `<id>.subset.idx` and `idx/<path>` into `<data>/<aa>/<bb>/<cc>/<id>/` and exits non-zero if an object failed.
2. Rebuild the node records from the `<id>.bson` files. This drops the current database:

   ```
   shock-server --conf <config file> --reload <[Paths] data>
   ```

   The path must be the configured data directory. The server rebuilds the records and then serves requests; do not keep `--reload` in the start command afterwards, it would drop the database again.

- What comes back: every node that had an uploaded archive, as of its last archive upload (attributes, ACLs, indexes, subset definitions, recorded locations).
- Deleted nodes come back as well if their archive is still in the bucket, readable again with their ACLs when `<id>.data` is still there too. That is the case for every node deleted without `delete_remote` (below), and for locations with `KeepOnNodeDelete`. Before a rebuild from such a bucket, remove the archives of nodes that must stay deleted, or restore selected nodes with `--id`.
- The script unpacks at most 10000 entries and 64 GiB per archive (`--max-bytes`). It trusts the bucket: it cannot check an archive against the lost `NodeArchives` records, so run it only on a bucket whose writers you trust.
- Data files are not downloaded by the script. A read fetches `<id>.data` from the location recorded in the node if that location is configured with the same ID and the node has an md5 checksum; set `cache_path` as for any server whose data lives at a remote location. A node whose archive was uploaded before its data upload was recorded has no location in its document and its data is not fetched; the upload order makes this window short (the save that records the location marks the node again).
- What is lost: changes saved after the last archive upload (up to the worker interval, longer after failed uploads), nodes that never had an archive (see `archive_all` above), users and preauth entries (they are not part of a node), and the `NodeArchives` and `RemoteDeletes` collections (the reload marks every node again, so all archives are uploaded once more).

### Deleting remote objects with the node (`delete_remote`)

Without this setting, deleting a node (`DELETE /node/<id>`) or its expiry (the NodeReaper deletes expired nodes the same way) removes the node record, the node directory and its cached copy, but not its object `<id>.data` at a remote location; with `auto_upload` every deleted node leaves its object in the bucket. With

```ini
[Cache]
delete_remote = true
```

the object of a deleted node is deleted at every location of type `S3` where the node's `locations` list says `stored: true`, unless that location sets `KeepOnNodeDelete: true` in `Locations.yaml` (for archive buckets and buckets shared with other services):

```yaml
 -  ID: "S3Archive"
    Type: "S3"
    ...
    KeepOnNodeDelete: true
```

Off by default; with it off nothing changes, except that `GET /location/<id>/info` shows the location's `keep_on_node_delete` (see API/location.md). Locations of other types (Azure, Shock, TSM, ...) are never touched.

- Which locations: a location is also kept, without `KeepOnNodeDelete` of its own, when a location with `KeepOnNodeDelete` has the same bucket and URL (compared as the upload script receives them: the values up to the first white space). Keys in `Locations.yaml` are case-sensitive and unknown keys are ignored, so a misspelled `KeepOnNodeDelete` reads as false. With `delete_remote` on, the server therefore logs at startup one line per S3 location saying whether its objects are deleted or kept on node delete (and why); check these lines after changing `Locations.yaml`.
- Order: right before the node record is removed, one record per location is written to the MongoDB collection `RemoteDeletes` (`node_id`, `location`, `bucket`, `url`, `objects`, `queued`, `tries`, `last_error`, `next_try`; unique index on `node_id` and `location`, index on `next_try`). `objects` names the objects to delete there: `<id>.data` and, with node archives, `<id>.node.zip`; a record without it (written by an older version) stands for `<id>.data`. The worker deletes the objects in turn; if one fails, the record is kept with all of them and tried again (deleting an object that is gone already succeeds). `bucket` and `url` are those of the location at that time. Then the node is deleted as before, and a background worker deletes the object with `boto-s3-delete.py` (same arguments and credentials handling as the upload script: credentials only in the environment; timeout 1 minute; exit 0 = deleted or no such object, 4 = the store refused the request for this object with a 4xx such as 403, 400 or `NoSuchBucket`, anything else = no answer) and then removes the record. Queueing never fails the node delete, but it adds bounded database work while the node lock is held: one more load of the node and one write per location, each limited by the database operation timeout (5 minutes). If a record cannot be written, the node is deleted anyway and the object at that location is left behind (logged as an error for that location; the other locations are queued).
- Expiry: the NodeReaper reads the expired nodes at the start of its pass. Before it deletes one, it loads the node again under the node lock and leaves it alone (no delete, nothing queued, no `node_data_removal`) if it is gone, has no expiration any more or its expiration is now in the future. This holds also with `delete_remote` off.
- Safety check: before it deletes an object the worker takes the node lock of the id and checks that no node with that id exists and, for the data file object, that no node's `file.path` names that id's data file (the node archive is deleted regardless) (one query hinted on `file.path_1`, limit 1, time limit 5 minutes, as the copies query of a delete). If either holds, it drops the record and keeps the object (logged at info level). So a node delete that failed after its record was written, or a record left by a crash, never removes data that is still used.
- Worker: starts with the server (after the cache has been initialized) and runs every minute; it reads at most 100 due records per pass (oldest `next_try` first, hinted on `next_try_1`, time limit 1 minute). A failed delete keeps the record, counts the try, records the error and is tried again after 5 minutes, doubling up to 24 hours, without a limit on the number of tries. A refusal for one object (exit 4) lets the pass go on; no answer (store unreachable, timeout, database error) ends the pass, so an unreachable store costs a pass at most one script timeout (1 minute) plus that record's database checks. Answered requests can also take up to 1 minute each, so a pass of 100 records can take up to about 100 minutes (plus up to two database checks per record); the next pass starts a minute after it ends. Records survive a restart and are processed by the first pass after it. Records written while `delete_remote` was on stay in the collection while it is off and are processed when it is turned on again; a record whose location is no longer configured, no longer of type S3, now kept (see above), or now has another bucket or URL than stored in the record (also a record without these fields) is dropped without deleting.
- Delay: with `delete_remote_delay` (e.g. `14D`) a record is first due that long after the node was deleted, so the objects stay at the location meanwhile. During that time the data file and the node archive of the deleted node are still in the bucket, so the delete can be undone. An admin puts one deleted node back with `POST /node/<id>/undelete` (see "Undeleting a node" below); the queued delete is then dropped. The full restore above is not an undo: it rebuilds the whole database (`--reload`) and with it drops all queued deletes. If a node record with that id exists when the record becomes due, the worker keeps the objects. A node that was deleted before its first archive upload, or on a server without node archives, has no archive; a node deleted while other nodes used its data file has an archive without its attributes and ACLs. Changing the setting does not change records already queued; a delete queued again for the same node starts the delay again. Without the setting, objects are deleted within about a minute.
- Versioned buckets: in a bucket with versioning on, a delete only adds a delete marker; the older versions of the object stay (and are billed) until a lifecycle rule or an administrator removes them.
- What is not deleted (logged at info level with the reason): the object of a virtual node; the object of a node kept as data holder (it is deleted when the holder is removed with the last node using it); and any object stored under the id of a copy or subset node (its `file.path` names another node's data file). Such a node does not read an object of its own, but it can have one: `scripts/migrate-to-location.py` uploads every node it is given as `<id>.data`, and the locations API can mark any node as stored. That object is kept and left behind. The object of a `keep_file` import is its own (copies of such a node read the kept path, not the object) and is deleted.
- Data holder: a node that owns its data file and is deleted while copy or subset nodes still use that file is not removed. It is stripped of what belonged to its user (attributes, ACL, tags, linkages, revisions, expiration, file name), marked with `data_holder_since` and from then on not found by the API (404 on every route, left out of listings and queries, not usable as `copy_data`, `parent_node` or virtual source). Its data file, cached copy, `locations`, indexes and object stay as they are, so the nodes using the data read, evict and fetch it as before, and the location API (`/location/<id>/missing` and the other listings, `/node/<id>/locations`, `/node/<id>/restore`; admin) lists and manages it like the data of any node; nothing is moved, copied or downloaded for the delete, which therefore also works when the data file is evicted. When the last node using the data file is deleted, the holder is removed like any node, with `delete_remote` including its object and its node archive. The holder is left for later if at that moment its lock is taken, its data file is being fetched or uploaded, a virtual node has it as a part, or a lookup fails: such a holder is tried again in every NodeReaper pass until the server is restarted. With `[Runtime] collect_data_holders` the NodeReaper also finds and removes unused holders left by a crash or restart, once they are a day old (see configuration). Listings by an admin without an ACL condition now carry the extra condition `data_holder_since: null`, which no index covers: their count reads the matching documents. The node archive of a holder is uploaded again without the user's fields; until then (about a minute, and in a versioned bucket in older object versions) the previous archive still holds them. A node that does not own the data file other nodes name (a `file.path` of its own) is deleted as before: a data file found at its place is handed over to the oldest of those nodes.

#### Undeleting a node

`POST /node/<id>/undelete` (admins only) puts a deleted node back into the running server from the objects it left at an S3 location:

```
curl -X POST -H "Authorization: OAuth <admin token>" "http://<server>/node/<id>/undelete"
curl -X POST -H "Authorization: OAuth <admin token>" "http://<server>/node/<id>/undelete?location=<location id>"
```

- Source: without `location`, the location of the node's queued delete (so during `delete_remote_delay`). With `location`, that S3 location; use it when no delete is queued (a server without `delete_remote`, a location with `KeepOnNodeDelete`).
- What it does: downloads `<id>.node.zip` and checks that it holds the document of that node; checks that the node's data can be served (below); writes the index files and the document into the node directory, stores the node record, and drops the node's queued deletes. The data file stays at the location and is fetched on the first read. A call that fails leaves no node document behind.
- Which archive is taken: a queued delete records the size and sha256 of the archive as it was last uploaded before the delete, and the archive is taken only if it is that one. The archive decides the node's ACLs and where its data is, so this keeps someone who can write to the bucket from changing them.
- Without such a checksum (no queued delete, or one written by an older server) the bucket alone is trusted, as in the full restore, and only a node with a data file of its own, or without a file, is restored. A document that uses the data file of another node, virtual parts or a local path is refused (409). Its ACLs, attributes, type, indexes and expiration are still those of the archive: use `location` only for a bucket whose writers you trust.
- Data check: for a node with a data file of its own, `<id>.data` must be at an S3 location the document names, with the size of the file and, if the document has it, the ETag recorded when the file was released. A copy or subset node comes back only while the node whose data file it uses exists (undelete that one first); a virtual node only while its parts exist.
- What comes back: the node as of its last archive upload, with its attributes, ACLs, indexes and locations. Changes saved after that upload are lost: a node made private and deleted before its archive was uploaded again (the archive worker runs every few minutes) comes back with its earlier ACLs. Check the ACLs of an undeleted node.
- A node directory that already holds `<id>.bson` (a delete that did not finish) is left alone (409).
- Answers: 200 with the node; 409 if a node with the id exists, its data cannot be served, or the archive cannot be checked and uses foreign data; 404 if no source is known or the location has no archive of the node; 400 if the archive is not that of the node or not the one recorded.
- It cannot bring back: a node that never had an archive (deleted before the first archive upload, or on a server without `auto_upload_node_dir`); the attributes and ACLs of a node that was kept as a data holder (that node still exists, stripped, and its archive was uploaded again in that state).
- Limits: the archive is unpacked up to `max_unpack_bytes`; queued deletes of the node are dropped at all locations, so an object at a location the restored document does not name stays there.

- Upload in progress: the upload worker holds the node lock from loading the node until it has saved the stored location, and a delete waits for that lock and then reads the node's locations again, so an object uploaded just before the delete is queued as well. A node deleted while its upload is only queued is not uploaded.
- Existing orphans (objects of nodes deleted before this setting was on, or left behind by the cases above: objects under copy or subset node ids, objects of nodes whose data file was handed over by an older version, kept or changed locations, failed queueing) are not cleaned up; there is no tool for that yet.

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

