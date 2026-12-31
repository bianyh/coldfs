package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
)

type AgeBand struct {
	Label string `json:"label"`
	Files int64  `json:"files"`
	Bytes int64  `json:"bytes"`
}

type Stats struct {
	Format  int        `json:"format_version"`
	Aligned int64      `json:"shift_aligned_files"`
	Age     [4]AgeBand `json:"age_bands"`

	Files            int64  `json:"files"`
	Directories      int64  `json:"directories"`
	Symlinks         int64  `json:"symlinks"`
	Logical          int64  `json:"logical_bytes"`
	Blocks           int64  `json:"block_references"`
	Objects          int64  `json:"unique_blocks"`
	Compressed       int64  `json:"compressed_blocks"`
	DedupSaved       int64  `json:"dedup_saved_bytes"`
	CompressionSaved int64  `json:"compression_saved_bytes"`
	Stored           int64  `json:"payload_bytes"`
	Allocated        int64  `json:"allocated_bytes"`
	Orphans          int64  `json:"unlinked_inodes"`
	Importing        bool   `json:"import_incomplete"`
	CacheHits        uint64 `json:"cache_hits"`
	CacheMisses      uint64 `json:"cache_misses"`
	CacheBytes       int64  `json:"cache_bytes"`
}

type totals struct{ objects, refs, compressed, logical, raw, stored int64 }

func readTotals(tx *sql.Tx, recompute bool) (totals, error) {
	var t totals
	var present bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='totals')").Scan(&present); err != nil {
		return t, err
	}
	q := "SELECT objects,refs,compressed,logical,raw,stored FROM totals WHERE singleton=1"
	if recompute || !present {
		q = `SELECT count(*),coalesce(sum(refs),0),count(*) FILTER(WHERE codec>0),
   coalesce(sum(refs*raw_size),0),coalesce(sum(raw_size),0),coalesce(sum(length(payload)),0) FROM objects`
	}
	err := tx.QueryRow(q).Scan(&t.objects, &t.refs, &t.compressed, &t.logical, &t.raw, &t.stored)
	return t, err
}

func (s *Store) Stats() (st Stats, err error) {
	for i, label := range []string{"< 7 days", "7–30 days", "30–90 days", "90+ days"} {
		st.Age[i].Label = label
	}
	now := time.Now()
	err = s.view(func(tx *sql.Tx) error {
		st.Format = s.format
		if s.format == shiftedVersion {
			if err := tx.QueryRow("SELECT count(*) FROM nodes WHERE first_block>0 AND links>0").Scan(&st.Aligned); err != nil {
				return err
			}
		}
		// Age bands stay fixed so reports from different policies are comparable.
		rows, e := tx.Query(`SELECT CASE WHEN links=0 THEN -1 WHEN mode&61440=16384 THEN -2 WHEN mode&61440=40960 THEN -3
   WHEN max(last_use,mtime)>? THEN 0 WHEN max(last_use,mtime)>? THEN 1 WHEN max(last_use,mtime)>? THEN 2 ELSE 3 END,
   count(*),sum(size) FROM nodes GROUP BY 1`, now.Add(-7*day).UnixNano(), now.Add(-30*day).UnixNano(), now.Add(-90*day).UnixNano())
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var band int
			var count, size int64
			if e = rows.Scan(&band, &count, &size); e != nil {
				return e
			}
			switch band {
			case -1:
				st.Orphans = count
			case -2:
				st.Directories = count
			case -3:
				st.Symlinks = count
			default:
				st.Files += count
				st.Logical += size
				st.Age[band].Files = count
				st.Age[band].Bytes = size
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if e := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM state WHERE name='import')").Scan(&st.Importing); e != nil {
			return e
		}
		tot, e := readTotals(tx, false)
		if e != nil {
			return e
		}
		st.Objects = tot.objects
		st.Blocks = tot.refs
		st.Compressed = tot.compressed
		st.DedupSaved = tot.logical - tot.raw
		st.CompressionSaved = tot.raw - tot.stored
		st.Stored = tot.stored
		return nil
	})
	if err != nil {
		return
	}
	st.Allocated, err = s.storeAllocation()
	st.CacheHits, st.CacheMisses, st.CacheBytes = s.CacheUsage()
	return
}

