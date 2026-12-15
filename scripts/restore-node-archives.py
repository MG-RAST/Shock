#!/usr/bin/env python3
"""Restore Shock node directories from the node archives of an S3 location.

With [Cache] auto_upload_node_dir, Shock uploads one object <id>.node.zip per
node next to <id>.data: the node document (<id>.bson), the subset definition
(<id>.subset.idx) and the index files (idx/...). This script lists those
objects in a bucket and unpacks each into

    <data-dir>/<id[0:2]>/<id[2:4]>/<id[4:6]>/<id>/

which is where shock-server keeps a node. It does not touch MongoDB and does
not download data files. Afterwards start shock-server once with
--reload <data-dir> to rebuild the node records from the <id>.bson files (this
drops the current database); data files are fetched from the location on first
read. See docs/caching_and_data_migration.md, "Restoring from the S3 location".

Credentials are taken from the environment or the usual boto3 files
(AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY), as by the scripts in
shock-server/plug-ins; they cannot be given as arguments.

Only entries named <id>.bson, <id>.subset.idx and idx/<relative path> are
unpacked, regular files only, and an existing file is kept unless --overwrite
is given.
"""

import argparse
import os
import re
import sys
import tempfile
import zipfile

SUFFIX = ".node.zip"
MAX_ENTRIES = 10000
# default of --max-bytes: the most bytes unpacked from one archive
MAX_BYTES = 64 * 1024 ** 3
# the node ids shock-server reloads (shock-server/reload.go, dirExp)
ID_RE = re.compile(r"^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$", re.I)


def node_id_of(key):
    """The node id of the object key <id>.node.zip, None for any other key."""
    if not key.endswith(SUFFIX):
        return None
    node_id = key[: -len(SUFFIX)]
    return node_id if ID_RE.fullmatch(node_id) else None


def node_dir(data_dir, node_id):
    """The directory of node_id below data_dir (node/helper.go, getPath)."""
    return os.path.join(data_dir, node_id[0:2], node_id[2:4], node_id[4:6], node_id)


def entry_target(node_id, name):
    """The path below the node directory that entry name is unpacked to, as a
    list of components, or None if the entry is not unpacked."""
    if name in (node_id + ".bson", node_id + ".subset.idx"):
        return [name]
    if not name.startswith("idx/") or "\\" in name or "\0" in name:
        return None
    parts = name.split("/")
    if any(p in ("", ".", "..") for p in parts):
        return None
    return parts


def _is_regular(info):
    mode = info.external_attr >> 16
    kind = mode & 0o170000
    # 0: an archive written without unix modes
    return not info.is_dir() and kind in (0, 0o100000)


def _make_dirs(base, parts):
    """Create base/parts... one level at a time; False if a level exists as
    anything but a directory (a symlink is never followed)."""
    path = base
    for p in parts:
        path = os.path.join(path, p)
        if not os.path.lexists(path):
            os.mkdir(path, 0o700)
        if os.path.islink(path) or not os.path.isdir(path):
            return False
    return True


