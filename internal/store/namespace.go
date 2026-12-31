package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
)

type Node struct {
	ID                           uint64
	Mode                         uint32
	Size, Allocated              int64
	Links, Subdirs               uint32
	Atime, Mtime, Ctime, LastUse int64
	Hits                         int
	Generation                   int64
}

func (n Node) Kind() uint32 { return n.Mode & modeMask }
func (n Node) IsDir() bool  { return n.Kind() == syscall.S_IFDIR }
func (n Node) Nlink() uint32 {
	if n.IsDir() && n.Links != 0 {
		return 2 + n.Subdirs
	}
	return n.Links
}

const columns = "n.ino,n.mode,n.size,n.allocated,n.links,n.subdirs,n.atime,n.mtime,n.ctime,n.last_use,n.hits,n.generation"

type scanner interface{ Scan(...any) error }

func scanNode(r scanner) (n Node, err error) {
	err = r.Scan(&n.ID, &n.Mode, &n.Size, &n.Allocated, &n.Links, &n.Subdirs, &n.Atime, &n.Mtime, &n.Ctime, &n.LastUse, &n.Hits, &n.Generation)
	if err == nil && (n.ID == 0 || n.Size < 0 || n.Size > MaxSize || n.Allocated < 0 ||
		n.Allocated > MaxSize || n.Subdirs > ^uint32(0)-2) {
		return Node{}, ErrCorrupt
	}
	return
}
func stat(q query, id uint64) (Node, error) {
	return scanNode(q.QueryRow("SELECT "+columns+" FROM nodes n WHERE n.ino=?", id))
}
func lookup(q query, parent uint64, name string) (Node, error) {
	if err := guard.ValidName(name); err != nil {
		return Node{}, err
	}
	return scanNode(q.QueryRow("SELECT "+columns+" FROM entries e JOIN nodes n ON e.child=n.ino WHERE e.parent=? AND e.name=?", parent, []byte(name)))
}
func (s *Store) Stat(id uint64) (Node, error)                    { return stat(s.db, id) }
func (s *Store) Lookup(parent uint64, name string) (Node, error) { return lookup(s.db, parent, name) }

// Resolve paths inside the database only. Neither a symlink nor ".." is
// interpreted by the offline tools. The kernel resolves links on the mount.
func (s *Store) Resolve(path string) (Node, error) {
	n, err := s.Stat(Root)
	if path == "" || path == "/" || path == "." {
		return n, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if err != nil {
			return Node{}, err
		}
		if !n.IsDir() {
			return Node{}, syscall.ENOTDIR
		}
		n, err = s.Lookup(n.ID, part)
	}
	return n, err
}

type Entry struct {
	ID, Cookie uint64
	Name       string
	Mode       uint32
}

