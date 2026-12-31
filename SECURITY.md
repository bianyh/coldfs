# Security boundaries

ColdFS is designed for one trusted, unprivileged Linux user and a **private, local, trusted** storage directory. Use a dedicated directory with mode 0700. Never serve stores or import trees supplied by an adversary. Protect the owner account, the store, its parents and backups from other writers.

- Only explicitly selected storage is managed. The daemon never enumerates the rest of the host. Common critical directories and nested mounts are rejected. Do not select system, boot or service directories.
- Mounts use kernel permission checks, nodev and nosuid. There is no allow_other mode. Direct execution is available unless disabled with `--noexec`. The kernel resolves symbolic links as usual, including absolute links outside the view. ColdFS is not a sandbox for programs.
- Offline operations never interpret a stored symlink as a path to follow. Source traversal rejects special files, foreign-owned entries, unsupported attributes and set-ID entries. A quiescent source is required. Do not permit directory replacement or mount changes during migration.
- SHA-256 verification detects data damage. It does not authenticate a store against a malicious writer. Compression, deduplication and SQLite provide no encryption or secure erasure. Protect sensitive data at the storage layer.
- The advisory store lock coordinates cooperating processes. Editing live database files directly or removing journals may cause permanent loss. Back up on another device and verify recovery.
- No external telemetry is sent. The runtime socket resides inside the private store, accepts no commands and returns local status counters. Logs, debug mode, CLI output and exported reports can reveal operational details.

To report a security problem, use the repository's private vulnerability reporting option if it is available, or contact the maintainer privately via GitHub. Avoid publishing live data, private paths, keys or exploit details in an issue. There is no guaranteed response time.
