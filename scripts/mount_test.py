#!/usr/bin/env python3
"""Linux integration tests. Real mounts using a disposable directory as the current user."""
import _ctypes
import contextlib
import errno
import fcntl
import json
import mmap
import os
from pathlib import Path
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time

BINARY = str(Path(sys.argv[1] if len(sys.argv) > 1 else "bin/coldfs").resolve())
BLOCK = 128 * 1024


def cli(*args):
    return subprocess.check_output([BINARY, *args], timeout=90)


def eventually(predicate, timeout=20):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if predicate():
            return
        time.sleep(0.1)
    raise AssertionError(f"timeout waiting for {predicate}")


def is_mounted(view):
    # stat(2) fails with ENOTCONN after the FUSE process is killed.
    path = os.fsencode(view)
    for old, new in [(b"\\", br"\134"), (b" ", br"\040"), (b"\n", br"\012"), (b"\t", br"\011")]:
        path = path.replace(old, new)
    return any(line.split()[4] == path for line in Path("/proc/self/mountinfo").read_bytes().splitlines())


@contextlib.contextmanager
def mounted(store, view, *flags, source=None):
    command = ["mount"] if source is None else ["manage", source]
    proc = subprocess.Popen([BINARY, *command, store, view, *flags])

    def ready():
        if proc.poll() is not None:
            raise RuntimeError(f"mount exited {proc.returncode}")
        return is_mounted(view) and status(store).get("live")

    try:
        eventually(ready, 90 if source else 20)
        yield proc
    finally:
        if is_mounted(view):
            try:
                cli("unmount", view)
            except subprocess.CalledProcessError:
                subprocess.run(["fusermount3", "-u", view], check=True, timeout=15)
                raise
        if proc.wait(timeout=20) not in (0, -signal.SIGKILL):
            raise AssertionError(proc.returncode)


def status(store):
    return json.loads(cli("status", store, "--json"))


def compressed_counts(store, names):
    """Count compressed mappings for each file in the root of an offline store."""
    counts = {}
    with contextlib.closing(sqlite3.connect(f"{store.as_uri()}/coldfs.db?mode=ro", uri=True)) as db:
        for name in names:
            count, = db.execute("""SELECT count(*) FROM entries e
                JOIN blocks b ON b.ino=e.child JOIN objects o ON b.object=o.id
                WHERE e.parent=1 AND e.name=? AND codec>0""", (os.fsencode(name),)).fetchone()
            if not count:
                raise AssertionError(f"expected compressed blocks in {name}")
            counts[name] = count
    return counts


def check_lock(path, method):
    with path.open("r+b") as fp:
        getattr(fcntl, method)(fp, fcntl.LOCK_EX)
        code = """
import fcntl,sys
with open(sys.argv[1], 'r+b') as f:
    try:
        getattr(fcntl, sys.argv[2])(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        sys.exit(0)
    sys.exit(1)
"""
        subprocess.run([sys.executable, "-c", code, path, method], check=True, timeout=20)


def exercise(view, original):
    print("Checking compressed executable and native Python extension", flush=True)
    env = dict(os.environ, PYTHONHOME=sys.base_prefix, PYTHONPATH=str(view))
    subprocess.run([view / "python", "-S", "-B", "-c",
                    "import _ctypes, sample, sys; "
                    "assert _ctypes.__file__.startswith(sys.argv[1]); "
                    "assert sample.answer() == 42", str(view)], env=env, check=True, timeout=30)

    f = view / "data"
    assert f.read_bytes() == original
    assert (view / "link").read_bytes() == original
    assert f.samefile(view / "hard")
    assert f.stat().st_nlink == 2
    assert f.stat().st_size == len(original)
    assert f.stat().st_blocks * 512 < f.stat().st_size
    print("Checking mmap, page boundaries, fsync, xattrs and locks", flush=True)
    with f.open("r+b", buffering=0) as fp:
        with mmap.mmap(fp.fileno(), 0) as m:
            m[BLOCK - 2:BLOCK + 2] = b"edge"
            m.flush()
        os.fsync(fp.fileno())
    expect = bytearray(original)
    expect[BLOCK - 2:BLOCK + 2] = b"edge"
    assert (view / "hard").read_bytes() == expect
    with f.open("r+b", buffering=0) as fp:
        fp.truncate(BLOCK + 1)
        fp.truncate(2 * BLOCK)
        expect = expect[:BLOCK + 1] + bytes(BLOCK - 1)
        assert fp.read() == expect
    os.setxattr(f, "user.flag", b"ok")
    assert "user.flag" in os.listxattr(f)
    assert os.getxattr(f, "user.flag") == b"ok"
    os.removexattr(f, "user.flag")
    os.chmod(f, 0o400)
    assert f.stat().st_mode & 0o777 == 0o400
    os.chmod(f, 0o600)
    assert f.stat().st_mode & 0o777 == 0o600
    for method in ("flock", "lockf"):
        check_lock(f, method)
    with f.open("rb", buffering=0) as fp:
        (view / "hard").unlink()
        (view / "next").write_bytes(b"replacement")
        os.replace(view / "next", f)
        assert fp.read() == expect
        assert os.fstat(fp.fileno()).st_nlink == 0
        assert f.read_bytes() == b"replacement"
    f.rename(view / "renamed")
    os.link(view / "renamed", f)
    assert (view / "link").read_bytes() == b"replacement"

    print("Checking parallel append, directory pagination and sparse ranges", flush=True)
    append = view / "append"
    procs = [subprocess.Popen([sys.executable, "-c",
              "import sys; f=open(sys.argv[1], 'ab', buffering=0); "
              "[f.write(bytes([int(sys.argv[2])])*256) for _ in range(25)]",
              append, str(i)]) for i in range(4)]
    for proc in procs:
        assert proc.wait(timeout=40) == 0
    data = append.read_bytes()
    assert len(data) == 256 * 4 * 25
    for i in range(4):
        assert data.count(i) == 256 * 25
    sub = view / "sub"
    sub.mkdir()
    for i in range(270):
        (sub / str(i)).touch()
    assert set(os.listdir(sub)) == {str(i) for i in range(270)}
    with (view / "sparse").open("w+b") as fp:
        fp.seek(2**32)
        fp.write(b"x")
        fp.flush()
        assert os.lseek(fp.fileno(), 0, os.SEEK_HOLE) == 0
        assert os.lseek(fp.fileno(), 0, os.SEEK_DATA) == 2**32
    dirfd = os.open(view, os.O_DIRECTORY)
    try:
        os.fsync(dirfd)
    finally:
        os.close(dirfd)


