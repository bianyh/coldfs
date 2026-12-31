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

	"github.com/bianyh/coldfs/internal/guard"
	"golang.org/x/sys/unix"
)

type Stats struct {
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

func (s *Store) Stats() (st Stats, err error) {
	err = s.view(func(tx *sql.Tx) error {
		if e := tx.QueryRow(`SELECT count(*) FILTER(WHERE (mode&61440)=32768 AND links>0),
   count(*) FILTER(WHERE (mode&61440)=16384 AND links>0),
   count(*) FILTER(WHERE (mode&61440)=40960 AND links>0),
   coalesce(sum(size) FILTER(WHERE (mode&61440)=32768 AND links>0),0),
   count(*) FILTER(WHERE links=0) FROM nodes`).Scan(&st.Files, &st.Directories, &st.Symlinks, &st.Logical, &st.Orphans); e != nil {
			return e
		}
		if e := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM state WHERE name='import')").Scan(&st.Importing); e != nil {
			return e
		}
		return tx.QueryRow(`SELECT count(*),coalesce(sum(refs),0),count(*) FILTER(WHERE codec>0),
   coalesce(sum((refs-1)*raw_size),0),coalesce(sum(raw_size-length(payload)),0),coalesce(sum(length(payload)),0) FROM objects`).Scan(&st.Objects, &st.Blocks, &st.Compressed, &st.DedupSaved, &st.CompressionSaved, &st.Stored)
	})
	if err != nil {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		fi, e := os.Lstat(filepath.Join(s.Dir, dbName+suffix))
		if e != nil {
			if suffix != "" && os.IsNotExist(e) {
				continue
			}
			return st, e
		}
		st.Allocated += fi.Sys().(*syscall.Stat_t).Blocks * 512
	}
	s.cache.mu.Lock()
	st.CacheHits = s.cache.hits
	st.CacheMisses = s.cache.misses
	st.CacheBytes = s.cache.used
	s.cache.mu.Unlock()
	return
}

type CheckResult struct {
	Objects int64 `json:"objects_checked"`
	Bytes   int64 `json:"bytes_checked"`
	Orphans int64 `json:"unlinked_inodes"`
}

func checkStructure(ctx context.Context, tx *sql.Tx) error {
	var integrity string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("%w: sqlite: %s", ErrCorrupt, integrity)
	}
	for _, test := range []struct{ desc, query string }{
		{"foreign key", "SELECT 1 FROM pragma_foreign_key_check LIMIT 1"},
		{"root", "SELECT 1 WHERE NOT EXISTS(SELECT 1 FROM nodes WHERE ino=1 AND mode&61440=16384 AND links=1)"},
		{"entry", `SELECT e.child FROM entries e JOIN nodes p ON p.ino=e.parent WHERE
   p.mode&61440<>16384 OR e.child=1 OR instr(e.name,x'00') OR instr(e.name,x'2f') OR e.name IN (x'2e',x'2e2e') LIMIT 1`},
		{"link count", `SELECT n.ino FROM nodes n WHERE
   links<>(ino=1)+(SELECT count(*) FROM entries e WHERE e.child=n.ino)
   OR ((mode&61440)=16384 AND links>1)
   OR subdirs<>(SELECT count(*) FROM entries e JOIN nodes c ON c.ino=e.child WHERE e.parent=n.ino AND (c.mode&61440)=16384)
   LIMIT 1`},
		{"unreachable node", `WITH RECURSIVE reachable(id) AS (
   VALUES(1) UNION SELECT child FROM entries e JOIN reachable r ON e.parent=r.id
   ) SELECT ino FROM nodes WHERE links>0 AND ino NOT IN reachable LIMIT 1`},
		{"symlink", "SELECT ino FROM nodes WHERE target IS NOT NULL AND (length(target)<>size OR size=0 OR size>=4096 OR instr(target,x'00')) LIMIT 1"},
		{"object references", "SELECT o.id FROM objects o WHERE refs<=0 OR refs<>(SELECT count(*) FROM blocks b WHERE b.object=o.id) LIMIT 1"},
		{"block bounds", `SELECT b.ino FROM blocks b JOIN nodes n ON b.ino=n.ino JOIN objects o ON o.id=b.object
   WHERE (mode&61440)<>32768 OR idx>size/131072 OR idx*131072+raw_size>size LIMIT 1`},
		{"allocation", `SELECT n.ino FROM nodes n WHERE allocated<>coalesce((SELECT sum(length(payload))
   FROM blocks b JOIN objects o ON b.object=o.id WHERE b.ino=n.ino),0) LIMIT 1`},
		{"extended attribute", "SELECT ino FROM xattrs WHERE substr(name,1,5)<>'user.' OR instr(name,char(0)) OR length(value)>65536 LIMIT 1"},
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
		if e := checkStructure(ctx, tx); e != nil {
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
			if _, e = s.decode(o, false); e != nil {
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
	if n.Kind() != unix.S_IFREG {
		return syscall.EINVAL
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
			_, err := w.(io.Seeker).Seek(size, io.SeekCurrent)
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
		if idx > n.Size/BlockSize || idx*BlockSize+int64(o.size) > n.Size {
			return ErrCorrupt
		}
		if err = gap(idx*BlockSize - pos); err != nil {
			return err
		}
		data, e := s.decode(o, false)
		if e != nil {
			return e
		}
		if _, e = w.Write(data); e != nil {
			return e
		}
		pos = idx*BlockSize + int64(len(data))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if sparse {
		return w.(*os.File).Truncate(n.Size)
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
