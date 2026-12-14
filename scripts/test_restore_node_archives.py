#!/usr/bin/env python3
"""Tests of the unpack and path logic of restore-node-archives.py.

No S3 and no network: run with  python3 -I scripts/test_restore_node_archives.py
"""

import importlib.util
import os
import stat
import tempfile
import unittest
import zipfile

_here = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location("restore_node_archives", os.path.join(_here, "restore-node-archives.py"))
rna = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(rna)

ID = "0a1b2c3d-1111-4222-8333-444455556666"
OTHER = "ffffffff-1111-4222-8333-444455556666"


def make_zip(path, entries):
    """entries: list of (name, bytes, unix mode or None)."""
    with zipfile.ZipFile(path, "w") as zf:
        for name, data, mode in entries:
            info = zipfile.ZipInfo(name)
            if mode is not None:
                info.external_attr = mode << 16
            zf.writestr(info, data)


class RestoreTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.data = os.path.join(self.tmp.name, "data")
        os.mkdir(self.data)
        self.zip = os.path.join(self.tmp.name, "a.zip")
        self.node = os.path.join(self.data, "0a", "1b", "2c", ID)

    def tearDown(self):
        self.tmp.cleanup()

    def tree(self):
        found = []
        for root, dirs, files in os.walk(self.tmp.name):
            for f in files:
                found.append(os.path.relpath(os.path.join(root, f), self.tmp.name))
        return sorted(found)

    def test_node_id_of(self):
        self.assertEqual(rna.node_id_of(ID + ".node.zip"), ID)
        for key in (ID + ".data", ID + ".idx.zip", "x.node.zip", "dir/" + ID + ".node.zip", "../" + ID + ".node.zip", ID + ".node.zip.bak"):
            self.assertIsNone(rna.node_id_of(key), key)

    def test_node_dir(self):
        self.assertEqual(rna.node_dir("/d", ID), "/d/0a/1b/2c/" + ID)

    def test_unpack_layout(self):
        make_zip(self.zip, [
            (ID + ".bson", b"doc", 0o100600),
            (ID + ".subset.idx", b"sub", 0o100600),
            ("idx/record.idx", b"rec", 0o100600),
            ("idx/deep/x.idx", b"deep", None),
        ])
        self.assertEqual(rna.unpack(self.zip, self.data, ID), (4, 0, []))
        for rel, want in ((ID + ".bson", b"doc"), (ID + ".subset.idx", b"sub"), ("idx/record.idx", b"rec"), ("idx/deep/x.idx", b"deep")):
            with open(os.path.join(self.node, rel), "rb") as f:
                self.assertEqual(f.read(), want)
        # nothing else was left behind (no temp files)
        self.assertEqual(len(self.tree()), 5)

    def test_existing_file_kept(self):
        os.makedirs(os.path.join(self.node, "idx"))
        with open(os.path.join(self.node, "idx", "record.idx"), "wb") as f:
            f.write(b"local")
        make_zip(self.zip, [("idx/record.idx", b"remote", 0o100600), (ID + ".bson", b"doc", 0o100600)])
        self.assertEqual(rna.unpack(self.zip, self.data, ID), (1, 1, []))
        with open(os.path.join(self.node, "idx", "record.idx"), "rb") as f:
            self.assertEqual(f.read(), b"local")
        self.assertEqual(rna.unpack(self.zip, self.data, ID, overwrite=True), (2, 0, []))
        with open(os.path.join(self.node, "idx", "record.idx"), "rb") as f:
            self.assertEqual(f.read(), b"remote")

    def test_other_names_not_unpacked(self):
        bad = [
            "../escape", "/abs", "idx/../escape", "idx//x", "idx/./x", "idx/", "idx\\x", "idx/a\\b",
            OTHER + ".bson", OTHER + ".subset.idx", ID + ".data", "parts/1", "x",
        ]
        entries = [(n, b"bad", 0o100600) for n in bad]
        entries.append(("idx/link", b"/etc/passwd", stat.S_IFLNK | 0o777))
        entries.append(("idx/ok.idx", b"ok", 0o100600))
        make_zip(self.zip, entries)
        written, kept, skipped = rna.unpack(self.zip, self.data, ID)
        self.assertEqual((written, kept), (1, 0))
        self.assertEqual(sorted(skipped), sorted([n for n in bad if not n.endswith("/")] + ["idx/link"]))
        self.assertEqual(self.tree(), ["a.zip", os.path.join("data", "0a", "1b", "2c", ID, "idx", "ok.idx")])

    def test_symlinked_directory_not_followed(self):
        outside = os.path.join(self.tmp.name, "outside")
        os.mkdir(outside)
        os.makedirs(self.node)
        os.symlink(outside, os.path.join(self.node, "idx"))
        make_zip(self.zip, [("idx/x.idx", b"x", 0o100600)])
        self.assertEqual(rna.unpack(self.zip, self.data, ID), (0, 0, ["idx/x.idx"]))
        self.assertEqual(os.listdir(outside), [])

    def test_symlinked_node_directory_refused(self):
        outside = os.path.join(self.tmp.name, "outside")
        os.mkdir(outside)
        os.makedirs(os.path.dirname(self.node))
        os.symlink(outside, self.node)
        make_zip(self.zip, [(ID + ".bson", b"doc", 0o100600)])
        with self.assertRaises(ValueError):
            rna.unpack(self.zip, self.data, ID)
        self.assertEqual(os.listdir(outside), [])

    def test_too_many_entries(self):
        old = rna.MAX_ENTRIES
        rna.MAX_ENTRIES = 2
        try:
            make_zip(self.zip, [("idx/%d.idx" % i, b"x", 0o100600) for i in range(3)])
            with self.assertRaises(ValueError):
                rna.unpack(self.zip, self.data, ID)
            self.assertEqual(self.tree(), ["a.zip"])
        finally:
            rna.MAX_ENTRIES = old

    def test_too_many_bytes(self):
        make_zip(self.zip, [("idx/a.idx", b"x" * 600, 0o100600), ("idx/b.idx", b"y" * 600, 0o100600)])
        with self.assertRaises(ValueError):
            rna.unpack(self.zip, self.data, ID, max_bytes=1000)
        self.assertFalse(os.path.exists(os.path.join(rna.node_dir(self.data, ID), "idx")))
        self.assertEqual(rna.unpack(self.zip, self.data, ID, max_bytes=1200)[0], 2)

    def test_id_with_newline(self):
        self.assertIsNone(rna.node_id_of(ID + "\n.node.zip"))

    def test_list_keys(self):
        class Paginator:
            def paginate(self, Bucket):
                yield {"Contents": [{"Key": ID + ".data"}, {"Key": ID + ".node.zip"}]}
                yield {}
                yield {"Contents": [{"Key": "junk.node.zip"}, {"Key": OTHER + ".node.zip"}]}

        class S3:
            def get_paginator(self, name):
                return Paginator()

        self.assertEqual(list(rna.list_keys(S3(), "b")), [ID + ".node.zip", OTHER + ".node.zip"])
        self.assertEqual(list(rna.list_keys(S3(), "b", ID)), [ID + ".node.zip"])


if __name__ == "__main__":
    unittest.main()
