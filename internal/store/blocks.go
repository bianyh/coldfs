package store

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
)

// Object IDs are AUTOINCREMENT and only enter the LRU from committed read
// snapshots. A live object can change representation but never its bytes.
// Replacing a mapping cannot expose stale bytes, even after delete + create.
type blockCache struct {
	mu           sync.Mutex
	limit, used  int64
	lru          list.List
	byID         map[int64]*list.Element
	hits, misses uint64
}
type cached struct {
	key int64
	raw []byte
}

func newCache(limit int64) *blockCache {
	return &blockCache{limit: limit, byID: make(map[int64]*list.Element)}
}
func (c *blockCache) get(k int64) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.byID[k]
	if e == nil {
		c.misses++
		return nil
	}
	c.lru.MoveToFront(e)
	c.hits++
	return e.Value.(cached).raw
}
func (c *blockCache) add(k int64, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cost := int64(cap(raw) + 160)
	if cost > c.limit || c.byID[k] != nil {
		return
	}
	for c.used+cost > c.limit {
		e := c.lru.Back()
		v := e.Value.(cached)
		c.used -= int64(cap(v.raw) + 160)
		delete(c.byID, v.key)
		c.lru.Remove(e)
	}
	c.used += cost
	c.byID[k] = c.lru.PushFront(cached{k, raw})
}

type object struct {
	id          int64
	digest      []byte
	size, codec int
	data        []byte
}

func (s *Store) decode(o object) ([]byte, error) {
	if o.size < 1 || o.size > BlockSize || len(o.digest) != 32 || o.codec < 0 || o.codec > 19 || len(o.data) > BlockSize || len(o.data) == 0 {
		return nil, fmt.Errorf("%w: invalid header for object %d", ErrCorrupt, o.id)
	}
	key := [32]byte(o.digest)
	raw := o.data
	if o.codec > 0 {
		var err error
		raw, err = s.decoder.DecodeAll(o.data, make([]byte, 0, o.size))
		if err != nil {
			return nil, fmt.Errorf("%w: object %d: %v", ErrCorrupt, o.id, err)
		}
	}
	if len(raw) != o.size || sha256.Sum256(raw) != key {
		return nil, fmt.Errorf("%w: digest mismatch in object %d", ErrCorrupt, o.id)
	}
	return raw, nil
}

func (s *Store) readBlock(q query, ino uint64, idx int64) ([]byte, error) {
	var o object
	err := q.QueryRow(`SELECT o.id,o.digest,o.raw_size,o.codec,o.payload
 FROM blocks b LEFT JOIN objects o ON b.object=o.id WHERE b.ino=? AND b.idx=?`, ino, idx).Scan(&o.id, &o.digest, &o.size, &o.codec, &o.data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.decode(o)
}

// readObject is for the read path only. Mutations, integrity checks and
// offline export always re-read and verify the backing representation.
func (s *Store) readObject(tx *sql.Tx, id int64, cache *blockCache) ([]byte, error) {
	if cache != nil {
		if raw := cache.get(id); raw != nil {
			return raw, nil
		}
	}
	o := object{id: id}
	err := tx.QueryRow("SELECT digest,raw_size,codec,payload FROM objects WHERE id=?", id).
		Scan(&o.digest, &o.size, &o.codec, &o.data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: missing object %d", ErrCorrupt, id)
	}
	if err != nil {
		return nil, err
	}
	raw, err := s.decode(o)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		cache.add(id, raw)
	}
	return raw, nil
}

// Read takes one WAL snapshot of the file and its range of mappings. The
// index lookup is independent of payload size. Cache hits need no blob I/O.
// A missing mapping or unused suffix of a short block reads back as zero.
func (s *Store) Read(ino uint64, p []byte, offset int64) (int, error) {
	return s.read(ino, p, offset, s.cache)
}

