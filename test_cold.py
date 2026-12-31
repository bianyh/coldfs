"""Offline end-to-end tests, including recovery without the Go runtime or FUSE."""
import ctypes as ct
import hashlib
import json
import os
import random
from pathlib import Path
import sqlite3
import struct
import subprocess
import sys
import tempfile
import unittest

BASE = Path(__file__).resolve().parent
BIN = BASE / "bin/coldfs"
RECOVER = BASE / "tools/recover.py"


def run(*args):
    return subprocess.check_output([BIN, *args], timeout=60)


def legacy_frame(data):
    lib = ct.CDLL("libzstd.so.1")
    func = lib.ZSTD_compress
    func.argtypes = (ct.c_void_p, ct.c_size_t, ct.c_void_p, ct.c_size_t, ct.c_int)
    func.restype = ct.c_size_t
    buf = ct.create_string_buffer(2 * len(data) + 1024)
    size = func(buf, len(buf), data, len(data), 3)
    if size > len(buf):
        raise ValueError("Zstd test fixture creation failed")
    return buf.raw[:size]


class Recovery(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name)
        self.db = self.base / "store"
        self.src = self.base / "input"
        self.out = self.base / "output"
        self.src.mkdir()
        self.raw = b"0123456789" * 300_000

    def test_v1_to_v2(self):
        self.db.mkdir(mode=0o700)
        (self.db / "cold-v1").touch()
        data = self.db / "data"
        data.mkdir()
        (data / "plain").write_bytes(b"raw")
        os.setxattr(data / "plain", "user.coldfs", b"raw1")
        payload, index = bytearray(), bytearray(8)
        for start in range(0, len(self.raw), 1 << 20):
            payload.extend(legacy_frame(self.raw[start:start + (1 << 20)]))
            index.extend(struct.pack("<Q", len(payload)))
        (data / "compressed").write_bytes(payload + index)
        os.setxattr(data / "compressed", "user.coldfs", struct.pack(
            "<4sQ32s", b"ZST1", len(self.raw), hashlib.sha256(index).digest()))
        subprocess.run([sys.executable, BASE / "cold.py", "export", self.db, self.out], check=True)
        self.assertEqual((self.out / "compressed").read_bytes(), self.raw)
        self.assertEqual((self.out / "plain").read_bytes(), b"raw")
        new = self.base / "new"
        run("init", new)
        run("import", new, self.out, "--compress", "--days", "0")
        self.assertEqual(run("cat", new, "/compressed"), self.raw)

    def test_aligned_recovery(self):
        # The shift detector must work for either source enumeration order.
        block = 128 << 10
        base = random.Random(0x1234).randbytes(block * 5) * 4
        for name, data in (("a", base), ("b", b"header!" + base)):
            (self.src / name).write_bytes(data)
        plan = json.loads(run("plan", self.src, "--json", "--estimate", "--align-shifts", "--days=0"))
        self.assertEqual(plan["shift_aligned_files"], 1)
        run("init", self.db, "--align-shifts")
        run("import", self.db, self.src, "--days=0", "--compress")
        st = json.loads(run("status", self.db, "--json"))
        self.assertEqual(st["format_version"], 3)
        self.assertEqual(st["shift_aligned_files"], 1)
        self.assertEqual(st["payload_bytes"], plan["estimated_payload_bytes"])
        run("verify", self.db, self.src)
        run("check", self.db)
        subprocess.run([sys.executable, "-I", "-S", RECOVER, self.db, self.out], check=True)
        for name in ("a", "b"):
            self.assertEqual((self.out / name).read_bytes(), (self.src / name).read_bytes())

    def test_recovery(self):
        path = self.src / "原始"
        path.write_bytes(self.raw)
        os.link(path, self.src / "link")
        (self.src / "symbol").symlink_to("link")
        os.setxattr(path, "user.note", b"ok")
        os.setxattr(path, b"user.\xff", b"binary name")
        (self.src / os.fsdecode(b"\xff")).write_bytes(b"raw filename")
        with (self.src / "zero").open("wb") as f:
            f.truncate(1 << 30)
        run("init", self.db)
        run("import", self.db, self.src, "--compress", "--days", "0")
        info = json.loads(run("status", self.db, "--json"))
        self.assertGreater(info["compressed_blocks"], 0)
        subprocess.run([sys.executable, "-I", "-S", RECOVER, self.db, self.out], check=True)
        self.assertTrue((self.out / "原始").samefile(self.out / "link"))
        self.assertEqual(os.getxattr(self.out / "link", "user.note"), b"ok")
        self.assertEqual(os.getxattr(self.out / "link", b"user.\xff"), b"binary name")
        self.assertEqual((self.out / os.fsdecode(b"\xff")).read_bytes(), b"raw filename")
        self.assertEqual((self.out / "zero").stat().st_size, 1 << 30)
        self.assertEqual((self.out / "symbol").read_bytes(), self.raw)

    def test_recovery_refuses_damaged_block(self):
        self.check_damaged("UPDATE objects SET payload=zeroblob(length(payload))")

    def test_recovery_refuses_damaged_namespace(self):
        self.check_damaged("UPDATE nodes SET links=0 WHERE ino<>1")

    def test_recovery_refuses_damaged_allocation(self):
        self.check_damaged("UPDATE nodes SET allocated=0 WHERE ino<>1")

    def test_recovery_refuses_hidden_entry(self):
        self.check_damaged("UPDATE entries SET cookie=0")

    def test_recovery_refuses_damaged_references(self):
        self.check_damaged("UPDATE objects SET refs=refs+1")

    def test_recovery_refuses_set_id_bits(self):
        self.check_damaged("UPDATE nodes SET mode=mode|2048 WHERE ino<>1")

    def check_damaged(self, sql):
        (self.src / "bad").write_bytes(self.raw)
        run("init", self.db)
        run("import", self.db, self.src)
        con = sqlite3.connect(self.db / "coldfs.db")
        with con:
            con.execute(sql)
        con.close()
        for command in ([sys.executable, RECOVER, self.db, self.out], [BIN, "export", self.db, self.out]):
            result = subprocess.run(command, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(self.out.exists())


if __name__ == "__main__":
    unittest.main()
