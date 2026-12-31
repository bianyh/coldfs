# Storage format and consistency

## Layout

A store is a private local directory. Its durable format identifier is SQLite application_id `0x43465332` and user_version `2` (default) or `3` (explicit opt-in). The [schema](../internal/store/schema.sql) defines the base relations. The [initializer](../internal/store/db.go) adds the v3 column inside the creation transaction. Consumers must match both identifiers and the layout. Use the CLI for normal operation.

| Object | Role |
|---|---|
| `coldfs.db` | SQLite main database with auto-vacuum enabled |
| `coldfs.db-wal`, `coldfs.db-shm` | SQLite journal and shared memory when present |
| `runtime.sock` | Linux local metrics socket. macOS uses a private temporary directory and Windows uses a named pipe |

A live WAL may contain committed work missing from the main database. Do not copy the main file alone or delete any journal. Use the offline `backup` command to obtain a standalone snapshot. A writable instance holds an exclusive platform-specific lock. A read-only status connection can still read a WAL snapshot.

## Namespace

- The root has inode 1. Additional inode numbers are monotonically allocated. A node contains type, permissions, timestamps, logical size, link count and usage data. Names in `entries` are BLOBs, so non-UTF-8 Unix names round-trip. Their monotonic row IDs serve as pagination cookies.
- Directories have a unique parent. Rename checks ancestry and updates both parents and link counts atomically. The kernel resolves symbolic links. Hard links reference the same node. File data is never addressed by an external path from the database.
- Once the last name is removed, the inode survives until all descriptor and kernel lookup references are dropped. After abnormal termination, linkless inodes are collected on the next writable mount. An offline check reports them separately.
- Metadata used for temperature decisions is approximate. Access records accumulate briefly in memory. Access accounting can be lost on an abrupt exit. It is independent of acknowledged user data transactions.

## Bytes and deduplication

Offsets map to 131072-byte logical blocks. `blocks(ino,idx)` identifies an object. Missing blocks represent zeros. Trailing zero bytes are omitted and an all-zero block has no stored object. Size belongs to the inode. Each object stores the SHA-256 and length of its uncompressed nonzero prefix, plus either raw data (codec 0) or one Zstandard frame (positive codec). Encoders map requested levels to the speed presets supported by the pinned Go codec. The requested hint is recorded in the database.

Only full equal prefixes share an object. A digest hit is decoded, verified and compared byte for byte before another reference is allowed. Deduplication is scoped to one store, aligned to fixed block boundaries. An insertion that shifts many offsets may reduce sharing. Trigger-maintained reference counts keep objects alive until the last mapping is removed. Optional derived counters in newer v2 stores support efficient status queries. Checks recompute those values.

A write that covers part of a block verifies and merges the old bytes. Writes spanning multiple blocks commit all affected mappings, references, file length and timestamps in a single transaction **per kernel request**. A large application write may be split by Linux. Expanding a sparse file does not allocate zeros. Shrinking it removes blocks past EOF and trims any surviving tail.

The read cache holds verified bytes from both raw and compressed representations. Its key is the immutable, non-recycled object ID in a committed WAL snapshot. A hit only needs the mapping index and inode metadata. Writes never change an existing object's logical bytes. Integrity checks, migration comparisons, offline export and partial writes bypass the read cache. As with the kernel page cache, a warm read alone cannot prove that the backing storage is healthy.

### Optional shift alignment

Use `plan SOURCE --estimate --align-shifts` to simulate the policy and `init NEW_STORE --align-shifts` to select it. The v3 column `nodes.first_block` is zero for ordinary files, directories and links. For an aligned regular file a value `f` from 1 to 131071 gives the capacity of block zero. Block `i ≥ 1` then starts at `f + (i − 1) × 131072`. File size is independent of that capacity. Truncate, extend, rewrite, link and rename preserve the layout, even for files temporarily shorter than `f`. New files created through a mount use the ordinary layout. There is no online rechunking.

An optional [ordering pass](../internal/store/ordering.go) first tries to visit revisions with shorter headers before longer ones. It reads up to four pairs of 8208-byte windows at opposite ends of blocks per eligible file in each batch of at most 256 names. At least two distinct unambiguous matches must agree to rank a sibling ahead of its reference. This heuristic considers displacements up to 4096 bytes in either direction. It adds opens and reads, which can be expensive on slow storage.

The [import sampler](../internal/store/layout.go) inspects at most the first MiB of a file of at least three blocks. A short signature suggests an offset relative to earlier files. Two distinct verified full-block hashes must agree on a shift. The importer still checks all proposed shared objects byte for byte. It limits comparisons to 48 probes per file and clears the sample index before exceeding 32768 entries. Different enumeration orders, resume points, very repetitive prefixes, or edits far into a file may lower savings. These hints affect space use only.

v2 stores never migrate on open. v2-only programs must reject v3. Back up the corresponding [recovery script](../tools/recover.py) with the data. Changing formats requires export, import into a new store and verification against the exported tree.

## Policy conversions

An online scan captures an upper object ID so new allocations cannot extend a pass forever. A bounded batch selects objects and evaluates their owners, recent use, open handles, names, size and the space policy. Compression and verification run outside the commit lock. The final transaction re-evaluates eligibility and checks identity and codec before replacing the representation. If a file is modified or opened in the meantime the job may be skipped. Successfully decoded bytes must match the original SHA-256. Incompressible objects remember the attempted level and gain threshold.

A promotion or manual restore expands the existing object. Other inodes sharing it see exactly the same bytes. A scan, import or restore can complete some transactions and be interrupted. Earlier committed transactions remain valid. A pending import has an explicit marker and source stamps. Mount and normal export reject it until the import finishes.

## Durability limits

SQLite serializes writes and uses WAL with synchronous FULL. FUSE acknowledges a completed write after commit. The kernel may retain dirty mapped pages until flush. Applications still need to check flush, msync, fsync and close results. Filesystem and storage hardware must correctly implement ordering, shared memory, advisory locking and durable sync.

Integrity checks cover SQLite structural consistency, selected namespace invariants, references, allocation counts, lengths and stored object digests. Digests authenticate neither names nor block order against deliberate edits. Silent loss of an entire mapping may look like a hole if other metadata also changes. Keep independent backups and compare against the source when migrating. A failing conversion does not turn ColdFS into a repair tool.

## Legacy v1

The read-only [rescue script](../tools/recover.py) recognizes a v1 directory with `cold-v1` and `data/`. V1 raw files carry the `user.coldfs=raw1` attribute. Compressed files store a little-endian `<4sQ32s` attribute containing `ZST1`, logical size and the SHA-256 of a trailing uint64 offset index. V1 frames represent up to 1 MiB each. Without the original attribute, recovery refuses to guess. Always extract to a new directory before importing into v2.