func (s *Store) read(ino uint64, p []byte, offset int64, cache *blockCache) (int, error) {
	if offset < 0 {
		return 0, syscall.EINVAL
	}
	n := 0
	err := s.view(func(tx *sql.Tx) error {
		l, err := s.layout(tx, ino)
		if err != nil {
			return err
		}
		end := offset + min(int64(len(p)), MaxSize-offset)
		rows, err := tx.Query(`SELECT n.size,n.mode,b.idx,b.object FROM nodes n
 LEFT JOIN blocks b ON b.ino=n.ino AND b.idx BETWEEN ? AND ?
 WHERE n.ino=?`, l.index(offset), l.index(max(int64(0), end-1)), ino)
		if err != nil {
			return err
		}
		defer rows.Close()
		var size int64
		var mode uint32
		var idx, id sql.NullInt64
		found := false
		for rows.Next() {
			if err = rows.Scan(&size, &mode, &idx, &id); err != nil {
				return err
			}
			if !found {
				found = true
				if mode&modeMask != syscall.S_IFREG {
					return syscall.EISDIR
				}
				if size < 0 || size > MaxSize {
					return ErrCorrupt
				}
				if offset >= size || len(p) == 0 {
					return nil
				}
				n = int(min(int64(len(p)), size-offset))
				p = p[:n]
				clear(p)
			}
			if !idx.Valid {
				continue
			}
			if !id.Valid || idx.Int64 < 0 || idx.Int64 > l.index(size-1) {
				return ErrCorrupt
			}
			raw, err := s.readObject(tx, id.Int64, cache)
			if err != nil {
				return err
			}
			base := l.start(idx.Int64)
			if len(raw) > l.capacity(idx.Int64) || base+int64(len(raw)) > size {
				return ErrCorrupt
			}
			first := max(base, offset)
			if first-base < int64(len(raw)) {
				copy(p[first-offset:], raw[first-base:])
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// replaceBlock uses the same transaction for a new object, deletion of an
// old mapping and insertion of the new one. Unrepresented bytes are zero.
func (s *Store) replaceBlock(tx *sql.Tx, ino uint64, idx int64, raw []byte, pack *packer) error {
	raw = bytes.TrimRight(raw, "\x00")
	var id int64
	if len(raw) > 0 {
		hash := sha256.Sum256(raw)
		var o object
		err := tx.QueryRow("SELECT id,raw_size,codec,payload FROM objects WHERE digest=?", hash[:]).Scan(&id, &o.size, &o.codec, &o.data)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			payload, codec, tried, e := s.encode(pack, hash[:], raw)
			if e != nil {
				return e
			}
			r, e := tx.Exec("INSERT INTO objects(digest,raw_size,codec,attempted,payload) VALUES (?,?,?,?,?)", hash[:], len(raw), codec, tried, payload)
			if e != nil {
				return e
			}
			id, e = r.LastInsertId()
			if e != nil {
				return e
			}
		case err != nil:
			return err
		default:
			// Verify even a deduplication hit. Never make a second file depend
			// on an already corrupt object.
			o.digest = hash[:]
			o.id = id
			old, e := s.decode(o)
			if e != nil {
				return e
			}
			if !bytes.Equal(old, raw) {
				return fmt.Errorf("%w: conflicting digest", ErrCorrupt)
			}
		}
	}
	// Avoid decrementing a sole reference when the data did not change.
	if _, err := tx.Exec("DELETE FROM blocks WHERE ino=? AND idx=? AND object<>?", ino, idx, id); err != nil {
		return err
	}
	if id != 0 {
		_, err := tx.Exec("INSERT INTO blocks(ino,idx,object) VALUES (?,?,?) ON CONFLICT(ino,idx) DO NOTHING", ino, idx, id)
		return err
	}
	return nil
}

func (s *Store) Write(ino uint64, p []byte, offset int64) error {
	return s.update(func(tx *sql.Tx) error { return s.writeTx(tx, ino, p, offset, nil) })
}
func (s *Store) writeTx(tx *sql.Tx, ino uint64, p []byte, offset int64, pack *packer) error {
	if offset < 0 {
		return syscall.EINVAL
	}
	if int64(len(p)) > MaxSize-offset {
		return syscall.EFBIG
	}
	if len(p) == 0 {
		return nil
	}
	var size int64
	var mode uint32
	if err := tx.QueryRow("SELECT size,mode FROM nodes WHERE ino=?", ino).Scan(&size, &mode); err != nil {
		return err
	}
	if mode&modeMask != syscall.S_IFREG {
		return syscall.EISDIR
	}
	l, err := s.layout(tx, ino)
	if err != nil {
		return err
	}
	for len(p) > 0 {
		idx := l.index(offset)
		off := int(offset - l.start(idx))
		width := l.capacity(idx)
		n := min(len(p), width-off)
		raw := p[:n]
		if off != 0 || (n < width && offset+int64(n) < size) {
			old, err := s.readBlock(tx, ino, idx)
			if err != nil {
				return err
			}
			if len(old) > width {
				return ErrCorrupt
			}
			raw = make([]byte, max(len(old), off+n))
			copy(raw, old)
			copy(raw[off:], p[:n])
		}
		if err := s.replaceBlock(tx, ino, idx, raw, pack); err != nil {
			return err
		}
		p = p[n:]
		offset += int64(n)
	}
	now := time.Now().UnixNano()
	_, err = tx.Exec("UPDATE nodes SET size=max(size,?),mtime=?,ctime=?,last_use=?,generation=generation+1 WHERE ino=?", offset, now, now, now, ino)
	return err
}

func (s *Store) truncate(tx *sql.Tx, ino uint64, size int64) error {
	if size < 0 || size > MaxSize {
		return syscall.EFBIG
	}
	l, err := s.layout(tx, ino)
	if err != nil {
		return err
	}
	idx := l.index(size)
	rem := size - l.start(idx)
	drop := idx
	if rem != 0 {
		drop++
	}
	if _, err := tx.Exec("DELETE FROM blocks WHERE ino=? AND idx>=?", ino, drop); err != nil {
		return err
	}
	if rem != 0 {
		old, err := s.readBlock(tx, ino, idx)
		if err != nil {
			return err
		}
		if int64(len(old)) > rem {
			if err = s.replaceBlock(tx, ino, idx, old[:rem], nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Seek(ino uint64, offset int64, whence uint32) (int64, error) {
	if offset < 0 {
		return 0, syscall.EINVAL
	}
	var result int64
	err := s.view(func(tx *sql.Tx) error {
		var size int64
		if err := tx.QueryRow("SELECT size FROM nodes WHERE ino=?", ino).Scan(&size); err != nil {
			return err
		}
		if offset >= size {
			return syscall.ENXIO
		}
		l, err := s.layout(tx, ino)
		if err != nil {
			return err
		}
		var idx int64
		switch whence {
		case SeekData:
			err := tx.QueryRow("SELECT idx FROM blocks WHERE ino=? AND idx>=? ORDER BY idx LIMIT 1", ino, l.index(offset)).Scan(&idx)
			if errors.Is(err, sql.ErrNoRows) {
				return syscall.ENXIO
			}
			if err != nil {
				return err
			}
			if idx < 0 || idx > l.index(size-1) {
				return ErrCorrupt
			}
			result = max(offset, l.start(idx))
		case SeekHole:
			// The entire allocated block is classified as data, even if its
			// trailing bytes are zero. EOF is always an implicit hole.
			rows, err := tx.Query("SELECT idx FROM blocks WHERE ino=? AND idx>=? ORDER BY idx", ino, l.index(offset))
			if err != nil {
				return err
			}
			defer rows.Close()
			next := l.index(offset)
			for rows.Next() {
				if err = rows.Scan(&idx); err != nil {
					return err
				}
				if idx != next {
					break
				}
				next++
			}
			if err = rows.Err(); err != nil {
				return err
			}
			result = min(size, max(offset, l.start(next)))
		default:
			return syscall.EINVAL
		}
		return nil
	})
	return result, err
}

func (s *Store) CacheUsage() (hits, misses uint64, used int64) {
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	return s.cache.hits, s.cache.misses, s.cache.used
}