func (s *Store) List(parent, after uint64, limit int) ([]Entry, error) {
	rows, err := s.db.Query("SELECT e.child,e.cookie,e.name,n.mode FROM entries e JOIN nodes n ON n.ino=e.child WHERE e.parent=? AND e.cookie>? ORDER BY e.cookie LIMIT ?", parent, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Entry
	for rows.Next() {
		var e Entry
		if err = rows.Scan(&e.ID, &e.Cookie, &e.Name, &e.Mode); err != nil {
			return nil, err
		}
		if guard.ValidName(e.Name) != nil {
			return nil, ErrCorrupt
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

func (s *Store) Parent(id uint64) (uint64, error) {
	if id == Root {
		return Root, nil
	}
	var p uint64
	err := s.db.QueryRow("SELECT parent FROM entries WHERE child=? LIMIT 1", id).Scan(&p)
	return p, err
}
func (s *Store) Readlink(id uint64) (string, error) {
	var val string
	err := s.db.QueryRow("SELECT target FROM nodes WHERE ino=? AND target IS NOT NULL", id).Scan(&val)
	return val, err
}

func dir(q query, id uint64) error {
	n, err := stat(q, id)
	if err != nil {
		return err
	}
	if !n.IsDir() {
		return syscall.ENOTDIR
	}
	if n.Links == 0 {
		return syscall.ENOENT
	}
	return nil
}

func addEntry(tx *sql.Tx, p uint64, name string, id uint64, now int64) error {
	if err := guard.ValidName(name); err != nil {
		return err
	}
	if err := dir(tx, p); err != nil {
		return err
	}
	r, err := tx.Exec("INSERT INTO entries(parent,name,child) VALUES (?,?,?) ON CONFLICT(parent,name) DO NOTHING", p, []byte(name), id)
	if err != nil {
		return err
	}
	if n, e := r.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return syscall.EEXIST
	}
	_, err = tx.Exec("UPDATE nodes SET mtime=?,ctime=? WHERE ino=?", now, now, p)
	return err
}

func (s *Store) Create(p uint64, name string, mode uint32, target string) (Node, error) {
	var out Node
	var link any
	switch mode & modeMask {
	case syscall.S_IFLNK:
		if target == "" || strings.IndexByte(target, 0) >= 0 {
			return out, syscall.EINVAL
		}
		if len(target) >= 4096 {
			return out, syscall.ENAMETOOLONG
		}
		link = []byte(target)
		mode = syscall.S_IFLNK | 0777
	case syscall.S_IFREG, syscall.S_IFDIR:
		if target != "" {
			return out, syscall.EINVAL
		}
	default:
		return out, syscall.EOPNOTSUPP
	}
	err := s.update(func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		r, err := tx.Exec("INSERT INTO nodes(mode,size,atime,mtime,ctime,last_use,target) VALUES (?,?,?,?,?,?,?)", mode&(modeMask|01777), len(target), now, now, now, now, link)
		if err != nil {
			return err
		}
		id, err := r.LastInsertId()
		if err != nil {
			return err
		}
		if id <= 1 {
			return ErrCorrupt
		}
		if err = addEntry(tx, p, name, uint64(id), now); err != nil {
			return err
		}
		out, err = stat(tx, uint64(id))
		return err
	})
	return out, err
}

func (s *Store) Link(p uint64, name string, id uint64) (Node, error) {
	var out Node
	err := s.update(func(tx *sql.Tx) error {
		n, err := stat(tx, id)
		if err != nil {
			return err
		}
		if n.IsDir() {
			return syscall.EPERM
		}
		if n.Links == 0 {
			return syscall.ENOENT
		}
		if n.Links >= 65535 {
			return syscall.EMLINK
		}
		now := time.Now().UnixNano()
		if err = addEntry(tx, p, name, id, now); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE nodes SET ctime=? WHERE ino=?", now, id); err != nil {
			return err
		}
		out, err = stat(tx, id)
		return err
	})
	return out, err
}

func removeEntry(tx *sql.Tx, p uint64, name string, id uint64, now int64) error {
	if _, err := tx.Exec("DELETE FROM entries WHERE parent=? AND name=?", p, []byte(name)); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE nodes SET ctime=? WHERE ino=?", now, id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE nodes SET ctime=?,mtime=? WHERE ino=?", now, now, p)
	return err
}
func canRemove(tx *sql.Tx, n Node, isDir bool) error {
	if isDir && !n.IsDir() {
		return syscall.ENOTDIR
	}
	if !isDir && n.IsDir() {
		return syscall.EISDIR
	}
	if isDir {
		var populated bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM entries WHERE parent=?)", n.ID).Scan(&populated); err != nil {
			return err
		}
		if populated {
			return syscall.ENOTEMPTY
		}
	}
	return nil
}

// A removed but open inode may still be read, written, mmap'ed or stat'ed.
// In that case the final reference, or startup after a crash, reclaims it.
func (s *Store) removing(fn func(*sql.Tx) (Node, error)) error {
	s.life.Lock()
	defer s.life.Unlock()
	var orphan uint64
	err := s.update(func(tx *sql.Tx) error {
		n, err := fn(tx)
		if err != nil {
			return err
		}
		if n.ID == 0 || n.Links != 1 {
			return nil
		}
		orphan = n.ID
		return nil
	})
	if err == nil && orphan > 0 {
		if r, ok := s.refs[orphan]; ok {
			r.orphan = true
			s.refs[orphan] = r
		} else {
			s.notifyGC()
		}
	}
	return err
}
func (s *Store) Remove(p uint64, name string, isDir bool) error {
	return s.removing(func(tx *sql.Tx) (Node, error) {
		n, err := lookup(tx, p, name)
		if err != nil {
			return Node{}, err
		}
		if err = canRemove(tx, n, isDir); err != nil {
			return Node{}, err
		}
		return n, removeEntry(tx, p, name, n.ID, time.Now().UnixNano())
	})
}