// Measure the database and any sidecars without aggregating the namespace.
func (s *Store) storeAllocation() (int64, error) {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		fi, e := os.Lstat(filepath.Join(s.Dir, dbName+suffix))
		if e != nil {
			if suffix != "" && os.IsNotExist(e) {
				continue
			}
			return 0, e
		}
		used, e := allocatedBytes(filepath.Join(s.Dir, dbName+suffix), fi)
		if e != nil {
			if suffix != "" && errors.Is(e, os.ErrNotExist) {
				continue
			}
			return 0, e
		}
		total += used
	}
	return total, nil
}

type CheckResult struct {
	Objects int64 `json:"objects_checked"`
	Bytes   int64 `json:"bytes_checked"`
	Orphans int64 `json:"unlinked_inodes"`
}

func (s *Store) checkStructure(ctx context.Context, tx *sql.Tx) error {
	var integrity string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("%w: sqlite: %s", ErrCorrupt, integrity)
	}
	recorded, err := readTotals(tx, false)
	if err != nil {
		return err
	}
	actual, err := readTotals(tx, true)
	if err != nil {
		return err
	}
	if recorded != actual {
		return fmt.Errorf("%w: aggregate counters disagree", ErrCorrupt)
	}
	bounds := `SELECT b.ino FROM blocks b JOIN nodes n ON b.ino=n.ino JOIN objects o ON o.id=b.object
   WHERE (mode&61440)<>32768 OR idx>size/131072 OR idx*131072+raw_size>size LIMIT 1`
	if s.format == shiftedVersion {
		bounds = `SELECT b.ino FROM blocks b JOIN nodes n ON b.ino=n.ino JOIN objects o ON o.id=b.object
        WHERE (mode&61440)<>32768 OR idx>size/131072+1 OR first_block NOT BETWEEN 0 AND 131071
        OR (idx=0 AND first_block>0 AND raw_size>first_block)
        OR CASE WHEN idx=0 OR first_block=0 THEN idx*131072 ELSE (idx-1)*131072+first_block END +raw_size>size LIMIT 1`
	}
	for _, test := range []struct{ desc, query string }{
		{"foreign key", "SELECT 1 FROM pragma_foreign_key_check LIMIT 1"},
		{"inode bounds", `SELECT ino FROM nodes WHERE ino<=0 OR mode NOT BETWEEN 0 AND 65535
   OR (mode&3072)<>0 OR size NOT BETWEEN 0 AND 1152921504606846976 OR allocated>size
   OR subdirs>4294967293 OR links>4294967295 OR hits<0 OR generation<0 LIMIT 1`},
		{"root", "SELECT 1 WHERE NOT EXISTS(SELECT 1 FROM nodes WHERE ino=1 AND mode&61440=16384 AND links=1)"},
		{"entry", `SELECT e.child FROM entries e JOIN nodes p ON p.ino=e.parent WHERE
   p.mode&61440<>16384 OR e.child=1 OR e.cookie<=0 OR instr(e.name,x'00') OR instr(e.name,x'2f') OR e.name IN (x'2e',x'2e2e') LIMIT 1`},
		{"link count", `SELECT n.ino FROM nodes n WHERE
   links<>(ino=1)+(SELECT count(*) FROM entries e WHERE e.child=n.ino)
   OR ((mode&61440)=16384 AND links>1)
   OR subdirs<>(SELECT count(*) FROM entries e JOIN nodes c ON c.ino=e.child WHERE e.parent=n.ino AND (c.mode&61440)=16384)
   LIMIT 1`},
		{"unreachable node", `WITH RECURSIVE reachable(id) AS (
   VALUES(1) UNION SELECT child FROM entries e JOIN reachable r ON e.parent=r.id
   ) SELECT ino FROM nodes WHERE links>0 AND ino NOT IN reachable LIMIT 1`},
		{"symlink", "SELECT ino FROM nodes WHERE target IS NOT NULL AND (length(target)<>size OR size=0 OR size>=4096 OR instr(target,x'00')) LIMIT 1"},
		{"object references", "SELECT o.id FROM objects o WHERE o.id<=0 OR refs<=0 OR refs<>(SELECT count(*) FROM blocks b WHERE b.object=o.id) LIMIT 1"},
		{"block bounds", bounds},
		{"allocation", `SELECT n.ino FROM nodes n WHERE allocated<>coalesce((SELECT sum(length(payload))
   FROM blocks b JOIN objects o ON b.object=o.id WHERE b.ino=n.ino),0) LIMIT 1`},
		{"extended attribute", `SELECT ino FROM xattrs WHERE substr(name,1,5)<>'user.' OR instr(name,char(0))
   OR length(CAST(name AS BLOB)) NOT BETWEEN 6 AND 255 OR length(value)>65536 LIMIT 1`},
	} {
		var id int64
		err := tx.QueryRowContext(ctx, test.query).Scan(&id)
		if err == nil {
			return fmt.Errorf("%w: %s (id %d)", ErrCorrupt, test.desc, id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("verify %s: %w", test.desc, err)
		}
	}
	return nil
}