def unpack(zip_path, data_dir, node_id, overwrite=False, max_bytes=MAX_BYTES):
    """Unpack the node archive at zip_path into the directory of node_id.
    Returns (written, kept, skipped): files written, existing files kept, and
    the names of entries that are not unpacked."""
    written, kept, skipped = 0, 0, []
    with zipfile.ZipFile(zip_path) as zf:
        infos = zf.infolist()
        if len(infos) > MAX_ENTRIES:
            raise ValueError("%d entries, more than %d" % (len(infos), MAX_ENTRIES))
        # zipfile never reads more of an entry than its recorded size
        total = sum(i.file_size for i in infos)
        if max_bytes and total > max_bytes:
            raise ValueError("%d bytes unpacked, more than %d (--max-bytes)" % (total, max_bytes))
        base = node_dir(data_dir, node_id)
        rel = os.path.relpath(base, data_dir).split(os.sep)
        if not os.path.isdir(data_dir) or not _make_dirs(data_dir, rel):
            raise ValueError("cannot use %s as the node directory" % base)
        for info in infos:
            parts = entry_target(node_id, info.filename)
            if parts is None or not _is_regular(info):
                if not info.is_dir():
                    skipped.append(info.filename)
                continue
            if not _make_dirs(base, parts[:-1]):
                skipped.append(info.filename)
                continue
            target = os.path.join(base, *parts)
            if os.path.lexists(target) and not overwrite:
                kept += 1
                continue
            fd, tmp = tempfile.mkstemp(prefix=".restore-", suffix=".tmp", dir=os.path.dirname(target))
            try:
                with os.fdopen(fd, "wb") as out, zf.open(info) as src:
                    while True:
                        chunk = src.read(1 << 20)
                        if not chunk:
                            break
                        out.write(chunk)
                if overwrite:
                    if os.path.isdir(target) and not os.path.islink(target):
                        skipped.append(info.filename)
                        continue
                    os.replace(tmp, target)
                else:
                    try:
                        # fails if the target was created meanwhile
                        os.link(tmp, target)
                    except FileExistsError:
                        kept += 1
                        continue
                written += 1
            finally:
                if os.path.lexists(tmp):
                    os.remove(tmp)
    return written, kept, skipped


def list_keys(s3, bucket, only_id=None):
    """The keys <id>.node.zip in bucket (all pages), or the one of only_id."""
    if only_id:
        yield only_id + SUFFIX
        return
    for page in s3.get_paginator("list_objects_v2").paginate(Bucket=bucket):
        for obj in page.get("Contents", []):
            if node_id_of(obj["Key"]):
                yield obj["Key"]


def main(argv=None):
    p = argparse.ArgumentParser(description="Restore Shock node directories from <id>.node.zip objects of an S3 bucket.")
    p.add_argument("-b", "--bucket", required=True, help="bucket of the Shock location")
    p.add_argument("-d", "--data-dir", required=True, help="Shock data directory ([Paths] data)")
    p.add_argument("-r", "--region", default=None, help="region of the location")
    p.add_argument("-s", "--s3endpoint", default="https://s3.it.anl.gov:18082", help="endpoint URL of the location")
    p.add_argument("--id", default=None, help="restore only this node")
    p.add_argument("--dry-run", action="store_true", help="list the node archives, download nothing")
    p.add_argument("--max-bytes", type=int, default=MAX_BYTES, help="the most bytes unpacked from one archive, 0 for no limit (default: 64 GiB)")
    p.add_argument("--overwrite", action="store_true", help="replace files that exist in the data directory")
    args = p.parse_args(argv)

    if args.id and not ID_RE.fullmatch(args.id):
        print("not a node id: %s" % args.id, file=sys.stderr)
        return 2
    if not args.dry_run and not os.path.isdir(args.data_dir):
        print("no such directory: %s" % args.data_dir, file=sys.stderr)
        return 2

    import boto3  # here, so that the functions above can be used without it

    s3 = boto3.client("s3", endpoint_url=args.s3endpoint, region_name=args.region)
    nodes = files = kept = failed = 0
    for key in list_keys(s3, args.bucket, args.id):
        node_id = node_id_of(key)
        if args.dry_run:
            print(key)
            nodes += 1
            continue
        fd, tmp = tempfile.mkstemp(prefix="node-restore-", suffix=".zip")
        try:
            with os.fdopen(fd, "wb") as f:
                s3.download_fileobj(args.bucket, key, f)
            w, k, skipped = unpack(tmp, args.data_dir, node_id, args.overwrite, args.max_bytes)
            nodes += 1
            files += w
            kept += k
            for name in skipped:
                print("%s: entry not unpacked: %r" % (key, name), file=sys.stderr)
        except Exception as e:  # one bad object must not stop the rest
            failed += 1
            print("%s: FAILED: %s" % (key, e), file=sys.stderr)
        finally:
            os.remove(tmp)
    if args.dry_run:
        print("%d node archives" % nodes)
    else:
        print("%d node archives restored, %d files written, %d existing files kept, %d failed" % (nodes, files, kept, failed))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
