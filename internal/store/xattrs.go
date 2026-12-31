package store

import (
	"database/sql"
	"errors"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func validAttr(name string) bool {
	return strings.HasPrefix(name, "user.") && len(name) > 5 && len(name) <= 255 && !strings.ContainsRune(name, 0)
}

func (s *Store) GetXattr(id uint64, name string) ([]byte, error) {
	if !validAttr(name) {
		return nil, syscall.ENODATA
	}
	var value []byte
	err := s.db.QueryRow("SELECT value FROM xattrs WHERE ino=? AND name=?", id, name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, syscall.ENODATA
	}
	return value, err
}
func (s *Store) ListXattr(id uint64) ([]string, error) {
	rows, err := s.db.Query("SELECT name FROM xattrs WHERE ino=? ORDER BY name", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err = rows.Scan(&n); err != nil {
			return nil, err
		}
		if !validAttr(n) {
			return nil, ErrCorrupt
		}
		names = append(names, n)
	}
	return names, rows.Err()
}
func (s *Store) SetXattr(id uint64, name string, value []byte, flags uint32, remove bool) error {
	if !validAttr(name) {
		return syscall.EOPNOTSUPP
	}
	if len(value) > 65536 {
		return syscall.E2BIG
	}
	if flags != 0 && flags != unix.XATTR_CREATE && flags != unix.XATTR_REPLACE {
		return syscall.EINVAL
	}
	if value == nil {
		value = []byte{}
	}
	return s.update(func(tx *sql.Tx) error {
		n, err := stat(tx, id)
		if err != nil {
			return err
		}
		if n.Kind() == unix.S_IFLNK {
			return syscall.EPERM
		}
		var present bool
		if err = tx.QueryRow("SELECT EXISTS (SELECT 1 FROM xattrs WHERE ino=? AND name=?)", id, name).Scan(&present); err != nil {
			return err
		}
		if !present && (remove || flags == unix.XATTR_REPLACE) {
			return syscall.ENODATA
		}
		if present && flags == unix.XATTR_CREATE {
			return syscall.EEXIST
		}
		if remove {
			_, err = tx.Exec("DELETE FROM xattrs WHERE ino=? AND name=?", id, name)
		} else {
			_, err = tx.Exec("INSERT INTO xattrs(ino,name,value) VALUES (?,?,?) ON CONFLICT(ino,name) DO UPDATE SET value=excluded.value", id, name, value)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE nodes SET ctime=? WHERE ino=?", time.Now().UnixNano(), id)
		return err
	})
}
