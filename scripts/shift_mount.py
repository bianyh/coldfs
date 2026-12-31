#!/usr/bin/env python3
"""Exercise v3 through Linux FUSE including fsync, SIGKILL and remounts.

All files are generated under one fresh private directory. The only signal
targets the mount process created by this script. --seconds 0 runs one cycle.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import mmap
import os
from pathlib import Path
import platform
import random
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time

from mount_test import BLOCK, BINARY, cli, mounted, status, is_mounted
from soak import check_tree, event, expect


HEADS = (0, 1, 7, 4095, 4096, 65535, 65536, BLOCK-1)
WORKERS = 4


def make_versions(src):
    rng = random.Random(22123)
    base = b"".join(rng.randbytes(BLOCK//8)*8 for _ in range(12))
    files = {}
    for i, shift in enumerate(HEADS):
        name = f"revision-{i}"
        data = bytes([i+1])*shift + base
        (src / name).write_bytes(data)
        files[name] = data
    return files


def check_layout(store):
    with sqlite3.connect((store / "coldfs.db").as_uri() + "?mode=ro", uri=True) as db:
        rows = db.execute("""SELECT n.first_block FROM nodes n JOIN entries e
                  ON n.ino=e.child ORDER BY e.name""").fetchall()
        expect(tuple(row[0] for row in rows) == HEADS, rows)
    db.close()


def change(view, files, cycle, worker):
    slot = (cycle % 2)*WORKERS + worker
    name = f"revision-{slot}"
    path = view / name
    ref = bytearray(files[name])
    rng = random.Random(777777+cycle*WORKERS+worker)
    start = HEADS[slot] + (cycle//2 % 11)*BLOCK
    pos = max(0, start-rng.randrange(1, 4097))
    data = rng.randbytes(8193)
    with path.open("r+b", buffering=0) as f:
        fd = f.fileno()
        expect(os.pread(fd, len(data), pos) == ref[pos:pos+len(data)], (cycle, name, "before"))
        if (cycle+worker) % 3 == 0:
            with mmap.mmap(fd, 0, access=mmap.ACCESS_WRITE) as pages:
                pages[pos:pos+len(data)] = data
                pages.flush()
        else:
            expect(os.pwrite(fd, data, pos) == len(data), (cycle, name, "short write"))
        ref[pos:pos+len(data)] = data
        if (cycle+worker) % 11 == 0:
            length = HEADS[slot] + rng.randrange(4, 12)*BLOCK + rng.choice((-1, 0, 1))
            f.truncate(length)
            f.truncate(len(ref))
            ref[length:] = bytes(len(ref)-length)
        os.fsync(fd)
        expect(os.pread(fd, len(data), pos) == ref[pos:pos+len(data)], (cycle, name, "after"))
    files[name] = bytes(ref)


def rescue(base, store, files):
    dst, backup = base / "rescued", base / "backup"
    cli("backup", store, backup)
    extractor = Path(__file__).resolve().parent.parent / "tools" / "recover.py"
    subprocess.run([sys.executable, "-I", "-S", extractor, backup, dst], check=True, timeout=180)
    digest = check_tree(dst, files)
    shutil.rmtree(dst)
    shutil.rmtree(backup)
    return digest


def run(root, opt):
    src, store, view = root / "source", root / "store", root / "view"
    src.mkdir()
    view.mkdir()
    files = make_versions(src)
    config = root / "policy.json"
    config.write_text(json.dumps(dict(min_kib=0, tiers=[dict(days=0, level=3)],
                                      pause_under_load=False, interval_seconds=20,
                                      cache_mib=4, hot_opens=3, mib_per_second=10)))
    cli("init", store, "--align-shifts")
    cli("import", store, src, "--config", config, "--compress")
    cli("verify", store, src)
    check_layout(store)
    initial = status(store)
    expect(initial["format_version"] == 3 and initial["shift_aligned_files"] == len(HEADS)-1
           and initial["compressed_blocks"] > 0, initial)
    event("configuration", binary=cli("version").decode().strip(),
          binary_sha256=hashlib.sha256(Path(BINARY).read_bytes()).hexdigest(),
          test_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
          kernel=platform.release(), requested_seconds=opt.seconds, workers=WORKERS,
          restart_seconds=opt.restart, interval_seconds=opt.interval, first_block_bytes=HEADS)
    start = time.monotonic()
    cycle = restarts = checks = 0
    max_rss = max_fds = max_alloc = 0
    with ThreadPoolExecutor(max_workers=WORKERS) as pool:
        while True:
            with mounted(store, view, "--config", config) as proc:
                check_tree(view, files)
                stop = min(start+opt.seconds, time.monotonic()+opt.restart)
                sample = 0
                while True:
                    now = time.monotonic()
                    tasks = [pool.submit(change, view, files, cycle, i) for i in range(WORKERS)]
                    for task in tasks:
                        task.result(timeout=90)
                    cycle += 1
                    if now >= sample:
                        snapshot = status(store)
                        live = snapshot["live"]
                        expect(live["pid"] == proc.pid and not live.get("last_error"), live)
                        expect(live["cache_bytes"] <= 4 << 20, "cache limit exceeded")
                        info = Path(f"/proc/{proc.pid}")
                        lines = (info / "status").read_text().splitlines()
                        rss = int(next(x for x in lines if x.startswith("VmRSS:")).split()[1])
                        max_rss = max(max_rss, rss)
                        max_fds = max(max_fds, len(list((info / "fd").iterdir())))
                        max_alloc = max(max_alloc, snapshot["allocated_bytes"])
                        sample = now+120
                    delay = min(stop, now+opt.interval) - time.monotonic()
                    if delay > 0:
                        time.sleep(delay)
                    if time.monotonic() >= stop:
                        break
                # Every worker has completed fsync. Force termination without
                # a pre-kill checkpoint, then verify against out-of-process data.
                proc.kill()
                proc.wait(timeout=20)
            restarts += 1
            verified = json.loads(cli("check", store, "--json"))
            expect(not verified["unlinked_inodes"], verified)
            digest = rescue(root, store, files)
            checks += 1
            event("recovery", elapsed=round(time.monotonic()-start, 3), cycle=cycle,
                  restarts=restarts, sha256=digest, checked=verified["objects_checked"],
                  max_fds=max_fds, max_rss_kib=max_rss, max_allocated=max_alloc)
            if time.monotonic()-start >= opt.seconds:
                break
    with mounted(store, view, "--read-only"):
        expect(check_tree(view, files) == digest, "read-only remount")
    check_layout(store)
    cli("export", store, root / "export")
    expect(check_tree(root / "export", files) == digest, "export after final restart")
    expect(files["revision-0"] != (src / "revision-0").read_bytes(), "fixture was not changed")
    cli("check", store)
    event("pass", elapsed=round(time.monotonic()-start, 3), cycles=cycle,
          mutations=cycle*WORKERS, crashes=restarts, independent_recoveries=checks,
          max_rss_kib=max_rss, max_fds=max_fds, max_allocated=max_alloc,
          export_and_recovery_sha256=digest)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary")
    parser.add_argument("--seconds", type=int, default=0)
    parser.add_argument("--interval", type=int, default=5)
    parser.add_argument("--restart", type=int, default=900)
    opt = parser.parse_args()
    if opt.seconds < 0 or opt.interval <= 0 or opt.restart <= 0:
        parser.error("invalid timing")
    cli("doctor")
    root = Path(tempfile.mkdtemp(prefix="coldfs-shift-"))
    try:
        run(root, opt)
    except BaseException:
        print(f"Test data retained at {root}", file=sys.stderr)
        raise
    else:
        if not is_mounted(root / "view"):
            shutil.rmtree(root)
