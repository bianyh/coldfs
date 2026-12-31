#!/usr/bin/env python3
"""Check real concurrent FUSE access against an independent in-memory model."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import random
import shutil
import tempfile

from mount_test import BLOCK, cli, eventually, is_mounted, mounted, status

WORKERS = 4
FILES_PER_WORKER = 12
ROUNDS = 120


def exercise(view, worker, expected):
    # Disjoint names per worker keep the model deterministic even if the
    # order of writes from different threads and the scanner varies.
    rng = random.Random(worker + 177)
    for cycle in range(ROUNDS):
        index = rng.randrange(FILES_PER_WORKER) * WORKERS + worker
        path = view / f"file{index}"
        data = bytearray(expected[index])
        offset = rng.randrange(400000)
        payload = rng.randbytes(rng.randrange(1, 66000))
        with path.open("r+b", buffering=0) as fp:
            assert fp.read() == data, (path, cycle, "initial state")
            if len(data) < offset:
                data.extend(bytes(offset - len(data)))
            if cycle % 15 == 1:
                del data[offset:]
                fp.truncate(offset)
            else:
                data[offset:offset + len(payload)] = payload
                assert os.pwrite(fp.fileno(), payload, offset) == len(payload)
            if cycle % 8 == 0:
                os.fsync(fp.fileno())
            if cycle % 12 == 2:
                tmp = view / f"replacement{worker}"
                tmp.write_bytes(data + b"replacement")
                os.replace(tmp, path)
                assert os.pread(fp.fileno(), len(data) + 100, 0) == data
                data += b"replacement"
            if cycle % 10 == 3:
                link = view / f"link{worker}"
                os.link(path, link)
                assert link.read_bytes() == data
                link.unlink()
        assert path.read_bytes() == data, (path, cycle, "after mutation")
        expected[index] = bytes(data)
    return worker


def run(base):
    source, view, store = base / "source", base / "view", base / "store"
    source.mkdir()
    view.mkdir()
    rng = random.Random(73)
    expected = [rng.randbytes(11500) * 25 for _ in range(WORKERS * FILES_PER_WORKER)]
    for i, data in enumerate(expected):
        (source / f"file{i}").write_bytes(data)
    probe = view / "probe"
    original = b"".join(bytes([i + 1]) * BLOCK for i in range(48))
    (source / probe.name).write_bytes(original)
    policy = base / "policy.json"
    policy.write_text(json.dumps({
        "min_kib": 0, "hot_opens": 3, "tiers": [{"days": 0, "level": 3}],
        "interval_seconds": 1, "pause_under_load": False, "mib_per_second": 0,
    }))

    with mounted(store, view, "--config", policy, source=source):
        print("Checking compressed reads and automatic hot promotion", flush=True)
        assert probe.stat().st_blocks * 512 < len(original)
        with probe.open("rb", buffering=0) as fp:
            for i in range(48):
                start = i * BLOCK + 4096
                assert os.pread(fp.fileno(), 4096, start) == original[start:start + 4096]
        for _ in range(3):
            with probe.open("rb") as fp:
                assert fp.read(3) == original[:3]
        eventually(lambda: probe.stat().st_blocks * 512 == len(original), 60)
        assert probe.read_bytes() == original
        print("Checking concurrent reads, writes, truncates and replacement", flush=True)
        with ThreadPoolExecutor(max_workers=WORKERS) as pool:
            workers = [pool.submit(exercise, view, i, expected) for i in range(WORKERS)]
            for task in workers:
                print(f"Worker {task.result()} completed {ROUNDS} rounds", flush=True)
        health = status(store)["live"]
        assert not health.get("last_error"), health

    print(cli("check", store).decode(), flush=True)
    output = base / "export"
    cli("export", store, output)
    assert len(list(output.iterdir())) == len(expected) + 1
    assert (output / "probe").read_bytes() == original
    for i, data in enumerate(expected):
        assert (output / f"file{i}").read_bytes() == data
    print("PASS: live tiering and concurrent workload", flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("assertions must be enabled")
    cli("doctor")
    root = Path(tempfile.mkdtemp(prefix="coldfs-stress-"))
    try:
        run(root)
    finally:
        if not is_mounted(root / "view"):
            shutil.rmtree(root)
