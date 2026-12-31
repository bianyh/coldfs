#!/usr/bin/env python3
"""Run isolated storage faults on a disposable Ubuntu x86-64 User-Mode Linux.

Supply a trusted UML kernel and its matching fuse.ko. Never run as root.
Creates only its own private directory, image file, and UML session. Requires
e2fsprogs, cpio, busybox-static, fuse3, Python 3.12 and libzstd1 on the host.
No host device, guest networking or shared host directory is used.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import random
import resource
import selectors
import shutil
import signal
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
MIB = 1024 * 1024
INIT = """#!/bin/sh
set -eu
[ "$$" -eq 1 ] || exit 1
export PATH=/bin:/sbin:/usr/bin
/bin/busybox --install -s /bin
mount -t proc proc /proc
grep -q 'coldfs_fault=' /proc/cmdline
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /dev/shm
mount -t devpts devpts /dev/pts
mount -t tmpfs tmpfs /dev/shm
insmod /fuse.ko
test -c /dev/fuse
chmod 666 /dev/fuse
chmod 4755 /bin/fusermount3
chmod 1777 /tmp
chown test:test /home/test
mount -t ext4 /dev/ubda /work
chown test:test /work
chmod 700 /work
cd /work
if su -s /bin/sh -c 'cd /work && HOME=/home/test TMPDIR=/work python3 -B /scripts/fault_guest.py /bin/coldfs' test; then
    result=ok
else
    result=failed
