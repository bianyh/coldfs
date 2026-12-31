#!/usr/bin/env python3
"""Concurrent WinFsp test in a private disposable directory and unused drive.

Requires CPython for Windows. An in-memory model survives all daemon exits.
Run the default short smoke test first. Increase --seconds on a test machine.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import ctypes as ct
from datetime import datetime, timezone
import hashlib
import json
import mmap
import os
from pathlib import Path
import platform
import random
import secrets
import sys
import tempfile
import time

from windows_mount_test import cli, mounted, require, unused_letter


BLOCK = 128 << 10
WORKERS = 4
SLOTS = 4


def event(name, **fields):
    record = dict(event=name, utc=datetime.now(timezone.utc).isoformat(), **fields)
    print(json.dumps(record, sort_keys=True), flush=True)


def resources(proc):
    # PROCESS_MEMORY_COUNTERS contains two DWORDs and eight SIZE_Ts.
    class Counters(ct.Structure):
        _fields_ = [("cb", ct.c_uint32), ("faults", ct.c_uint32),
                    ("peak_working_set", ct.c_size_t), ("working_set", ct.c_size_t),
                    ("rest", ct.c_size_t * 6)]

    counters = Counters()
    counters.cb = ct.sizeof(counters)
    count = ct.c_uint32(0)
    handle = ct.c_void_p(int(proc._handle))  # Owned by subprocess.Popen.
    require(ct.windll.psapi.GetProcessMemoryInfo(handle, ct.byref(counters), counters.cb),
            "GetProcessMemoryInfo")
    require(ct.windll.kernel32.GetProcessHandleCount(handle, ct.byref(count)),
            "GetProcessHandleCount")
    return counters.peak_working_set, count.value


def prepare(root):
    rng = random.Random(1027742)
    files = {"owner": secrets.token_bytes(32)}
    base = b"".join(rng.randbytes(BLOCK//4)*4 for _ in range(8))
    files["base.bin"] = base
    for slot in range(SLOTS*WORKERS):
        head = bytes([slot+1]) * (slot+1)
        files[f"file-{slot:02}.bin"] = head + base
    for name, data in files.items():
        (root / name).write_bytes(data)
    return files


def verify(view, files):
    require(set(os.listdir(view)) == set(files), "unexpected drive contents")
    digest = hashlib.sha256()
    for name, expected in sorted(files.items()):
        data = (view / name).read_bytes()
        require(data == expected, f"mismatch in {name}")
        if name != "owner":
            digest.update(name.encode() + b"\0" + hashlib.sha256(data).digest())
    return digest.hexdigest()


def exercise(view, files, cycle, worker):
    # Each worker owns four files. The base remains immutable even though
    # all sixteen initially share its objects.
    slot = worker*SLOTS + cycle % SLOTS
    name = f"file-{slot:02}.bin"
    path = view / name
    rng = random.Random(120481 + cycle*WORKERS + worker)
    model = bytearray(files[name])
    with path.open("r+b", buffering=0) as f:
        require(f.read() == model, f"initial content in {name}")
        n = rng.randrange(1024, 16385)
        data = rng.randbytes(n)
        pos = max(0, (slot+1) + (cycle % 5)*BLOCK - n//2)
        if (cycle+worker) % 3 == 0:
            with mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_WRITE) as pages:
                pages[pos:pos+n] = data
                pages.flush()
        else:
            f.seek(pos)
            require(f.write(data) == n, f"short write in {name}")
        model[pos:pos+n] = data
        if (cycle+worker) % 7 == 0:
            shrink = 6*BLOCK + rng.randrange(0, BLOCK)
            f.truncate(shrink)
            f.truncate(shrink+8192)
            del model[shrink:]
            model.extend(bytes(8192))
        os.fsync(f.fileno())
    if (cycle+worker) % 17 == 0:
        part = view / f"temporary-{worker}"
        model.extend(b"replace")
        with part.open("xb") as out:
            require(out.write(model) == len(model), "short replacement")
            out.flush()
            os.fsync(out.fileno())
        os.replace(part, path)
    require((view / name.upper()).read_bytes() == model, f"readback in {name}")
    files[name] = bytes(model)


def run(binary, work, opt):
    src, db = work / "source", work / "store"
    src.mkdir()
    files = prepare(src)
    config = work / "policy.json"
    config.write_text(json.dumps(dict(min_kib=0, tiers=[dict(days=0, level=3)],
                                      pause_under_load=False, interval_seconds=8,
                                      cache_mib=8, hot_opens=5, mib_per_second=16)))
    cli(binary, "doctor")
    cli(binary, "init", db, "--align-shifts")
    cli(binary, "import", db, src, "--compress", "--config", config)
    cli(binary, "verify", db, src)
    state = json.loads(cli(binary, "status", db, "--json"))
    require(state["compressed_blocks"] > 0 and state["shift_aligned_files"] == WORKERS*SLOTS, state)
    event("configuration", binary=cli(binary, "version").decode().strip(),
          binary_sha256=hashlib.sha256(binary.read_bytes()).hexdigest(),
          test_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
          kernel=platform.version(), machine=platform.machine(), requested_seconds=opt.seconds,
          restart_seconds=opt.restart, interval_seconds=opt.interval, workers=WORKERS)
    start = time.monotonic()
    cycles = restarts = samples = max_memory = max_handles = max_alloc = 0
    with ThreadPoolExecutor(max_workers=WORKERS) as threads:
        while True:
            drive = unused_letter()
            with mounted(binary, db, drive, files["owner"], "--config", config) as (view, proc):
                verify(view, files)
                stop = min(start+opt.seconds, time.monotonic()+opt.restart)
                next_sample = 0
                while True:
                    now = time.monotonic()
                    tasks = [threads.submit(exercise, view, files, cycles, i) for i in range(WORKERS)]
                    for job in tasks:
                        job.result(timeout=90)
                    cycles += 1
                    if now >= next_sample:
                        state = json.loads(cli(binary, "status", db, "--json"))
                        live = state["live"]
                        require(not live.get("last_error") and live["pid"] == proc.pid, live)
                        require(live["cache_bytes"] <= 8 << 20, "cache budget exceeded")
                        require((view / "base.bin").read_bytes() == files["base.bin"], "base changed")
                        memory, handles = resources(proc)
                        max_memory = max(memory, max_memory)
                        max_handles = max(handles, max_handles)
                        max_alloc = max(state["allocated_bytes"], max_alloc)
                        next_sample = now+60
                        samples += 1
                        event("sample", cycle=cycles, peak_working_set=memory, handles=handles,
                              cache=live["cache_bytes"], allocated=state["allocated_bytes"],
                              elapsed=round(time.monotonic()-start, 3), restarts=restarts)
                    delay = min(stop, now+opt.interval) - time.monotonic()
                    if delay > 0:
                        time.sleep(delay)
                    if cycles >= 8 and time.monotonic() >= stop:
                        break
                # All file handles have been closed after flush and fsync.
                proc.kill()
                proc.wait(timeout=20)
            restarts += 1
            checked = json.loads(cli(binary, "check", db, "--json"))
            with tempfile.TemporaryDirectory(dir=work) as td:
                backup, out = Path(td)/"backup", Path(td)/"restored"
                cli(binary, "backup", db, backup)
                cli(binary, "check", backup)
                cli(binary, "export", backup, out)
                digest = verify(out, files)
            event("recovery", cycle=cycles, elapsed=round(time.monotonic()-start, 3),
                  restarts=restarts, checked=checked["objects_checked"], sha256=digest)
            if time.monotonic()-start >= opt.seconds:
                break
    with mounted(binary, db, unused_letter(), files["owner"], "--read-only") as (view, _):
        require(verify(view, files) == digest, "read-only remount")
    cli(binary, "check", db)
    event("pass", cycles=cycles, mutations=cycles*WORKERS, crashes=restarts, samples=samples,
          max_handles=max_handles, max_allocated=max_alloc, peak_working_set=max_memory,
          export_and_recovery_sha256=digest, elapsed=round(time.monotonic()-start, 3))


if __name__ == "__main__":
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("binary", type=Path)
    ap.add_argument("--seconds", type=int, default=0)
    ap.add_argument("--interval", type=int, default=4)
    ap.add_argument("--restart", type=int, default=900)
    opt = ap.parse_args()
    if sys.platform != "win32" or opt.seconds < 0 or min(opt.interval, opt.restart) <= 0:
        ap.error("requires Windows, a nonnegative duration and positive intervals")
    with tempfile.TemporaryDirectory(prefix="coldfs-windows-soak-") as scratch:
        run(opt.binary.resolve(strict=True), Path(scratch), opt)
