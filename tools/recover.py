#!/usr/bin/env python3
"""Offline ColdFS extractor. Needs Python 3.10+, SQLite 3.37+ and libzstd.so.1.

No Go binary, FUSE, third-party Python module or network access is required.
Only run this on a trusted, unmounted store. Never reuse a destination.
"""
import argparse
import contextlib
import ctypes as ct
import fcntl
import hashlib
import os
from pathlib import Path
import sqlite3
import stat
import struct
import sys
import tempfile


def require(condition, message):
    if not condition:
        raise ValueError(message)


def unpack(frame, length):
    require(0 < length <= 1 << 20, "invalid output size")
    buffer = ct.create_string_buffer(length)
    n = decompress(buffer, length, frame, len(frame))
    require(n == length, "Zstandard frame invalid or wrong length")
    return buffer.raw


def apply(path, mode, atime, mtime):
    if not stat.S_ISLNK(mode):
        os.chmod(path, mode & 0o1777, follow_symlinks=False)
    os.utime(path, ns=(atime, mtime), follow_symlinks=False)


def extract_v1(src, dest):
    """The prototype used a checksum-protected trailing index and 1 MiB frames."""
    unit = 1 << 20
    step = struct.Struct("<Q")
    header = struct.Struct("<4sQ32s")

    def fail(exc):
        raise exc

    data = src / "data"
    require(stat.S_ISDIR(data.lstat().st_mode), "bad v1 data root")
    for here, dirs, files, fd in os.fwalk(data, onerror=fail, follow_symlinks=False):
        base = dest / Path(here).relative_to(data)
        for name in dirs:
            mode = os.stat(name, dir_fd=fd, follow_symlinks=False).st_mode
            require(stat.S_ISDIR(mode), f"unexpected symlink {name!r}")
            (base / name).mkdir(mode=0o700)
        for name in files:
            st = os.stat(name, dir_fd=fd, follow_symlinks=False)
            require(stat.S_ISREG(st.st_mode), f"unexpected file type {name!r}")
            with os.fdopen(os.open(name, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=fd), "rb") as f, \
                    (base / name).open("xb") as out:
                tag = os.getxattr(f.fileno(), "user.coldfs")
                if tag == b"raw1":
                    while block := f.read(unit):
                        out.write(block)
                else:
                    magic, size, digest = header.unpack(tag)
                    require(magic == b"ZST1" and size > 0, "unknown v1 format")
                    count = (size + unit - 1) // unit
                    start = st.st_size - (count + 1) * step.size
                    require(start > 0, "bad v1 index length")
                    f.seek(start)
                    check = hashlib.sha256()
                    while block := f.read(unit):
                        check.update(block)
                    require(check.digest() == digest, "v1 index checksum mismatch")
                    f.seek(start)
                    offset, = step.unpack(f.read(8))
                    require(offset == 0, "invalid initial offset")
                    for i in range(count):
                        end, = step.unpack(f.read(8))
                        require(offset < end <= min(start, offset + 2 * unit), "bad v1 offsets")
                        buf = os.pread(f.fileno(), end - offset, offset)
                        out.write(unpack(buf, min(unit, size - i * unit)))
                        offset = end
                    require(offset == start, "bad final offset")
                out.flush()
                os.fsync(out.fileno())
            apply(base / name, st.st_mode, st.st_atime_ns, st.st_mtime_ns)