fi
cd /
sync
umount /work
echo "CLEAN_SHUTDOWN=$result"
poweroff -f
"""


def digest(path):
    with open(path, "rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def install(source, dest, mode=0o755):
    dest.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    with dest.open("xb") as f, open(source, "rb") as src:
        shutil.copyfileobj(src, f)
    dest.chmod(mode)


def prepare(root, opt):
    """Build a fresh initramfs solely from trusted project and system files."""
    base = root / "initfs"
    for directory in ("bin", "dev", "etc", "sys", "proc", "run", "work", "tmp",
                      "home/test", "usr/bin", "usr/lib", "sbin", "lib64"):
        (base / directory).mkdir(mode=0o755, parents=True)
    install("/bin/busybox", base / "bin/busybox")
    install("/usr/bin/fusermount3", base / "bin/fusermount3")
    install("/lib64/ld-linux-x86-64.so.2", base / "lib64/ld-linux-x86-64.so.2")
    install("/usr/bin/python3.12", base / "usr/bin/python3")
    (base / "bin/sh").symlink_to("/bin/busybox")
    (base / "usr/bin/true").symlink_to("/bin/true")
    (base / "etc/mtab").symlink_to("/proc/self/mounts")
    (base / "etc/passwd").write_text("root:x:0:0:root:/root:/bin/sh\ntest:x:1000:1000:test:/home/test:/bin/sh\n")
    (base / "etc/group").write_text("root:x:0:\ntest:x:1000:test\n")
    (base / "init").write_text(INIT)
    (base / "init").chmod(0o755)
    install(opt.binary, base / "bin/coldfs")
    install(opt.fuse_module, base / "fuse.ko")
    for name in ("fault_guest.py", "mount_test.py", "soak.py"):
        install(HERE / name, base / "scripts" / name)
    install(HERE.parent / "tools/recover.py", base / "tools/recover.py")
    std = Path("/usr/lib/python3.12")
    shutil.copytree(std, base / "usr/lib" / std.name, symlinks=True,
                    ignore=shutil.ignore_patterns("__pycache__"))
    libraries = {Path("/lib/x86_64-linux-gnu/libzstd.so.1")}
    # ldd is only for the host distribution's trusted system files.
    for target in ("/usr/bin/python3.12", "/usr/bin/fusermount3", *std.glob("lib-dynload/*.so")):
        for line in subprocess.check_output(["ldd", target], text=True).splitlines():
            fields = line.split()
            if len(fields) > 2 and fields[1] == "=>" and fields[2].startswith("/"):
                libraries.add(Path(fields[2]))
    for path in sorted(libraries):
        install(path, base / path.relative_to("/"))
    initrd = root / "init.cpio"
    members = [os.fsencode(str(p.relative_to(base))) for p in sorted(base.rglob("*"))]
    with initrd.open("xb") as file:
        subprocess.run(["cpio", "--quiet", "--null", "-o", "--format=newc", "--owner=0:0"],
                       input=b"\0".join(members)+b"\0", cwd=base, stdout=file, check=True)
    # The only image ever formatted is an exclusively created regular file
    # under this process's private temporary directory.
    image = root / "volume.ext4"
    with image.open("xb") as file:
        file.truncate(512 * MIB)
    subprocess.run(["/usr/sbin/mkfs.ext4", "-q", image], check=True)


def boot(root, opt, phase, delay):
    # No shell, no inherited credentials, and a new process group for each boot.
    log = root / f"boot-{phase}.log"
    args = [opt.kernel, "mem=768M", f"umid=boot-{phase}", f"uml_dir={root}",
            f"initrd={root}/init.cpio", f"ubda={root}/volume.ext4", "root=/dev/ram0",
            "rw", "console=tty0", "con0=fd:0,fd:1", "con=null", "ssl=null",
            "panic=1", "quiet", f"coldfs_fault={phase}"]
    env = dict(PATH="/usr/bin:/bin", LC_ALL="C", TMPDIR=str(root), HOME=str(root))
    clean = False
    crashed = False
    deadline = time.monotonic() + 180
    with log.open("xb") as out, selectors.DefaultSelector() as selector:
        proc = subprocess.Popen(args, start_new_session=True, cwd=root, env=env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT)
        try:
            selector.register(proc.stdout, selectors.EVENT_READ)
            pending = b""
            while True:
                if not selector.select(max(0, deadline - time.monotonic())):
                    raise TimeoutError(phase)
                chunk = os.read(proc.stdout.fileno(), 16384)
                if not chunk:
                    break
                out.write(chunk)
                out.flush()
                pending += chunk
                lines = pending.split(b"\n")
                pending = lines.pop()
                for line in lines:
                    line = line.strip()
                    if line == b"CLEAN_SHUTDOWN=ok":
                        clean = True
                    if not line.startswith(b'{"'):
                        continue
                    record = json.loads(line)
                    if record["event"] == "acknowledged":
                        if delay is None or record["epoch"] != phase:
                            raise RuntimeError("unexpected crash point")
                        time.sleep(delay / 1000)
                        if proc.poll() is not None:
                            raise RuntimeError("guest exited before fault")
                        os.killpg(proc.pid, signal.SIGKILL)
                        crashed = True
                        record["delay_ms"] = delay
                    print(json.dumps(record, sort_keys=True), flush=True)
                if crashed:
                    break
            rc = proc.wait(timeout=20)
            if (delay is None and (rc != 0 or not clean)) or (delay is not None and
                    (not crashed or rc != -signal.SIGKILL)):
                raise RuntimeError(f"guest {phase} returned {rc}, see {log}")
        finally:
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait(timeout=20)
            proc.stdout.close()


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("binary", type=Path)
    ap.add_argument("kernel", type=Path)
    ap.add_argument("fuse_module", type=Path)
    ap.add_argument("--crashes", type=int, default=5)
    opt = ap.parse_args()
    if os.getuid() == 0 or sys.platform != "linux" or not 1 <= opt.crashes <= 10000:
        ap.error("requires a non-root Linux user and 1 to 10000 crashes")
    opt.kernel = opt.kernel.resolve(strict=True)
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    root = Path(tempfile.mkdtemp(prefix="coldfs-fault-")).resolve()
    if any(c in str(root) for c in " ,:;\r\n\t"):
        ap.error("use a TMPDIR path without spaces, commas, colons or semicolons")
    os.umask(0o022)  # All guest files are inside the mode 0700 directory.
    rng = random.Random(9327)
    start = time.monotonic()
    try:
        prepare(root, opt)
        cfg = dict(event="configuration", crashes=opt.crashes, disk_mib=512,
                   binary_sha256=digest(opt.binary), kernel_sha256=digest(opt.kernel),
                   guest_sha256=digest(HERE / "fault_guest.py"), driver_sha256=digest(__file__))
        print(json.dumps(cfg, sort_keys=True), flush=True)
        for i in range(1, opt.crashes+1):
            boot(root, opt, i, 0 if i % 5 == 1 else rng.randrange(1, 241))
        boot(root, opt, -opt.crashes, None)
        print(json.dumps(dict(event="pass", crashes=opt.crashes, boots=opt.crashes+1,
                              elapsed=round(time.monotonic()-start, 3)), sort_keys=True))
    except BaseException:
        print(f"Test image and logs retained at {root}", file=sys.stderr)
        raise
    else:
        shutil.rmtree(root)


if __name__ == "__main__":
    main()