// checkMove walks the unique ancestor chain for directory moves.
func checkMove(tx *sql.Tx, src Node, p uint64) error {
	if !src.IsDir() {
		return nil
	}
	for depth := 0; p != Root; depth++ {
		if depth > 65536 {
			return syscall.ELOOP
		}
		if p == src.ID {
			return syscall.EINVAL
		}
		if err := tx.QueryRow("SELECT parent FROM entries WHERE child=?", p).Scan(&p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Rename(p uint64, from string, q uint64, to string, flags uint32) error {
	if flags != 0 && flags != RenameNoReplace && flags != RenameExchange {
		return syscall.EINVAL
	}
	return s.removing(func(tx *sql.Tx) (Node, error) {
		var none Node
		src, err := lookup(tx, p, from)
		if err != nil {
			return none, err
		}
		if err = dir(tx, q); err != nil {
			return none, err
		}
		dst, err := lookup(tx, q, to)
		exists := err == nil
		if !exists && !errors.Is(err, sql.ErrNoRows) {
			return none, err
		}
		if exists && flags == RenameNoReplace {
			return none, syscall.EEXIST
		}
		if src.ID == dst.ID {
			return none, nil
		}
		if err = checkMove(tx, src, q); err != nil {
			return none, err
		}
		exchange := flags == RenameExchange
		if exchange {
			if !exists {
				return none, syscall.ENOENT
			}
			if err = checkMove(tx, dst, p); err != nil {
				return none, err
			}
		} else if exists {
			if err = canRemove(tx, dst, src.IsDir()); err != nil {
				return none, err
			}
		}
		now := time.Now().UnixNano()
		if exists {
			if err = removeEntry(tx, q, to, dst.ID, now); err != nil {
				return none, err
			}
		}
		if err = removeEntry(tx, p, from, src.ID, now); err != nil {
			return none, err
		}
		if err = addEntry(tx, q, to, src.ID, now); err != nil {
			return none, err
		}
		if exchange {
			return none, addEntry(tx, p, from, dst.ID, now)
		}
		return dst, nil
	})
}

type Changes struct {
	Size         *int64
	Mode         *uint32
	Atime, Mtime *int64
}

func (s *Store) Setattr(id uint64, c Changes) (Node, error) {
	var out Node
	if c.Atime != nil {
		if err := s.FlushAccess(); err != nil {
			return out, err
		}
	}
	err := s.update(func(tx *sql.Tx) error {
		n, err := stat(tx, id)
		if err != nil {
			return err
		}
		now := time.Now().UnixNano()
		if c.Size != nil {
			if n.Kind() != syscall.S_IFREG {
				return syscall.EISDIR
			}
			if err = s.truncate(tx, id, *c.Size); err != nil {
				return err
			}
			n.Mtime = now
			n.Size = *c.Size
			n.LastUse = now
			n.Generation++
		}
		if c.Mode != nil {
			n.Mode = n.Kind() | (*c.Mode & 01777)
		}
		if c.Atime != nil {
			n.Atime = *c.Atime
		}
		if c.Mtime != nil {
			n.Mtime = *c.Mtime
		}
		if _, err = tx.Exec("UPDATE nodes SET size=?,mode=?,atime=?,mtime=?,ctime=?,last_use=?,generation=? WHERE ino=?", n.Size, n.Mode, n.Atime, n.Mtime, now, n.LastUse, n.Generation, id); err != nil {
			return err
		}
		out, err = stat(tx, id)
		return err
	})
	return out, err
}

func (s *Store) Hold(id uint64, open, lookup bool) error {
	s.life.Lock()
	defer s.life.Unlock()
	r, ok := s.refs[id]
	if !ok {
		n, err := s.Stat(id)
		if err != nil {
			return err
		}
		if n.Links == 0 {
			return syscall.ENOENT
		}
	}
	if open {
		r.opens++
	}
	if lookup {
		r.lookups++
	}
	s.refs[id] = r
	return nil
}
func (s *Store) Drop(id uint64, open bool, lookups uint64) error {
	s.life.Lock()
	defer s.life.Unlock()
	r, ok := s.refs[id]
	if !ok {
		return nil
	}
	if open && r.opens > 0 {
		r.opens--
	}
	r.lookups -= min(lookups, r.lookups)
	if r.lookups+r.opens == 0 {
		delete(s.refs, id)
		if r.orphan {
			delete(s.pending, id)
			s.notifyGC()
		}
	} else {
		s.refs[id] = r
	}
	return nil
}

func (s *Store) MarkUsed(id uint64, opened, atime bool) {
	s.life.Lock()
	defer s.life.Unlock()
	u := s.pending[id]
	u.when = time.Now().UnixNano()
	u.atime = u.atime || atime
	if opened {
		u.count++
	}
	s.pending[id] = u
}

// Usage is advisory. Batch it so cache hits need no synchronous disk write.
func (s *Store) FlushAccess() error {
	s.life.Lock()
	defer s.life.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	err := s.update(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`UPDATE nodes SET
   hits=min(1000000,CASE WHEN last_use<? THEN 0 ELSE hits END+?),
   last_use=max(last_use,?),atime=CASE WHEN ? THEN ? ELSE atime END WHERE ino=?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for id, u := range s.pending {
			if _, err = stmt.Exec(u.when-int64(24*time.Hour), u.count, u.when, u.atime, u.when, id); err != nil {
				return fmt.Errorf("save usage: %w", err)
			}
		}
		return nil
	})
	if err == nil {
		clear(s.pending)
	}
	return err
}
