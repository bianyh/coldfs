#!/usr/bin/env python3
"""Repeatable Linux storage comparison. Writes only private test trees.

The optional Btrfs mode needs a separate, idle single-device test volume
mounted with compress=zstd:6, plus btrfs-progs. This script never formats,
mounts or unmounts anything. It compares ordinary files, not metadata parity.
"""
import argparse
from collections import defaultdict
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import platform
import random
import re
import secrets
import shutil
import statistics
import subprocess
import tempfile
import time


BLOCK = 128 << 10
SEED = 20261231
STANDARD = ("archive", "bytes", "database", "encoding", "fmt", "html", "io",
            "net", "os", "strings", "testing", "text", "time")
ENGINES = ["coldfs", "coldfs-shift", "squashfs", "dwarfs", "dwarfs-128k", "tar-zstd"]
EXTRA = ["dwarfs-wide", "tar-zstd-long", "restic"]


def run(*command, cwd=None):
    env = {k: v for k, v in os.environ.items() if not k.startswith("RESTIC_")}
    proc = subprocess.run(command, capture_output=True, timeout=1800, cwd=cwd,
                          env={**env, "LC_ALL": "C", "GOMAXPROCS": "1"})
    if proc.returncode:
        message = (proc.stderr + proc.stdout).decode(errors="replace")[-2000:]
        raise RuntimeError(f"{command[0]} exited {proc.returncode} {message}")
    return proc.stdout.decode(errors="replace")


def corpus(name, root, mib, go_src):
    root.mkdir()
    rng = random.Random(SEED)
    if name in ("snapshots", "shifted", "shuffled"):
        # Equal-size full files are all distinct. Each later revision shares
        # three quarters of a base with foreground edits at block boundaries.
        shared = [rng.randbytes(BLOCK) for _ in range(mib)]
        names = list(range(8))
        if name == "shuffled":
            # Exactly the same bytes as "shifted", with the names permuted.
            random.Random(SEED).shuffle(names)
        for revision in range(8):
            prefix = bytes([revision + 1]) * revision if name != "snapshots" else b""
            with (root / f"revision-{names[revision]}").open("wb") as f:
                f.write(prefix)
                for i, data in enumerate(shared):
                    f.write(rng.randbytes(BLOCK) if i % 4 == revision % 4 else data)
                f.truncate(mib * BLOCK)
    elif name == "logs":
        for i in range(8):
            with (root / f"log-{i}").open("wb") as f:
                while f.tell() < mib * BLOCK:
                    line = (f"2026-12-{i+1:02} node-{rng.randrange(10):02} "
                            f"req={rng.getrandbits(48):012x} path=/jobs/{rng.randrange(64)} "
                            f"status=ok size={rng.randrange(1000000)}\n").encode()
                    f.write(line)
                f.truncate(mib * BLOCK)
    elif name == "noise":
        for i in range(8):
            with (root / f"random-{i}").open("wb") as f:
                for _ in range(mib):
                    f.write(rng.randbytes(BLOCK))
    elif name == "go-source":
        for package in STANDARD:
            folder = go_src / package
            if not folder.is_dir() or folder.is_symlink():
                raise ValueError(f"expected Go source package {package}")
            for src in sorted(folder.rglob("*.go")):
                if src.is_file() and not src.is_symlink():
                    out = root / src.relative_to(go_src)
                    out.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(src, out)
    else:
        raise ValueError(name)
    for item in sorted(root.rglob("*")):
        os.utime(item, (1609459200, 1609459200))
    os.utime(root, (1609459200, 1609459200))


def digest(root):
    sha = hashlib.sha256()
    count = size = 0
    for item in sorted(root.rglob("*")):
        if item.is_symlink():
            raise ValueError("unexpected link in fixture")
        if item.is_dir():
            continue
        name = os.fsencode(item.relative_to(root))
        n = item.stat().st_size
        sha.update(len(name).to_bytes(4, "big"))
        sha.update(name)
        sha.update(n.to_bytes(8, "big"))
        with item.open("rb") as fp:
            sha.update(hashlib.file_digest(fp, "sha256").digest())
        count += 1
        size += n
    return count, size, sha.hexdigest()


def allocation(path):
    entries = path.rglob("*") if path.is_dir() else (path,)
    return sum(p.stat().st_blocks * 512 for p in entries if p.is_file())


