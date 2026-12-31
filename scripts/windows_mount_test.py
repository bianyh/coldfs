#!/usr/bin/env python3
"""WinFsp acceptance test on an unused drive in a disposable Windows session."""
import contextlib
import ctypes
import json
import mmap
import os
from pathlib import Path
import secrets
import sqlite3
import subprocess
import sys
import tempfile
import time

from portable_test import cli


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def unused_letter():
    drives = ctypes.windll.kernel32.GetLogicalDrives()
    require(drives, "no logical drives reported")
    return next(chr(ord("A")+n) + ":" for n in range(25, 3-1, -1) if not drives & (1 << n))


def build_pair(work, src):
    (work / "native.c").write_text("""
__declspec(dllexport) int answer(void) {
    static const unsigned char data[260000] = {41};
    return *(volatile const unsigned char *)data + 1;
}
""", encoding="ascii")
    (work / "app.c").write_text("""
#include <stdio.h>
__declspec(dllimport) int answer(void);
int main(void) { printf("coldfs-%d\\n", answer()); return 0; }
""", encoding="ascii")
    subprocess.run(["gcc", "-Os", "-shared", "-o", src / "cold-answer.dll",
                    "native.c", "-Wl,--out-implib,libanswer.a"], cwd=work, check=True)
    subprocess.run(["gcc", "-Os", "-o", src / "app.exe", "app.c", "libanswer.a"],
                   cwd=work, check=True)


def check_codecs(db):
    uri = (db / "coldfs.db").as_uri() + "?mode=ro"
    with contextlib.closing(sqlite3.connect(uri, uri=True)) as conn:
        for name in (b"app.exe", b"cold-answer.dll", b"data.bin"):
            count, = conn.execute("""
                SELECT count(*) FROM entries e JOIN blocks b ON b.ino=e.child
                JOIN objects o ON o.id=b.object WHERE e.name=? AND o.codec>0
                """, (name,)).fetchone()
            require(count, f"fixture not compressed: {name!r}")


def wait_gone(view):
    deadline = time.monotonic() + 30
    while view.exists():
        require(time.monotonic() < deadline, "drive did not detach")
        time.sleep(0.1)


@contextlib.contextmanager
def mounted(binary, db, letter, token, *flags):
    view = Path(letter + "\\")
    proc = subprocess.Popen([binary, "mount", db, letter, *flags])
    try:
        deadline = time.monotonic() + 40
        while True:
            require(proc.poll() is None, f"mount stopped with code {proc.returncode}")
            try:
                if (view / "owner").read_bytes() == token:
                    status = json.loads(cli(binary, "status", db, "--json"))
                    if status.get("live", {}).get("pid") == proc.pid:
                        break
            except OSError:
                pass
            require(time.monotonic() < deadline, "WinFsp drive or live metrics failed to appear")
            time.sleep(0.2)
        cli(binary, "scan", db, reject=True)
        yield view, proc
        if proc.poll() is None:
            cli(binary, "unmount", letter)
            require(proc.wait(timeout=30) == 0, "unclean shutdown")
        wait_gone(view)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=15)


def test(binary, work):
    src, db = work / "src", work / "db"
    src.mkdir()
    token = secrets.token_bytes(32)
    (src / "owner").write_bytes(token)
    data = bytes(range(256)) * 8193
    (src / "data.bin").write_bytes(data)
    seed = secrets.token_bytes(1024 * 1024)
    (src / "asset-0").write_bytes(seed)
    (src / "asset-1").write_bytes(b"prefix" + seed)
    build_pair(work, src)
    cli(binary, "doctor")
    cli(binary, "init", db, "--align-shifts")
    cli(binary, "import", db, src, "--compress", "--days=0", "--min-kib=0")
    cli(binary, "verify", db, src)
    check_codecs(db)
    require(json.loads(cli(binary, "status", db, "--json"))["shift_aligned_files"] == 1,
            "expected a shifted asset")
    drive = unused_letter()
    print(f"Mounting {drive}, testing compressed executable and DLL", flush=True)
    with mounted(binary, db, drive, token, "--no-scan") as (view, _):
        asset = view / "asset-1"
        require(asset.read_bytes() == b"prefix" + seed, "shifted read")
        with asset.open("r+b") as fp:
            fp.seek(4)
            fp.write(b"edge")
            fp.flush()
            os.fsync(fp.fileno())
        require(asset.read_bytes() == b"prefedge" + seed[2:], "shifted update")
        require((view / "asset-0").read_bytes() == seed, "copy-on-write isolation")
        require((view / "DATA.BIN").read_bytes() == data, "case-insensitive data")
        require("data.bin" in os.listdir(view), "directory listing")
        start = time.perf_counter()
        out = subprocess.check_output([view / "app.exe"], cwd=view, timeout=30)
        require(out.strip() == b"coldfs-42", str(out))
        print(f"Native program and DLL started in {(time.perf_counter()-start)*1000:.2f} ms",
              flush=True)
        with (view / "data.bin").open("rb") as f, mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ) as mm:
            require(mm[120000:270000] == data[120000:270000], "mapped content")
        folder = view / "新建"
        folder.mkdir()
        (folder / "old").write_bytes(b"old")
        with (folder / "part").open("wb") as out:
            out.write(data)
            out.truncate(170000)
            out.flush()
            os.fsync(out.fileno())
        os.replace(folder / "part", folder / "old")
        require((folder / "OLD").read_bytes() == data[:170000], "replacement")
        (folder / "old").unlink()
        folder.rmdir()
    cli(binary, "check", db)
    print("Checking read-only mount", flush=True)
    with mounted(binary, db, drive, token, "--read-only") as (view, _):
        require((view / "data.bin").read_bytes() == data, "read-only payload")
        for path in (view / "newname", view / "data.bin"):
            try:
                path.write_bytes(b"change")
            except OSError:
                continue
            raise AssertionError(f"read-only volume allowed writing {path}")
    print("Checking process crash after fsync", flush=True)
    with mounted(binary, db, drive, token, "--days=0", "--min-kib=0") as (view, proc):
        with (view / "durable").open("wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        proc.kill()
        proc.wait(timeout=30)
    cli(binary, "check", db)
    require(cli(binary, "cat", db, "durable") == data, "lost acknowledged write")
    with mounted(binary, db, drive, token, "--no-scan") as (view, _):
        require((view / "durable").read_bytes() == data, "crash recovery on remount")
    cli(binary, "check", db)
    print("WinFsp acceptance test passed")


if __name__ == "__main__":
    if sys.platform != "win32":
        sys.exit("Requires Windows with WinFsp")
    with tempfile.TemporaryDirectory(prefix="coldfs-winfsp-") as root:
        test(Path(sys.argv[1]).resolve(strict=True), Path(root))
