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

	"golang.org/x/sys/unix"
)

// No mutable file offsets are used as cache keys. A concurrent replacement,
// rename or truncate cannot make a cached value visible under another digest.
type blockCache struct {
	mu           sync.Mutex
	limit, used  int64
	lru          list.List
	byHash       map[[32]byte]*list.Element
	hits, misses uint64
}
type cached struct {
	key [32]byte
	raw []byte
}

func newCache(limit int64) *blockCache {
	return &blockCache{limit: limit, byHash: make(map[[32]byte]*list.Element)}
}
func (c *blockCache) get(k [32]byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.byHash[k]
	if e == nil {
		c.misses++
		return nil
	}
	c.lru.MoveToFront(e)
	c.hits++
	return e.Value.(cached).raw
}
func (c *blockCache) add(k [32]byte, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cost := int64(cap(raw) + 160)
	if cost > c.limit || c.byHash[k] != nil {
		return
	}
	for c.used+cost > c.limit {
		e := c.lru.Back()
		v := e.Value.(cached)
		c.used -= int64(cap(v.raw) + 160)
		delete(c.byHash, v.key)
		c.lru.Remove(e)
	}
	c.used += cost
	c.byHash[k] = c.lru.PushFront(cached{k, raw})
}

type object struct {
	id          int64
	digest      []byte
	size, codec int
	data        []byte
}

func (s *Store) decode(o object, cache bool) ([]byte, error) {
	if o.size < 1 || o.size > BlockSize || len(o.digest) != 32 || o.codec < 0 || o.codec > 19 || len(o.data) > BlockSize || len(o.data) == 0 {
		return nil, fmt.Errorf("%w: invalid header for object %d", ErrCorrupt, o.id)
	}
	key := [32]byte(o.digest)
	raw := o.data
	if o.codec > 0 {
		if cache {
			if p := s.cache.get(key); p != nil && len(p) == o.size {
				return p, nil
			}
		}
		var err error
		raw, err = s.decoder.DecodeAll(o.data, make([]byte, 0, o.size))
		if err != nil {
			return nil, fmt.Errorf("%w: object %d: %v", ErrCorrupt, o.id, err)
		}
	}
	if len(raw) != o.size || sha256.Sum256(raw) != key {
		return nil, fmt.Errorf("%w: digest mismatch in object %d", ErrCorrupt, o.id)
	}
	if cache && o.codec > 0 {
		s.cache.add(key, raw)
	}
	return raw, nil
}

func (s *Store) readBlock(q query, ino uint64, idx int64, cache bool) ([]byte, error) {
	var o object
	err := q.QueryRow(`SELECT o.id,o.digest,o.raw_size,o.codec,o.payload
 FROM blocks b LEFT JOIN objects o ON b.object=o.id WHERE b.ino=? AND b.idx=?`, ino, idx).Scan(&o.id, &o.digest, &o.size, &o.codec, &o.data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.decode(o, cache)
}

// Read uses a single WAL snapshot, including the size check. Sparse ranges
// and the unused portion following a short block are zero-filled.
func (s *Store) Read(ino uint64, p []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, syscall.EINVAL
	}
	n := 0
	err := s.view(func(tx *sql.Tx) error {
		var size int64
		var mode uint32
		if err := tx.QueryRow("SELECT size,mode FROM nodes WHERE ino=?", ino).Scan(&size, &mode); err != nil {
			return err
		}
		if mode&unix.S_IFMT != unix.S_IFREG {
			return syscall.EISDIR
		}
		if offset >= size {
			return nil
		}
		p = p[:min(int64(len(p)), size-offset)]
		clear(p)
		for n < len(p) {
			pos := offset + int64(n)
			off := int(pos % BlockSize)
			raw, err := s.readBlock(tx, ino, pos/BlockSize, true)
			if err != nil {
				return err
			}
			if off < len(raw) {
				copy(p[n:], raw[off:])
			}
			n += min(len(p)-n, BlockSize-off)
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
			old, e := s.decode(o, false)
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
	return s.write(ino, p, offset, nil)
}
func (s *Store) write(ino uint64, p []byte, offset int64, pack *packer) error {
	if offset < 0 {
		return syscall.EINVAL
	}
	if int64(len(p)) > MaxSize-offset {
		return syscall.EFBIG
	}
	if len(p) == 0 {
		return nil
	}
	return s.update(func(tx *sql.Tx) error {
		var size int64
		var mode uint32
		if err := tx.QueryRow("SELECT size,mode FROM nodes WHERE ino=?", ino).Scan(&size, &mode); err != nil {
			return err
		}
		if mode&unix.S_IFMT != unix.S_IFREG {
			return syscall.EISDIR
		}
		for len(p) > 0 {
			idx := offset / BlockSize
			off := int(offset % BlockSize)
			n := min(len(p), BlockSize-off)
			raw := p[:n]
			if off != 0 || (n < BlockSize && offset+int64(n) < size) {
				old, err := s.readBlock(tx, ino, idx, false)
				if err != nil {
					return err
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
		_, err := tx.Exec("UPDATE nodes SET size=max(size,?),mtime=?,ctime=?,last_use=?,generation=generation+1 WHERE ino=?", offset, now, now, now, ino)
		return err
	})
}

func (s *Store) truncate(tx *sql.Tx, ino uint64, size int64) error {
	if size < 0 || size > MaxSize {
		return syscall.EFBIG
	}
	if _, err := tx.Exec("DELETE FROM blocks WHERE ino=? AND idx>=?", ino, (size+BlockSize-1)/BlockSize); err != nil {
		return err
	}
	if rem := size % BlockSize; rem != 0 {
		old, err := s.readBlock(tx, ino, size/BlockSize, false)
		if err != nil {
			return err
		}
		if int64(len(old)) > rem {
			if err = s.replaceBlock(tx, ino, size/BlockSize, old[:rem], nil); err != nil {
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
		var idx int64
		switch whence {
		case unix.SEEK_DATA:
			err := tx.QueryRow("SELECT idx FROM blocks WHERE ino=? AND idx>=? ORDER BY idx LIMIT 1", ino, offset/BlockSize).Scan(&idx)
			if errors.Is(err, sql.ErrNoRows) {
				return syscall.ENXIO
			}
			if err != nil {
				return err
			}
			result = max(offset, idx*BlockSize)
		case unix.SEEK_HOLE:
			// The entire allocated block is classified as data, even if its
			// trailing bytes are zero. EOF is always an implicit hole.
			rows, err := tx.Query("SELECT idx FROM blocks WHERE ino=? AND idx>=? ORDER BY idx", ino, offset/BlockSize)
			if err != nil {
				return err
			}
			defer rows.Close()
			next := offset / BlockSize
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
			result = min(size, max(offset, next*BlockSize))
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
