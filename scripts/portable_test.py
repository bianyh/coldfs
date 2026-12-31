#!/usr/bin/env python3
"""End-to-end tests using native filesystem APIs. No mount or admin access needed."""
import hashlib
import json
import os
import pathlib
import platform
import random
import subprocess
import sys
import tempfile

Path = pathlib.Path


def cli(binary, *args, reject=False):
    p = subprocess.run([binary, *args], stdout=subprocess.PIPE,
                       stderr=subprocess.PIPE, timeout=90)
    if (p.returncode == 0) == reject or p.returncode < 0 or p.returncode > 1:
        raise AssertionError(f"{args} returned {p.returncode}: {p.stderr.decode(errors='replace')}")
    return p.stdout


def files(root):
    return {p.relative_to(root).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in root.rglob("*") if p.is_file()}


def exercise(binary, root):
    src = root / "source"
    db = root / "store #1"
    backup = root / "backup"
    dst = root / "export"
    folder = src / "多语言"
    folder.mkdir(parents=True)
    (src / "empty").mkdir()
    (src / "zero").touch()
    raw = random.Random(20261231).randbytes(1536 * 1024 + 17)
    (src / "random").write_bytes(raw)
    (folder / "copy").write_bytes(raw)
    text = b"block\x00" * (1024 * 1024)
    (folder / "log.txt").write_bytes(text)
    os.link(folder / "log.txt", src / "alias")
    with (src / "sparse").open("wb") as f:
        f.seek(12 * 1024 * 1024 + 999)
        f.write(b"tail")
    expected = files(src)
    plan = json.loads(cli(binary, "plan", src, "--estimate", "--days=0", "--json"))
    assert plan["problems"] == 0 and plan["extra_hardlinks"] == 1, plan
    cli(binary, "init", db)
    cli(binary, "init", db, reject=True)
    cli(binary, "import", db, src)
    cli(binary, "verify", db, src)
    cli(binary, "scan", db, "--days=0", "--min-kib=0")
    stats = json.loads(cli(binary, "status", db, "--json"))
    assert stats["compressed_blocks"] > 0 and stats["dedup_saved_bytes"] >= len(raw), stats
    assert stats["allocated_bytes"] > 0
    assert cli(binary, "cat", db, "多语言/log.txt") == text
    assert cli(binary, "cat", db, "alias") == text
    cli(binary, "cat", db, "../source/random", reject=True)
    cli(binary, "backup", db, backup)
    cli(binary, "backup", db, backup, reject=True)
    cli(binary, "export", db, src, reject=True)
    cli(binary, "restore", db, "--all")
    cli(binary, "verify", db, src)
    assert json.loads(cli(binary, "status", db, "--json"))["compressed_blocks"] == 0
    cli(binary, "check", db)
    cli(binary, "check", backup)
    cli(binary, "export", backup, dst)
    cli(binary, "export", db, dst, reject=True)
    assert files(src) == expected == files(dst)
    assert (dst / "empty").is_dir()
    assert os.path.samefile(dst / "alias", dst / "多语言/log.txt")
    # Compare bytes even when timestamps and length are unchanged.
    before = (src / "random").stat()
    (src / "random").write_bytes(bytes([255 ^ raw[0]]) + raw[1:])
    os.utime(src / "random", ns=(before.st_atime_ns, before.st_mtime_ns))
    cli(binary, "verify", db, src, reject=True)
    # A v3 import must preserve byte positions on either side of its
    # initial short block on every host. This also covers non-ASCII paths.
    aligned = root / "aligned"
    versions = root / "versions"
    versions.mkdir()
    (versions / "a").write_bytes(raw)
    (versions / "b").write_bytes(b"header" + raw)
    trial = json.loads(cli(binary, "plan", versions, "--estimate", "--align-shifts", "--json"))
    assert trial["shift_aligned_files"] == 1, trial
    cli(binary, "init", "--align-shifts", aligned)
    cli(binary, "import", aligned, versions)
    cli(binary, "check", aligned)
    cli(binary, "verify", aligned, versions)
    shifted = json.loads(cli(binary, "status", aligned, "--json"))
    assert shifted["shift_aligned_files"] == 1 and shifted["format_version"] == 3, shifted
    assert cli(binary, "cat", aligned, "b") == b"header" + raw
    cli(binary, "export", aligned, root / "versions-export")
    assert files(versions) == files(root / "versions-export")
    if os.name == "nt":
        # Explorer uses Zone.Identifier to carry origin metadata. Never
        # silently discard it when creating a portable single-stream store.
        (src / "random:Zone.Identifier").write_bytes(b"[ZoneTransfer]\r\nZoneId=3\r\n")
        cli(binary, "plan", src, reject=True)
        cli(binary, "plan", os.environ["SystemRoot"], reject=True)
        cli(binary, "mount", db, "C:", reject=True)
        cli(binary, "mount", db, "Z:", "--noexec", reject=True)
        cli(binary, "unmount", "C:", reject=True)
    print(json.dumps({"platform": platform.system(), "machine": platform.machine(),
                      "files_checked": len(expected), "shifted_checked": shifted["shift_aligned_files"], "compressed_blocks": stats["compressed_blocks"],
                      "payload": stats["payload_bytes"], "allocated": stats["allocated_bytes"],
                      "deduplicated": stats["dedup_saved_bytes"]}, sort_keys=True))


if __name__ == "__main__":
    if not __debug__:
        sys.exit("Run without -O so validation assertions are active")
    with tempfile.TemporaryDirectory(prefix="coldfs-portable-") as tmp:
        exercise(Path(sys.argv[1]).resolve(strict=True), Path(tmp))
