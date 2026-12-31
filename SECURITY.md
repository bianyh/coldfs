# Security boundaries

ColdFS is designed for one trusted, unprivileged local user and a **private, local, trusted** storage directory. Use a dedicated directory with mode 0700 on POSIX hosts or the private DACL created by ColdFS on NTFS. Never serve stores or import trees supplied by an adversary. Protect the owner account, the store, its parents and backups from other writers.

- Only explicitly selected storage is managed. The daemon never enumerates the rest of the host. Common critical directories and nested mounts are rejected. Do not select system, boot or service directories.
- Linux mounts use kernel permission checks, nodev and nosuid. There is no allow_other mode. Direct execution is available unless disabled with `--noexec`. The kernel resolves symbolic links as usual, including absolute links outside the view. ColdFS is not a sandbox for programs.
- Windows uses an unused drive in the same session, an owner-specific WinFsp DACL and a local stop event. Windows rejects `--noexec`. NTFS imports refuse reparse points, EFS, system files and named streams. NTFS security descriptors and all DOS attributes do not round-trip. Only migrate ordinary data that can safely use new private permissions. See [platform limits](docs/platforms.md).
- macOS offline support has native tests. macFUSE mounting is experimental. Never lower host security settings to use ColdFS. Unsupported extended attributes, including quarantine metadata, must be retained in the source.
- Offline operations never interpret a stored symlink as a path to follow. Source traversal rejects special files, foreign-owned entries, unsupported attributes and set-ID entries. A quiescent source is required. Do not permit directory replacement or mount changes during migration.
- SHA-256 verification detects data damage. It does not authenticate a store against a malicious writer. Compression, deduplication and SQLite provide no encryption or secure erasure. Protect sensitive data at the storage layer.
- The advisory store lock coordinates cooperating processes. Editing live database files directly or removing journals may cause permanent loss. Back up on another device and verify recovery.
- No external telemetry is sent. Status endpoints are local and one-way. Linux uses the private store, macOS uses a private per-user directory under /private/tmp and Windows uses a restricted named pipe. Logs, debug mode, CLI output and exported reports can reveal operational details.

SQLite connections bound value and query sizes, enable cell consistency checks and turn off trusted schema mode. Official build commands exclude SQLite extension loading. These safeguards supplement the requirement for trusted input and a private local store.

To report a security problem, use the repository's private vulnerability reporting option if it is available, or contact the maintainer privately via GitHub. Avoid publishing live data, private paths, keys or exploit details in an issue. There is no guaranteed response time.
