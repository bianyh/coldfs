# ColdFS

ColdFS manages one private local store per mount. It identifies idle data, compresses independently readable Zstandard frames, shares byte-identical blocks across files and exposes a Linux FUSE or Windows WinFsp view. Writes replace only the affected blocks. A single SQLite WAL transaction commits data, references and metadata together.

**Use independent backups.** This is pre-release software for a trusted single user. Linux and Windows have native mount tests. macOS has native offline tests and experimental macFUSE support. See [platform instructions](platforms.md). It has no independent audit or long-term production qualification.

## Run

Build with Go 1.26.12, a C compiler and Make on Linux. Linux 6.1+ is recommended. Mounts need a functioning `/dev/fuse` and `fusermount3`. Run as the unprivileged account that owns the data.

```sh
make build
bin/coldfs doctor
bin/coldfs plan SOURCE --estimate
bin/coldfs init NEW_STORE
bin/coldfs import NEW_STORE SOURCE --compress
bin/coldfs verify NEW_STORE SOURCE
bin/coldfs check NEW_STORE
bin/coldfs mount NEW_STORE EMPTY_VIEW
```

Replace the uppercase operands with three disjoint local directories. Stop writers to SOURCE during migration. Keep NEW_STORE private and do not edit its database or sidecars. The import leaves SOURCE intact. Use the foreground mount as your new application path. It has no ongoing synchronization with SOURCE. In another terminal, use `bin/coldfs status NEW_STORE --watch 5` or `bin/coldfs unmount EMPTY_VIEW`. Other administrative commands require an unmounted store.

The default policy scans on mount and then every six hours after completion. It tries level hints 1, 6 and 12 after 7, 30 and 90 days of inactivity. Under disk pressure those ages shorten. Reads decode on demand. Repeated opens can promote blocks during a later scan. Pass a custom [JSON policy](../examples/policy.json) with `--config`. A single-tier override such as `--days 0` is useful for testing.

## Operate and recover

- `plan SOURCE` checks compatibility. Add `--estimate` to read contents and estimate payloads before metadata, WAL and filesystem overhead.
- Compare `plan SOURCE --estimate` with `plan SOURCE --estimate --align-shifts` when multiple revisions differ by a short header. The experimental `init NEW_STORE --align-shifts` creates a [v3 store](format.md#optional-shift-alignment) for that import. Older binaries cannot open it. Keep a compatible recovery script with your backups. The default stays at v2.
- `scan STORE --dry-run` reports candidate blocks without changing representations. Run `scan STORE` to apply the policy.
- `reclaim STORE --save-mib 512 --dry-run` trial-encodes and verifies the oldest eligible shared blocks. Remove `--dry-run` to apply, or use `--free-mib 20480` to target measured free space. Unmet goals return a nonzero exit and report the shortfall. See [reclaim](reclaim.md).
- `status STORE --json` returns machine-readable metrics. `--html` prints an entirely local dashboard.
- `backup STORE NEW_STORE` produces a compact checked database copy. Keep a separate copy on another device.
- `export STORE NEW_DIRECTORY` creates a conventional file tree. `restore STORE --all` expands blocks inside the store.
- If the daemon dies, close affected processes and unmount the disconnected endpoint. Run `check STORE` before remounting. A stale view is never a substitute for the store.
- On Linux, without a working Go binary, `python3 tools/recover.py STORE NEW_DIRECTORY` extracts either store format using Python 3.10+, SQLite 3.37+ and libzstd. The v1 format also requires its original extended attributes.

Linux supports files, directories, links, sparse ranges, local locks, user xattrs and executable mappings. The daemon does not provide multi-user isolation, set-ID, ACLs, special files or transparent handling for every POSIX extension. Use local storage with reliable locking. Do not use ColdFS for a boot or system volume, databases, VM disks, network filesystems or the only copy of valuable data.

Run `make test`, `make race`, `make integration` and `make stress` for the offline, race, real mount and concurrent workload suites. See [the format notes](format.md) and [security boundaries](../SECURITY.md).
