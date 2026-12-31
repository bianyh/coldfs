#!/usr/bin/env python3
"""Reproducible, disposable on-disk CLI benchmark. No private data required."""
import argparse
import filecmp
import json
import os
from pathlib import Path
import random
import shutil
import subprocess
import tempfile
import time


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", default="bin/coldfs")
    parser.add_argument("--mib", type=int, default=32,
                        help="MiB of log data, plus a duplicate and 1/4 as much noise")
    args = parser.parse_args()
    if not 1 <= args.mib <= 16384:
        parser.error("--mib must be in 1..16384")
    binary = Path(args.binary).resolve()
    with tempfile.TemporaryDirectory(prefix="coldfs-bench-", dir=".") as tmp:
        base = Path(tmp)
        src = base / "input"
        src.mkdir()
        rng = random.Random(9137)
        size = args.mib << 20
        with (src / "log").open("wb") as fp:
            line = 0
            while fp.tell() < size:
                row = (f"2026-04-15T{line // 3600 % 24:02d}:{line // 60 % 60:02d}:"
                       f"{line % 60:02d}Z GET /item/{rng.randrange(10000)} status=200 "
                       f"latency={rng.randrange(300)}ms trace={rng.getrandbits(96):024x}\n")
                fp.write(row.encode())
                line += 1
            fp.truncate(size)
        shutil.copyfile(src / "log", src / "duplicate")
        with (src / "noise").open("wb") as fp:
            for _ in range(args.mib):
                fp.write(rng.randbytes(1 << 18))

        store = base / "store"
        config = base / "policy.json"
        config.write_text('{"mib_per_second":0}')
        report = {"input_bytes": size * 2 + size // 4}

        def invoke(name, *argv, stdout=subprocess.PIPE):
            start = time.perf_counter()
            p = subprocess.run([binary, name, store, *argv], stdout=stdout, check=True)
            report[name + "_seconds"] = round(time.perf_counter() - start, 4)
            return p.stdout

        invoke("init")
        invoke("import", src)
        report["before"] = json.loads(invoke("status", "--json"))
        report["scan"] = json.loads(invoke("scan", "--config", config, "--days", "0", "--json"))
        report["after"] = json.loads(invoke("status", "--json"))
        report["check"] = json.loads(invoke("check", "--json"))
        with open(os.devnull, "wb") as sink:
            invoke("cat", "log", stdout=sink)
        invoke("export", base / "output")
        for file in src.iterdir():
            if not filecmp.cmp(file, base / "output" / file.name, shallow=False):
                raise RuntimeError(f"roundtrip mismatch: {file}")
        report["allocated_savings_percent"] = round(
            (1 - report["after"]["allocated_bytes"] / report["input_bytes"]) * 100, 2)
        print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