def run(base):
    source = base / "source"
    view = base / "view"
    store = base / "store"
    source.mkdir()
    view.mkdir()
    shutil.copy(sys.executable, source / "python")
    extension = Path(_ctypes.__file__)
    shutil.copy(extension, source / extension.name)
    (source / "sample.py").write_text("def answer(): return 42\n" + "# repeated\n" * 4096)
    original = b"abcde" * 160000
    (source / "data").write_bytes(original)
    (source / "link").symlink_to("data")
    os.link(source / "data", source / "hard")
    cli("plan", source, "--estimate", "--days", "0")
    cli("init", store)
    cli("import", store, source)
    cli("verify", store, source)
    # Resource pressure on a shared CI runner should not suspend this test.
    policy = base / "policy.json"
    policy.write_text(json.dumps({"pause_under_load": False}))
    opts = ["--days", "0", "--min-kib", "0", "--config", policy]
    print("Checking background maintenance", flush=True)
    with mounted(store, view, *opts, "--interval", "1") as proc:
        eventually(lambda: status(store)["live"]["last_report"]["compressed"] > 0, 60)
        proc.terminate()
        assert proc.wait(timeout=15) == 0
    compressed_counts(store, ["python", extension.name, "data", "sample.py"])
    with mounted(store, view, "--no-scan"):
        exercise(view, original)

    print("Checking read-only remount", flush=True)
    with mounted(store, view, "--read-only", "--noexec"):
        try:
            subprocess.run([view / "python", "-V"], check=True)
        except PermissionError:
            pass
        else:
            raise AssertionError("--noexec not enforced")
        assert (view / "renamed").read_bytes() == b"replacement"
        try:
            (view / "renamed").write_bytes(b"wrong")
        except OSError as err:
            assert err.errno == errno.EROFS
        else:
            raise AssertionError("read-only mount accepted write")
    print("Checking daemon SIGKILL, WAL recovery and unlinked inode cleanup", flush=True)
    with mounted(store, view, "--no-scan") as proc:
        with (view / "persist").open("wb") as f:
            f.write(b"committed")
            f.flush()
            os.fsync(f.fileno())
        f = (view / "orphan").open("wb", buffering=0)
        f.write(b"trash")
        (view / "orphan").unlink()
        proc.kill()
        proc.wait(timeout=10)
        try:
            f.close()
        except OSError as err:
            if err.errno != errno.ENOTCONN:
                raise
    with mounted(store, view, "--no-scan"):
        assert (view / "persist").read_bytes() == b"committed"
        assert status(store)["unlinked_inodes"] == 0
    print(cli("check", store).decode(), flush=True)
    cli("export", store, base / "export")
    assert (base / "export/renamed").read_bytes() == b"replacement"
    assert (base / "export/sparse").stat().st_size == 2**32 + 1
    assert (source / "data").read_bytes() == original
    print("PASS: Linux FUSE integration", flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("assertions must be enabled")
    cli("doctor")
    # Never recursively clean a directory if a failed test left a mount on it.
    base = Path(tempfile.mkdtemp(prefix="coldfs-integration-"))
    try:
        run(base)
    finally:
        if not is_mounted(base / "view"):
            shutil.rmtree(base)
