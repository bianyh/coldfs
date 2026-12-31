#!/usr/bin/env python3
"""Disposable guest workload for fault_vm.py only. Never invoke on a host."""
import errno
import hashlib
import json
import os
from pathlib import Path
import random
import subprocess
import sys
import time

from mount_test import BINARY, BLOCK, cli, mounted, status
from soak import event, expect

MIB = 1 << 20
PAGE = 4096
STORE = Path("/work/store")
VIEW = Path("/work/view")
SOURCE = Path("/work/source")
POLICY = Path("/work/policy.json")


def guest_only():
    expect(os.getuid() == 1000 and Path.cwd() == Path("/work"), "invalid guest")
    mounts = [s.split()[:3] for s in Path("/proc/mounts").read_text().splitlines()]
    expect(["/dev/ubda", "/work", "ext4"] in mounts, "missing private guest volume")
    stat = os.statvfs("/work")
    expect(400*MIB < stat.f_blocks*stat.f_frsize <= 512*MIB, "unexpected disk")
    token, = [s for s in Path("/proc/cmdline").read_text().split() if s.startswith("coldfs_fault=")]
    return int(token.split("=", 1)[1])


def free():
    st = os.statvfs("/work")
    return st.f_bavail * st.f_frsize


def base_bytes():
    rng = random.Random(31027)
    return b"".join(rng.randbytes(BLOCK//8)*8 for _ in range(16))


def page(number):
    return random.Random(6452 + number).randbytes(PAGE)


def expected(epoch):
    result = bytearray(b"H"*(PAGE-1) + base_bytes())
    for i in range(max(1, epoch-15), epoch+1):
        at = ((i-1) % 16)*BLOCK
        result[at:at+PAGE] = page(i)
    return result


def token(number):
    return number.to_bytes(8, "little") * (PAGE//8)


def provision():
    SOURCE.mkdir()
    VIEW.mkdir()
    POLICY.write_text(json.dumps(dict(min_kib=0, reserve_mib=8, hot_opens=0, cache_mib=4,
                                      mib_per_second=0, tiers=[dict(days=0, level=3)],
                                      pause_under_load=False)))
    (SOURCE / "a").write_bytes(base_bytes())
    (SOURCE / "b").write_bytes(expected(0))
    (SOURCE / "epoch").write_bytes(token(0))
    (SOURCE / "pending").write_bytes(bytes(64*PAGE))
    cli("init", STORE, "--align-shifts")
    cli("import", STORE, SOURCE, "--config", POLICY, "--compress")
    state = status(STORE)
    expect(state["shift_aligned_files"] == 1 and state["compressed_blocks"] > 0, state)
    cli("verify", STORE, SOURCE)
    cli("backup", STORE, "/work/reference")
    os.sync()  # Only the initial fixture, before any acknowledged test write.


def validate(root, number):
    expect({p.name for p in root.iterdir()} == {"a", "b", "epoch", "pending"}, "namespace")
    expect((root / "a").read_bytes() == base_bytes(), "shared object changed")
    data = (root / "b").read_bytes()
    expect(data == expected(number), "lost or changed acknowledged write")
    expect((root / "epoch").read_bytes() == token(number), "incorrect durable rename")
    pending = (root / "pending").read_bytes()
    expect(len(pending) == 64*PAGE, "unexpected stress file size")
    greatest = 0
    for offset in range(0, len(pending), PAGE):
        value = int.from_bytes(pending[offset:offset+8], "little")
        expect(pending[offset:offset+PAGE] == token(value), "partial page")
        if value:
            seq = value & 0xffffffff
            expect(1 <= value >> 32 <= number and seq % 64 == offset//PAGE, "invalid stress page")
            greatest = max(greatest, value)
    expect(greatest >> 32 == number, "last acknowledged stress page missing")
    return hashlib.sha256(data).hexdigest()


def write_epoch(n):
    with (VIEW / "b").open("r+b", buffering=0) as f:
        at = ((n-1) % 16)*BLOCK
        expect(os.pwrite(f.fileno(), page(n), at) == PAGE, "short boundary write")
        os.fsync(f.fileno())
    with (VIEW / "new").open("xb", buffering=0) as f:
        expect(f.write(token(n)) == PAGE, "short token write")
        os.fsync(f.fileno())
    os.replace(VIEW / "new", VIEW / "epoch")
    d = os.open(VIEW, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(d)
    finally:
        os.close(d)
    with (VIEW / "pending").open("r+b", buffering=0) as f:
        expect(os.pwrite(f.fileno(), token(n << 32), 0) == PAGE, "short stress write")
        os.fsync(f.fileno())
        digest = validate(VIEW, n)
        event("acknowledged", epoch=n, sha256=digest)
        end = time.monotonic() + 15
        seq = 1
        while time.monotonic() < end:
            buf = token((n << 32) + seq)
            expect(os.pwrite(f.fileno(), buf, (seq % 64)*PAGE) == PAGE, "short write")
            seq += 1
    raise RuntimeError("host did not interrupt the guest")


def occupy(remaining):
    # Only ever fills our bounded 512 MiB throwaway virtual disk.
    allocation = free() - remaining
    expect(0 < allocation < 512*MIB, "invalid fill amount")
    with open("/work/filler", "xb") as f:
        # ext4 may need space for one more extent descriptor. Fill the final
        # MiB incrementally so allocation metadata can consume the remainder.
        reserve = MIB if remaining == 0 else 0
        os.posix_fallocate(f.fileno(), 0, allocation-reserve)
        if not remaining:
            for offset in range(allocation-reserve, allocation+MIB, PAGE):
                try:
                    os.posix_fallocate(f.fileno(), offset, PAGE)
                except OSError as exc:
                    if exc.errno == errno.ENOSPC:
                        break
                    raise
        os.fsync(f.fileno())


def disk_limits():
    pressure, original = Path("/work/pressure"), Path("/work/input")
    original.mkdir()
    rng = random.Random(772)
    with (original / "data").open("xb") as f:
        for _ in range(256):
            f.write(rng.randbytes(BLOCK//4)*4)
    cli("init", pressure)
    occupy(24*MIB)
    try:
        cmd = [BINARY, "import", pressure, original, "--config", POLICY]
        p = subprocess.run(cmd, capture_output=True, timeout=90, check=False)
        expect(p.returncode != 0 and b"no space left" in p.stderr.lower(), p.stderr)
        state = status(pressure)
        expect(state["import_incomplete"] and 0 < state["payload_bytes"] < 32*MIB, state)
    finally:
        Path("/work/filler").unlink()
    cli("import", pressure, original, "--config", POLICY, "--resume")
    cli("verify", pressure, original)
    cli("check", pressure)
    event("import_resume", interrupted_bytes=state["payload_bytes"], verified=32*MIB)
    target = free()//MIB + 9
    result = json.loads(cli("reclaim", pressure, "--config", POLICY, "--free-mib", str(target), "--json"))
    expect(result["target_reached"] and result["free_before_bytes"] < target*MIB
           <= result["free_after_bytes"] and free() >= target*MIB, result)
    cli("check", pressure)
    cli("verify", pressure, original)
    event("free_target", target=target*MIB, before=result["free_before_bytes"],
          after=result["free_after_bytes"], committed=result["committed_objects"])
    # A failed single-page write must leave the previously committed data intact.
    with mounted(pressure, VIEW, "--config", POLICY, "--no-scan"):
        path = VIEW / "data"
        initial = path.stat()
        with path.open("r+b", buffering=0) as f:
            before = os.pread(f.fileno(), PAGE, 0)
            try:
                occupy(0)
                left = free()
                expect(left == 0, "space still available")
                try:
                    os.pwrite(f.fileno(), page(77123), 0)
                except OSError as e:
                    expect(e.errno == errno.ENOSPC, e)
                else:
                    raise RuntimeError("full-disk write unexpectedly succeeded")
            finally:
                Path("/work/filler").unlink()
            expect(os.pread(f.fileno(), PAGE, 0) == before, "failed write persisted")
            expect(os.pwrite(f.fileno(), page(77123), 0) == PAGE, "retry failed")
            os.fsync(f.fileno())
            expect(os.pread(f.fileno(), PAGE, 0) == page(77123), "incorrect retry")
            expect(os.pwrite(f.fileno(), before, 0) == PAGE, "restore failed")
            os.fsync(f.fileno())
        # The successful retry and restoration changed mtime. Check all bytes
        # first, then restore the timestamp required by the migration verifier.
        expect(path.read_bytes() == (original / "data").read_bytes(), "post-retry data")
        os.utime(path, ns=(initial.st_atime_ns, initial.st_mtime_ns))
    cli("check", pressure)
    cli("verify", pressure, original)
    event("disk_full", available=left, error="ENOSPC", retry_verified=True)


def main():
    phase = guest_only()
    if phase == 1:
        provision()
    previous = phase-1 if phase > 0 else -phase
    checked = json.loads(cli("check", STORE, "--json"))
    cli("verify", "/work/reference", SOURCE)
    with mounted(STORE, VIEW, "--config", POLICY, "--no-scan"):
        digest = validate(VIEW, previous)
        event("reboot_verified", epoch=previous, sha256=digest, checked=checked["objects_checked"])
        if phase > 0:
            write_epoch(phase)
    cli("check", STORE)
    cli("export", STORE, "/work/export")
    subprocess.run([sys.executable, "-I", "-S", "/tools/recover.py", STORE, "/work/rescue"],
                   check=True, timeout=90)
    for path in ("/work/export", "/work/rescue"):
        expect(validate(Path(path), previous) == digest, "restore failed")
    event("recovered", epoch=previous, sha256=digest)
    disk_limits()


if __name__ == "__main__":
    main()
