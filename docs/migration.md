# Migrating an old Shock installation to MongoDB 9.0

Shock now uses the official MongoDB Go driver and runs on MongoDB 9.0. Old
installations used mgo, which cannot talk to MongoDB 6.0 or newer. You do **not**
have to upgrade MongoDB through every major version to migrate. Instead, start
the new server on an empty MongoDB 9.0 and rebuild the node metadata from the
`<id>.bson` sidecar files in the data directory (`--reload`).

## What `--reload` does

1. Drops the whole Shock database (all collections: `Nodes`, `Users`, `PreAuth`,
   `Versions`) and recreates its indexes and the admin users from `[Admin] users`.
2. Walks the data directory. For every node directory
   (`<data>/xx/yy/zz/<uuid>/`) it reads `<uuid>.bson`, upgrades it to the current
   schema in memory, and stores it in `Nodes`.
3. Records the current schema versions in `Versions`. Without this step the next
   start would run the old in-database upgrades again.

If a sidecar cannot be read or decoded, the server prints `FAILED: <reason>` for
that node and goes on with the others. At the end it prints
`reloaded N nodes (M upgraded from a legacy schema), K failed`. If K > 0 the
server exits with an error instead of serving. The nodes that did load are kept,
and the schema versions are still recorded.

### Schema upgrades applied to old sidecars

The old in-database upgrades (`shock-server/versions`) changed the MongoDB
documents but mostly left the sidecars as they were. For example, a node that has
had no file since 2014 still has an ACL v1 sidecar. `--reload` applies the same
upgrades in Go (`shock-server/node/legacy.go`):

| Step | Applies to | Change |
|------|------------|--------|
| `acl-v2` | sidecars without `file.created_on` (written before Node schema 4, i.e. before April 2015) | owner `""` → `"public"`; empty `read`/`write`/`delete` arrays → `["public"]` |
| `node-v2` | sidecars with a top-level `public` field | field is dropped |
| `node-v3` | `parts` nodes with no md5, no `parts` in the sidecar, and a `parts/parts.json` file | parts list is loaded from `parts.json`, then `parts.json` is deleted |
| `node-v4` | sidecars without `file.created_on` that have a non-empty md5 | file and index `created_on` are taken from the mtime of `<uuid>.data` / `idx/<type>.idx`; if a file is missing, the current time is used (same as the old upgrade) |
| `string-dates` | dates stored as strings (Shock before April 2014) | parsed as `time.UnixDate`, using the US zone abbreviations EST/EDT/CST/CDT/MST/MDT/PST/PDT; `"-"` and unparseable values become zero, as mgo did |

If any step changes a node, its sidecar is rewritten in the current format
before the database is updated. A second `--reload` then changes nothing.
Current sidecars are never rewritten or changed. Unlike the old upgrades, these
steps do not touch `version`, `last_modified` or `revisions`.

Known limitation: the ACL schema version is not stored in a sidecar. Suppose a
node was written by a Shock from between ACL v2 (January 2015) and Node schema 4
(April 2015), has no md5, has a deliberately emptied ACL list, and was never
modified after that. That empty list will be read as ACL v1 and set to
`"public"`. Check such nodes after the migration if your installation ran those
versions.

## Procedure

1. **Stop the old server.** Make a backup of the data directory, or at least of
   all `*.bson` and `parts/parts.json` files. The migration rewrites some
   sidecars and deletes the `parts.json` files it migrated.
2. **Save the collections that are not in the sidecars.** Use a `mongodump`
   that works with the old MongoDB:
   ```bash
   mongodump --host <old-host> --db <shock-db> --collection Users   --out dump/
   mongodump --host <old-host> --db <shock-db> --collection PreAuth --out dump/   # optional, preauth links expire anyway
   ```
3. **Keep the data directory at the same absolute path.** `--reload` must be
   exactly the same string as `[Paths] data` in the new config (no trailing
   slash), or the server refuses to reload. Nodes created from a server-side
   file (`path=` upload) store the absolute path of that file, and those paths
   are not rewritten.
4. **Start the new server once** on an empty MongoDB 9.0 database:
   ```bash
   shock-server -conf shock-server.conf --reload=/path/to/data
   ```
   Check the summary line, and look for `FAILED` lines in the output. After the
   reload the server keeps running and serves requests.
5. **Restore the users** after the reload has finished, because the reload
   drops the `Users` collection. Use `--drop`: the reload has already created
   the admin users from the config with new UUIDs, and those would clash with
   the old ones on the unique `username` index:
   ```bash
   mongorestore --host <new-host> --db <shock-db> --collection Users --drop dump/<shock-db>/Users.bson
   ```
   Then restart the server without `--reload`. The admin flags are set again
   from `[Admin] users` at startup.
6. Later restarts must not use `--reload`.

## Alternative: dump and restore the database

Use this if the sidecars are incomplete or missing, e.g. data that was never
written through `node.Save`, or a data directory that is not available.

1. Dump the whole old Shock database with `mongodump`.
2. Restore it into MongoDB 9.0 with `mongorestore`.
3. Start the new server **without** `--reload`. If the restored `Versions`
   collection is older than the current schema, the old in-database upgrades in
   `shock-server/versions` run at startup. Set `force_yes` or answer the prompts.

Not verified:
- Whether a dump made with an old MongoDB (e.g. 3.x) restores directly into
  9.0. Older index options or storage formats may need an intermediate step.
- With the new driver, a node document with a date stored as a string fails to
  load (mgo silently ignored it). The sidecar path handles such dates; the dump
  path does not.

## Verification status

- Covered by tests against MongoDB 9.0, using synthetic sidecars in the old
  layouts: the upgrades, the sidecar rewrite and idempotence, unchanged current
  nodes, and recorded versions and indexes after a reload
  (`shock-server/node/legacy*_test.go`, `shock-server/reload_test.go`).
- Tried by hand with a built server: `--reload` on a generated legacy data
  directory, then a restart without `--reload` (no upgrade prompts), then a
  second `--reload` (sidecars unchanged).
- Not tried: sidecars from a real old installation, the `mongodump` /
  `mongorestore` commands above, and a dump from MongoDB older than 5.0.
