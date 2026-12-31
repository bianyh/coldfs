#!/usr/bin/env python3
"""Exercise one continuous Linux FUSE mount with bounded disposable test data.

Run python3 -B scripts/soak.py bin/coldfs --seconds 3600 > soak.jsonl
The scratch directory is retained on failure. Use a private local TMPDIR.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import platform
import random
import shutil
import subprocess
import sys
import tempfile
import time

from mount_test import BINARY, BLOCK, cli, is_mounted, mounted, status

WORKERS = 4
PER_WORKER = 8


def event(kind, **values):
    print(json.dumps(dict(event=kind, utc=datetime.now(timezone.utc).isoformat(), **values),
                     sort_keys=True), flush=True)


def expect(value, context):
    if not value:
        raise RuntimeError(context)


def exercise(view, files, cycle, worker):
    rng = random.Random(5841 + cycle * WORKERS + worker)
    slot = worker * PER_WORKER + cycle % PER_WORKER
    name = f"file{slot}"
    path = view / name
    ref = bytearray(files[name])
    with path.open("r+b", buffering=0) as fp:
        expect(fp.read() == ref, (name, cycle, "initial"))
        pos = rng.randrange(2 * BLOCK + 1)
        data = rng.randbytes(4096)
        if len(ref) < pos:
            ref.extend(bytes(pos - len(ref)))
        ref[pos:pos + len(data)] = data
        expect(os.pwrite(fp.fileno(), data, pos) == len(data), "short write")
        if (cycle + worker) % 13 == 0:
            size = rng.randrange(1, 2 * BLOCK + 1)
            fp.truncate(size)
            del ref[size:]
            if len(ref) < size:
                ref.extend(bytes(size - len(ref)))
        os.fsync(fp.fileno())
        if (cycle + worker) % 17 == 0:
            tmp = view / f"tmp{worker}"
            with tmp.open("xb") as out:
                out.write(ref + b"replaced")
                out.flush()
                os.fsync(out.fileno())
            os.replace(tmp, path)
            expect(os.pread(fp.fileno(), len(ref) + 1, 0) == ref, (name, cycle, "old handle"))
            ref.extend(b"replaced")
        if (cycle + worker) % 19 == 0:
            link = view / f"alias{worker}"
            os.link(path, link)
            expect(link.read_bytes() == ref, (name, cycle, "link"))
            link.unlink()
    expect(path.read_bytes() == ref, (name, cycle, "readback"))
    files[name] = bytes(ref)


def check_tree(base, files):
    expect({p.name for p in base.iterdir()} == set(files), "unexpected namespace")
    digest = hashlib.sha256()
    for name, expected in sorted(files.items()):
        data = (base / name).read_bytes()
        expect(data == expected, f"final mismatch in {name}")
        digest.update(name.encode() + b"\0" + hashlib.sha256(data).digest())
    return digest.hexdigest()


def run(base, opts):
    src, store, view = base / "input", base / "storage", base / "view"
    src.mkdir()
    view.mkdir()
    files = {f"file{i}": bytes([i + 1]) * (2 * BLOCK) for i in range(WORKERS * PER_WORKER)}
    files["invariant"] = random.Random(123).randbytes(32000) * 32
    files["duplicate"] = files["invariant"]
    for name, data in files.items():
        (src / name).write_bytes(data)
    config = base / "config.json"
    config.write_text(json.dumps(dict(pause_under_load=False, interval_seconds=30,
                                      tiers=[dict(days=0, level=3)], min_kib=0, hot_opens=3,
                                      cache_mib=8, mib_per_second=8)))
    version = cli("version").decode().strip()
    event("configuration", binary=version, kernel=platform.release(), workers=WORKERS,
          requested_seconds=opts.seconds, interval_seconds=opts.interval,
          binary_sha256=hashlib.sha256(Path(BINARY).read_bytes()).hexdigest(),
          test_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest())
    cycle = samples = scans = 0
    high_rss = high_fds = high_disk = 0
    last_scan = ""
    longest = 0
    with mounted(store, view, "--config", config, source=src) as proc:
        start = time.monotonic()
        next_sample = start
        with ThreadPoolExecutor(max_workers=WORKERS) as pool:
            while True:
                t = time.monotonic()
                jobs = [pool.submit(exercise, view, files, cycle, i) for i in range(WORKERS)]
                for job in jobs:
                    job.result(timeout=90)
                cycle += 1
                longest = max(longest, time.monotonic() - t)
                if time.monotonic() >= next_sample:
                    snapshot = status(store)
                    health = snapshot["live"]
                    expect(health["pid"] == proc.pid and not health.get("last_error"), health)
                    if last_scan != health["last_scan"] and not health["last_scan"].startswith("0001-"):
                        last_scan = health["last_scan"]
                        scans += 1
                    info = Path(f"/proc/{proc.pid}")
                    lines = (info / "status").read_text().splitlines()
                    rss = int(next(x for x in lines if x.startswith("VmRSS:")).split()[1])
                    fds = len(list((info / "fd").iterdir()))
                    disk = snapshot["allocated_bytes"]
                    high_rss, high_fds = max(high_rss, rss), max(high_fds, fds)
                    high_disk = max(high_disk, disk)
                    expect(health["cache_bytes"] <= 8 * (1 << 20), "cache limit exceeded")
                    expect((view / "invariant").read_bytes() == files["invariant"], "invariant")
                    samples += 1
                    event("sample", elapsed=round(time.monotonic() - start, 2), cycle=cycle,
                          rss_kib=rss, descriptors=fds, allocated=disk, observed_scans=scans,
                          unlinked=snapshot["unlinked_inodes"], cache=health["cache_bytes"],
                          compressed=snapshot["compressed_blocks"], max_cycle_s=round(longest, 3))
                    next_sample = time.monotonic() + opts.sample
                delay = min(start + opts.seconds, t + opts.interval) - time.monotonic()
                if delay > 0:
                    time.sleep(delay)
                if time.monotonic() - start >= opts.seconds:
                    break
        digest = check_tree(view, files)
        elapsed = time.monotonic() - start
    check = json.loads(cli("check", store, "--json"))
    expect(check["unlinked_inodes"] == 0, check)
    cli("backup", store, base / "backup")
    cli("export", base / "backup", base / "exported")
    expect(check_tree(base / "exported", files) == digest, "backup recovery")
    extractor = Path(__file__).resolve().parent.parent / "tools" / "recover.py"
    subprocess.run([sys.executable, "-I", "-S", extractor, store, base / "recovered"],
                   check=True, timeout=180)
    expect(check_tree(base / "recovered", files) == digest, "independent extractor")
    event("pass", elapsed=round(elapsed, 2), cycles=cycle, mutations=cycle * WORKERS,
          samples=samples, observed_scans=scans, max_rss_kib=high_rss, max_fds=high_fds,
          max_allocated=high_disk, max_cycle_s=round(longest, 3), integrity=check,
          export_and_recovery_sha256=digest)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary")
    parser.add_argument("--seconds", type=int, default=3600)
    parser.add_argument("--interval", type=int, default=15)
    parser.add_argument("--sample", type=int, default=60)
    args = parser.parse_args()
    if min(args.seconds, args.interval, args.sample) < 1:
        parser.error("positive durations are required")
    cli("doctor")
    root = Path(tempfile.mkdtemp(prefix="coldfs-soak-"))
    try:
        run(root, args)
    except BaseException:
        print(f"Retaining test data at {root}", file=sys.stderr)
        raise
    else:
        if not is_mounted(root / "view"):
            shutil.rmtree(root)