// Check bypasses the cache. An exclusive open keeps an indefinitely long
// scan from pinning the WAL while the filesystem accepts writes.
func (s *Store) Check(ctx context.Context) (r CheckResult, err error) {
	err = s.view(func(tx *sql.Tx) error {
		if e := s.checkStructure(ctx, tx); e != nil {
			return e
		}
		if e := tx.QueryRow("SELECT count(*) FROM nodes WHERE links=0").Scan(&r.Orphans); e != nil {
			return e
		}
		rows, e := tx.QueryContext(ctx, "SELECT id,digest,raw_size,codec,payload FROM objects")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var o object
			if e = rows.Scan(&o.id, &o.digest, &o.size, &o.codec, &o.data); e != nil {
				return e
			}
			if _, e = s.decode(o); e != nil {
				return e
			}
			r.Bytes += int64(o.size)
			r.Objects++
		}
		return rows.Err()
	})
	return
}

// Stream is an offline reader. Supply an *os.File to preserve holes on
// export, or an arbitrary writer (including stdout) for a byte stream.
func (s *Store) Stream(ctx context.Context, n Node, w io.Writer, sparse bool) error {
	if n.Kind() != syscall.S_IFREG {
		return syscall.EINVAL
	}
	var file *os.File
	if sparse {
		var ok bool
		file, ok = w.(*os.File)
		if !ok {
			return syscall.EINVAL
		}
	}
	l, err := s.layout(s.db, n.ID)
	if err != nil {
		return err
	}
	var pos int64
	gap := func(size int64) error {
		if size < 0 {
			return ErrCorrupt
		}
		if size == 0 {
			return nil
		}
		if sparse {
			_, err := file.Seek(size, io.SeekCurrent)
			return err
		}
		var zero [32768]byte
		for size > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			count := min(size, int64(len(zero)))
			if _, err := w.Write(zero[:count]); err != nil {
				return err
			}
			size -= count
		}
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT b.idx,o.id,o.digest,o.raw_size,o.codec,o.payload
 FROM blocks b LEFT JOIN objects o ON b.object=o.id WHERE b.ino=? ORDER BY b.idx`, n.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx int64
		var o object
		if err = rows.Scan(&idx, &o.id, &o.digest, &o.size, &o.codec, &o.data); err != nil {
			return err
		}
		if idx < 0 || idx > l.index(n.Size) || o.size > l.capacity(idx) || l.start(idx)+int64(o.size) > n.Size {
			return ErrCorrupt
		}
		if err = gap(l.start(idx) - pos); err != nil {
			return err
		}
		data, e := s.decode(o)
		if e != nil {
			return e
		}
		if _, e = w.Write(data); e != nil {
			return e
		}
		pos = l.start(idx) + int64(len(data))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if sparse {
		return file.Truncate(n.Size)
	}
	return gap(n.Size - pos)
}

// Walk uses keyset pagination rather than loading an entire directory into
// memory. The caller must have exclusive control of namespace mutations.
func (s *Store) Walk(ctx context.Context, visit func(string, Node, bool) error) error {
	visited := make(map[uint64]bool)
	var walk func(string, uint64) error
	walk = func(path string, id uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := s.Stat(id)
		if err != nil {
			return err
		}
		if err = visit(path, n, false); err != nil {
			return err
		}
		if !n.IsDir() {
			return nil
		}
		if visited[id] {
			return ErrCorrupt
		}
		visited[id] = true
		var last uint64
		for {
			list, err := s.List(id, last, 256)
			if err != nil {
				return err
			}
			if len(list) == 0 {
				break
			}
			for _, e := range list {
				if guard.ValidName(e.Name) != nil {
					return ErrCorrupt
				}
				if err = walk(filepath.Join(path, e.Name), e.ID); err != nil {
					return err
				}
				last = e.Cookie
			}
		}
		return visit(path, n, true)
	}
	return walk(".", Root)
}