def btrfs_usage(path):
    # Flush delayed allocation before reading the counters. Only the
    # changes on a dedicated test filesystem can be attributed to this run.
    run("btrfs", "filesystem", "sync", path)
    text = run("btrfs", "filesystem", "df", "-b", path)
    used = {"data": 0, "metadata": 0}
    for line in text.splitlines():
        m = re.match(r"^(Data|Metadata),\s*(single|DUP):.*used=(\d+)", line)
        if m:
            used[m[1].lower()] += int(m[3]) * (2 if m[2] == "DUP" else 1)
        elif line.startswith(("Data", "Metadata")):
            raise ValueError(f"unsupported Btrfs profile {line!r}")
    if used["metadata"] <= 0:
        raise ValueError(f"could not read Btrfs counters {text!r}")
    return used


def version(engine, binary):
    if engine.startswith("coldfs"):
        return run(binary, "version").strip()
    if engine.startswith("dwarfs"):
        return next(x for x in run("mkdwarfs", "-H").splitlines() if x.startswith("mkdwarfs ("))
    if engine == "squashfs":
        return run("mksquashfs", "-version").splitlines()[0]
    if engine.startswith("tar-zstd"):
        return run("tar", "--version").splitlines()[0] + " / " + run("zstd", "-V").strip()
    if engine == "restic":
        return run("restic", "version").splitlines()[0]
    if engine == "btrfs-duperemove":
        return version("btrfs", binary) + " / " + run("duperemove", "--version").strip()
    return run("btrfs", "--version").strip()


@contextmanager
def measure(box, engine, binary, src):
    image, out = box / "image", box / "extracted"
    before = btrfs_usage(box) if engine.startswith("btrfs") else None
    start = time.monotonic()
    if engine.startswith("coldfs"):
        run(binary, "init", image, *(["--align-shifts"] if engine == "coldfs-shift" else []))
        run(binary, "import", image, src, "--days=0", "--min-kib=0", "--level=6", "--compress")
    elif engine == "squashfs":
        run("mksquashfs", src, image, "-comp", "zstd", "-Xcompression-level", "6",
            "-b", str(BLOCK), "-processors", "1", "-noappend", "-no-progress", "-quiet")
    elif engine.startswith("dwarfs"):
        flags = {"dwarfs-128k": ["-S", "17", "-C", "zstd:level=6"],
                 "dwarfs-wide": ["-B", "8"]}.get(engine, [])
        run("mkdwarfs", "-i", src, "-o", image, "-N", "1", "--no-progress", *flags)
    elif engine.startswith("tar-zstd"):
        zstd = "zstd -6 --single-thread" + (" --long=27" if engine == "tar-zstd-long" else "")
        run("tar", "--sort=name", "--format=gnu", "--numeric-owner",
            "-I", zstd, "-cf", image, "-C", src, ".")
    elif engine == "restic":
        # Use an independent local repository per trial. Its key and cache
        # must never touch any existing repository or user configuration.
        password = box / "password"
        with password.open("x") as file:
            file.write(secrets.token_hex(32))
        cmd = ["restic", "--repo", image, "--no-cache", "--quiet",
               "--password-file", password, "--compression", "auto"]
        run(*cmd, "init", "--repository-version", "2")
        run(*cmd, "backup", "--host", "coldfs-fixture", ".", cwd=src)
    elif engine.startswith("btrfs"):
        shutil.copytree(src, image, copy_function=shutil.copyfile)
        if engine == "btrfs-duperemove":
            run("btrfs", "filesystem", "sync", box)
            run("duperemove", "-dr", "-b", str(BLOCK), "--io-threads=1", "--cpu-threads=1",
                "--dedupe-options=partial", image)
    else:
        raise ValueError(engine)
    if image.is_file():
        with image.open("rb") as fp:
            os.fsync(fp.fileno())
    after = btrfs_usage(box) if before else None
    saved = time.monotonic()
    row = {}
    if after:
        row["extent_bytes"] = after["data"] - before["data"]
        row["metadata_delta"] = after["metadata"] - before["metadata"]
        row["allocated"] = row["extent_bytes"] + row["metadata_delta"]
    else:
        row["allocated"] = allocation(image)
    if row["allocated"] <= 0:
        raise RuntimeError(f"unexpected usage for {engine}")
    start_unpack = time.monotonic()
    if engine.startswith("coldfs"):
        run(binary, "export", image, out)
    elif engine == "squashfs":
        run("unsquashfs", "-d", out, "-processors", "1", "-no-progress", image)
    elif engine.startswith("dwarfs"):
        out.mkdir()
        run("dwarfsextract", "-n", "1", "-i", image, "-o", out)
    elif engine.startswith("tar-zstd"):
        out.mkdir()
        run("tar", "-I", "zstd", "-xf", image, "-C", out)
    elif engine == "restic":
        run(*cmd, "restore", "latest", "--target", out)
    elif engine.startswith("btrfs"):
        # Read all bytes through the kernel view. No export is needed.
        out = image
    if not after:
        row.update(create_s=round(saved-start, 4),
                   export_s=round(time.monotonic()-start_unpack, 4))
    yield row, out