def extract_database(src, dest):
    unit = 128 << 10
    database = src / "coldfs.db"
    for suffix in ("", "-shm", "-wal", "-journal"):
        path = Path(str(database) + suffix)
        if os.path.lexists(path):
            info = path.lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1, "unsafe database file")
    with contextlib.closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True)) as db:
        if hasattr(db, "setlimit"):
            db.setlimit(sqlite3.SQLITE_LIMIT_LENGTH, 1 << 20)
            db.setlimit(sqlite3.SQLITE_LIMIT_ATTACHED, 0)
        db.execute("PRAGMA trusted_schema=OFF")
        db.execute("PRAGMA cell_size_check=ON")
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        require(db.execute("PRAGMA application_id").fetchone() == (0x43465332,), "wrong database")
        version, = db.execute("PRAGMA user_version").fetchone()
        require(version in (2, 3), "unknown format")
        has_origin = any(row[1] == "first_block" for row in db.execute("PRAGMA table_info(nodes)"))
        require(has_origin == (version == 3), "layout and format disagree")
        require(not db.execute("SELECT 1 FROM state WHERE name='import'").fetchone(),
                "incomplete import; resume it before extracting")
        require(db.execute("PRAGMA integrity_check(1)").fetchone() == ("ok",), "invalid database")
        require(not db.execute("PRAGMA foreign_key_check").fetchone(), "broken foreign keys")
        require(db.execute("SELECT 1 FROM nodes WHERE ino=1 AND mode&61440=16384 AND links=1").fetchone(),
                "missing or invalid root")
        require(not db.execute("""SELECT 1 FROM nodes WHERE ino<=0 OR mode NOT BETWEEN 0 AND 65535
                OR (mode&3072)<>0 OR size NOT BETWEEN 0 AND 1152921504606846976 OR allocated>size
                OR subdirs>4294967293 OR links>4294967295 OR hits<0 OR generation<0 LIMIT 1""").fetchone(),
                "invalid inode metadata")
        require(not db.execute("""SELECT 1 FROM entries e JOIN nodes p ON p.ino=e.parent
                WHERE p.mode&61440<>16384 OR e.child=1 OR e.cookie<=0 LIMIT 1""").fetchone(),
                "invalid directory entry")
        require(not db.execute("""SELECT 1 FROM nodes n WHERE
                links<>(ino=1)+(SELECT count(*) FROM entries WHERE child=n.ino)
                OR subdirs<>(SELECT count(*) FROM entries e JOIN nodes c ON e.child=c.ino
                              WHERE e.parent=n.ino AND c.mode&61440=16384)
                OR (mode&61440=16384 AND links>1) LIMIT 1""").fetchone(), "invalid link count")
        require(not db.execute("""SELECT 1 FROM objects o WHERE id<=0 OR refs<=0 OR
                refs<>(SELECT count(*) FROM blocks WHERE object=o.id) LIMIT 1""").fetchone(),
                "invalid object reference count")
        require(not db.execute("""SELECT 1 FROM blocks b JOIN nodes n ON b.ino=n.ino
                WHERE n.mode&61440<>32768 LIMIT 1""").fetchone(), "block on a non-regular inode")
        require(not db.execute("""SELECT 1 FROM nodes n WHERE allocated<>coalesce(
                (SELECT sum(length(payload)) FROM blocks JOIN objects ON object=id
                    WHERE blocks.ino=n.ino),0) LIMIT 1""").fetchone(), "invalid allocation count")
        seen_dirs, links = set(), {}

        def visit(ino, path):
            row = db.execute("SELECT mode,size,atime,mtime,target,links FROM nodes WHERE ino=?",
                             (ino,)).fetchone()
            require(row is not None, "missing inode")
            mode, size, atime, mtime, target, refs = row
            require(0 <= size <= 1 << 60, "invalid file size")
            if refs > 1 and not stat.S_ISDIR(mode):
                if ino in links:
                    os.link(links[ino], path, follow_symlinks=False)
                    return
                links[ino] = path
            if stat.S_ISDIR(mode):
                require(ino not in seen_dirs, "cycle or directory hardlink")
                seen_dirs.add(ino)
                if ino != 1:
                    path.mkdir(mode=0o700)
                for name, child in db.execute("SELECT name,child FROM entries WHERE parent=?", (ino,)):
                    require(name not in (b"", b".", b"..") and b"/" not in name and b"\0" not in name,
                            "invalid path component")
                    visit(child, path / os.fsdecode(name))
            elif stat.S_ISLNK(mode):
                require(0 < size < 4096 and len(target) == size and b"\0" not in target,
                        "invalid symlink target")
                os.symlink(target, path)
            elif stat.S_ISREG(mode):
                first = 0
                if version == 3:
                    first, = db.execute("SELECT first_block FROM nodes WHERE ino=?", (ino,)).fetchone()
                    require(0 <= first < unit, "bad first block")
                query = """SELECT b.idx,o.digest,o.raw_size,o.codec,o.payload
                    FROM blocks b JOIN objects o ON b.object=o.id
                    WHERE b.ino=? ORDER BY b.idx"""
                with path.open("xb") as out:
                    for idx, digest, n, codec, payload in db.execute(query, (ino,)):
                        offset = first + (idx - 1) * unit if first and idx else idx * unit
                        width = first if first and not idx else unit
                        require(idx >= 0 and 0 < n <= width and offset + n <= size, "block bounds")
                        require(0 <= codec <= 19 and 0 < len(payload) <= unit, "bad object header")
                        raw = unpack(payload, n) if codec else payload
                        require(len(raw) == n and hashlib.sha256(raw).digest() == digest,
                                f"corrupt inode {ino}, block {idx}")
                        out.seek(offset)
                        out.write(raw)
                    out.truncate(size)
                    out.flush()
                    os.fsync(out.fileno())
            else:
                raise ValueError("unexpected type")
            # Linux attribute names, like directory entries, may contain
            # bytes that cannot be decoded as UTF-8.
            for name, value in db.execute("SELECT CAST(name AS BLOB),value FROM xattrs WHERE ino=?", (ino,)):
                require(name.startswith(b"user.") and 5 < len(name) <= 255 and b"\0" not in name
                        and len(value) <= 65536,
                        "invalid attribute")
                os.setxattr(path, name, value, follow_symlinks=False)
            apply(path, mode, atime, mtime)

        visit(1, dest)
        count, = db.execute("SELECT count(*) FROM nodes WHERE mode&61440=16384 AND links>0").fetchone()
        require(count == len(seen_dirs), "unreachable directories")


