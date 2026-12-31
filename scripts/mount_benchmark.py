#!/usr/bin/env python3
"""Measure application launch and small reads on disposable native and FUSE paths.

Use an executable local filesystem for TMPDIR. No system caches are dropped.
"""
import _ctypes
import json
import math
import os
from pathlib import Path
import random
import shutil
import statistics
import subprocess
import sys
import tempfile
import time

from mount_test import BLOCK, cli, compressed_counts, is_mounted, mounted

BLOCKS = 128
LAUNCHES = 20
CODE = """
import _ctypes, sample, sys
if not _ctypes.__file__.startswith(sys.argv[1] + '/') or sample.answer() != 42:
    raise RuntimeError('application did not use the test tree')
"""


def distribution(samples):
    return {
        "samples": len(samples),
        "median_ms": round(statistics.median(samples), 5),
        "p95_ms": round(sorted(samples)[math.ceil(len(samples) * .95) - 1], 5),
    }


def measure(root, reads):
    env = dict(os.environ, PYTHONHOME=sys.base_prefix, PYTHONPATH=str(root))

    def launch():
        start = time.perf_counter_ns()
        # Capture the pipe so communicate waits for EOF. A timed wait()
        # alone uses exponential polling on some Python versions, rounding
        # short launches up to roughly 15, 31 or 63 milliseconds.
        subprocess.run([root / "python", "-S", "-B", "-c", CODE, root],
                       cwd=root, env=env, stdout=subprocess.PIPE, timeout=30, check=True)
        return (time.perf_counter_ns() - start) / 1e6

    result = {
        "first_launch_ms": round(launch(), 5),
        "repeat_launch": distribution([launch() for _ in range(LAUNCHES)]),
    }
    with (root / "data").open("rb", buffering=0) as fp:
        for key in ("first_random_4k", "repeat_random_4k"):
            samples = []
            for offset, expected in reads:
                start = time.perf_counter_ns()
                actual = os.pread(fp.fileno(), 4096, offset)
                samples.append((time.perf_counter_ns() - start) / 1e6)
                if actual != expected:
                    raise RuntimeError(f"invalid bytes at {offset}")
            result[key] = distribution(samples)
    return result


def run(base):
    source, view, store = base / "source", base / "view", base / "store"
    source.mkdir()
    view.mkdir()
    shutil.copy(sys.executable, source / "python")
    extension = Path(_ctypes.__file__)
    shutil.copy(extension, source / extension.name)
    (source / "sample.py").write_text("def answer(): return 42\n" + "# repeated\n" * 4096)
    rng = random.Random(4180)
    reads = []
    with (source / "data").open("wb") as fp:
        for i in range(BLOCKS):
            # Each block is distinct, with four repeated 32 KiB segments.
            part = rng.randbytes(BLOCK // 4)
            fp.write(part * 4)
            reads.append((i * BLOCK + 4096, part[4096:8192]))
    rng.shuffle(reads)

    cli("init", store)
    cli("import", store, source)
    result = {
        "kernel": os.uname().release,
        "python": sys.version.split()[0],
        "data_bytes": BLOCK * BLOCKS,
        "native": measure(source, reads),
    }
    with mounted(store, view, "--read-only"):
        result["fuse_raw"] = measure(view, reads)
    cli("scan", store, "--days", "0", "--min-kib", "0")
    counts = compressed_counts(store, ["python", extension.name, "data", "sample.py"])
    if counts["data"] != BLOCKS:
        raise RuntimeError("insufficient compressed blocks for the measurement")
    result["compressed_blocks"] = counts
    with mounted(store, view, "--read-only"):
        result["fuse_compressed"] = measure(view, reads)
    cli("verify", store, source)
    cli("check", store)
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    cli("doctor")
    directory = Path(tempfile.mkdtemp(prefix="coldfs-latency-"))
    try:
        run(directory)
    finally:
        if not is_mounted(directory / "view"):
            shutil.rmtree(directory)