def event(kind, **data):
    print(json.dumps({"event": kind, **data}, sort_keys=True), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--mib", type=int, default=64)
    parser.add_argument("--runs", type=int, default=3)
    parser.add_argument("--go-src", type=Path, help="include selected .go files under GOROOT/src")
    parser.add_argument("--btrfs-only", type=Path, help="separate dedicated volume (measure only Btrfs)")
    parser.add_argument("--engines", nargs="+", choices=ENGINES+EXTRA, default=ENGINES)
    parser.add_argument("--duperemove", action="store_true", help="also measure Btrfs with offline dedupe")
    opts = parser.parse_args()
    if opts.runs <= 0 or opts.mib < 4 or opts.mib % 4:
        parser.error("use positive runs and a positive multiple of 4 MiB")
    if opts.duperemove and not opts.btrfs_only:
        parser.error("--duperemove requires a dedicated --btrfs-only volume")
    if len(set(opts.engines)) != len(opts.engines):
        parser.error("duplicate engine")
    binary = opts.binary.resolve()
    if opts.btrfs_only:
        opts.engines = ["btrfs", "btrfs-duperemove"] if opts.duperemove else ["btrfs"]
        volume = opts.btrfs_only.resolve(strict=True)
        if volume == Path("/") or not os.path.ismount(volume) or volume.stat().st_uid != os.geteuid():
            parser.error("specify an owned, dedicated Btrfs mount point")
        options = [line.split()[3] for line in Path("/proc/self/mounts").read_text().splitlines()
                   if line.split()[1:3] == [str(volume), "btrfs"]]
        if len(options) != 1 or "compress=zstd:6" not in options[0].split(","):
            parser.error("expected the dedicated volume to use compress=zstd:6")
    versions = {e: version(e, binary) for e in opts.engines}
    if hasattr(os, "sched_getaffinity"):
        os.sched_setaffinity(0, {min(os.sched_getaffinity(0))})
    event("configuration", versions=versions, kernel=platform.release(), python=platform.python_version(),
          machine=platform.machine(), size_mib=opts.mib, runs=opts.runs, seed=SEED,
          script_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
          coldfs_sha256=hashlib.sha256(binary.read_bytes()).hexdigest() if any(e.startswith("coldfs") for e in versions) else None)
    tests = ["snapshots", "shifted", "shuffled", "logs", "noise"]
    if opts.go_src:
        tests.append("go-source")
    for test in tests:
        with tempfile.TemporaryDirectory(prefix="coldfs-compare-") as root:
            src = Path(root) / "src"
            corpus(test, src, opts.mib, opts.go_src)
            expected = digest(src)
            event("fixture", corpus=test, files=expected[0], logical=expected[1],
                  allocated=allocation(src), content_sha256=expected[2])
            results = defaultdict(list)
            for i in range(opts.runs):
                order = opts.engines[:]
                random.Random(SEED+i).shuffle(order)
                for name in order:
                    with tempfile.TemporaryDirectory(prefix="run-", dir=opts.btrfs_only or root) as dest:
                        with measure(Path(dest), name, binary, src) as (row, out):
                            if digest(out) != expected:
                                raise RuntimeError(f"content mismatch for {test} / {name}")
                            results[name].append(row)
                            event("run", corpus=test, engine=name, trial=i+1, verified=True, **row)
            if digest(src) != expected:
                raise RuntimeError("source changed")
            for name, trials in sorted(results.items()):
                medians = {k: statistics.median(v[k] for v in trials) for k in trials[0]}
                event("median", corpus=test, engine=name, **medians)
    event("pass", verified_runs=len(tests)*len(versions)*opts.runs)


if __name__ == "__main__":
    main()