def recover(store, output):
    src = store.resolve(strict=True)
    dst = output.parent.resolve(strict=True) / output.name
    require(src != dst and src not in dst.parents and dst not in src.parents,
            "choose separate directories")
    require(not os.path.lexists(dst), "destination exists")
    require(src.stat().st_uid == os.geteuid() and src.stat().st_mode & 0o077 == 0,
            "storage directory must be private and owned by this user")
    require(os.geteuid() != 0, "run recovery as the unprivileged store owner")
    legacy = (src / "cold-v1").exists()
    fd = os.open(src / "cold-v1" if legacy else src, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        temp = Path(tempfile.mkdtemp(dir=dst.parent, prefix=".coldfs-recovery-"))
        try:
            (extract_v1 if legacy else extract_database)(src, temp)
            # renameat2(RENAME_NOREPLACE) is atomic even if a destination
            # appeared since the initial check.
            libc = ct.CDLL(None, use_errno=True)
            if libc.renameat2(-100, os.fsencode(temp), -100, os.fsencode(dst), 1):
                code = ct.get_errno()
                raise OSError(code, os.strerror(code))
        except BaseException:
            print(f"Unpublished partial recovery retained at {temp!r}", file=sys.stderr)
            raise
    finally:
        os.close(fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("store", type=Path)
    parser.add_argument("new_directory", type=Path)
    args = parser.parse_args()
    recover(args.store, args.new_directory)


decompress = ct.CDLL("libzstd.so.1").ZSTD_decompress
decompress.argtypes = (ct.c_void_p, ct.c_size_t, ct.c_void_p, ct.c_size_t)
decompress.restype = ct.c_size_t

if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, sqlite3.Error, struct.error) as exc:
        sys.exit(f"recovery failed: {exc}")
