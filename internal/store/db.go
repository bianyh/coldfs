// Package store implements the ColdFS transaction and storage format.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/klauspost/compress/zstd"
	"github.com/mattn/go-sqlite3"
)

const (
	BlockSize             = 128 << 10
	MaxSize               = 1 << 60
	Root           uint64 = 1
	dbName                = "coldfs.db"
	schemaVersion         = 2
	shiftedVersion        = 3
	applicationID         = 0x43465332
)

//go:embed schema.sql
var schema string

var (
	ErrCorrupt    = errors.New("ColdFS integrity failure")
	ErrBusy       = errors.New("store is in use")
	ErrIncomplete = errors.New("unfinished import: use import --resume with the same source")
)

type Store struct {
	format  int
	Dir     string
	db      *sql.DB
	lock    *os.File
	writer  sync.Mutex
	decoder *zstd.Decoder
	cache   *blockCache
	// Hold life across opening an inode and unlink/reap. A reference is kept
	// until the last descriptor and kernel lookup have gone away.
	life     sync.Mutex
	refs     map[uint64]reference
	pending  map[uint64]use
	gcNeeded chan struct{}
	scanMu   sync.Mutex
	readonly bool
}

type reference struct {
	opens, lookups uint64
	orphan         bool
}
type use struct {
	when  int64
	count int
	atime bool
}

// Init never reuses a directory or opens an existing DB with mode=rwc.
func Init(path string) error { return InitWithLayout(path, false) }

// InitWithLayout creates v2 by default. Opting in to shifted boundaries
// always creates a fresh v3 store. Opening an existing store never migrates it.
func InitWithLayout(path string, alignShifts bool) error {
	dir, err := guard.Path(path, true)
	if err != nil {
		return err
	}
	if err = guard.LocalStorage(filepath.Dir(dir)); err != nil {
		return err
	}
	if err = guard.PrivateDir(dir); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, dbName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	db, err := connect(dir, false)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA auto_vacuum=FULL; VACUUM; PRAGMA journal_mode=WAL;"); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	if alignShifts {
		if _, err = tx.Exec(`ALTER TABLE nodes ADD COLUMN first_block INTEGER NOT NULL DEFAULT 0
     CHECK(first_block>=0 AND first_block<131072 AND (first_block=0 OR mode&61440=32768));
     PRAGMA user_version=3;`); err != nil {
			return err
		}
	}
	now := time.Now().UnixNano()
	if _, err = tx.Exec("INSERT INTO nodes(ino,mode,links,atime,mtime,ctime,last_use) VALUES (1,?,1,?,?,?,?)", syscall.S_IFDIR|0700, now, now, now, now); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	if err = syncDir(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

func connect(dir string, ro bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: sqlitePath(filepath.Join(dir, dbName))}
	mode := "rw"
	if ro {
		mode = "ro"
	}
	// A single serialized writer and concurrent WAL readers. Do not enable
	// shared-cache mode: it substitutes table locks for snapshot isolation.
	u.RawQuery = "mode=" + mode + "&_busy_timeout=5000&_foreign_keys=on&_synchronous=FULL&_cache_size=-4096&_mutex=full"
	db, err := sql.Open(sqliteDriver, u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	return db, nil
}

func Open(path string, cacheBytes int64) (*Store, error) { return open(path, cacheBytes, false) }

// Inspect is for short-lived read snapshots, including during a mount.
func Inspect(path string) (*Store, error) { return open(path, 0, true) }

func open(path string, cacheBytes int64, ro bool) (s *Store, err error) {
	dir, err := guard.Path(path, false)
	if err != nil {
		return nil, err
	}
	if err = guard.LocalStorage(dir); err != nil {
		return nil, err
	}
	if err = guard.SecureDir(dir); err != nil {
		return nil, err
	}
	lock, err := lockStore(dir, ro)
	if err != nil {
		return nil, err
	}
	var db *sql.DB
	defer func() {
		if err != nil {
			if db != nil {
				err = errors.Join(err, db.Close())
			}
			err = errors.Join(err, lock.Close())
		}
	}()
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		e := guard.StoreFile(filepath.Join(dir, dbName+suffix))
		if suffix != "" && errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, e
		}
	}
	db, err = connect(dir, ro)
	if err != nil {
		return nil, err
	}
	var app, ver int
	var journal string
	for _, q := range []struct {
		pragma string
		dest   any
	}{{"application_id", &app}, {"user_version", &ver}, {"journal_mode", &journal}} {
		if err = db.QueryRow("PRAGMA " + q.pragma).Scan(q.dest); err != nil {
			return nil, err
		}
	}
	if app != applicationID || (ver != schemaVersion && ver != shiftedVersion) || journal != "wal" {
		return nil, fmt.Errorf("not a supported ColdFS store (app=%x version=%d journal=%q)", app, ver, journal)
	}
	var hasLayout bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('nodes') WHERE name='first_block')").Scan(&hasLayout); err != nil {
		return nil, err
	}
	if hasLayout != (ver == shiftedVersion) {
		return nil, fmt.Errorf("%w: layout and format disagree", ErrCorrupt)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(min(4, runtime.GOMAXPROCS(0))), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(BlockSize), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		return nil, err
	}
	s = &Store{format: ver, Dir: dir, db: db, lock: lock, decoder: dec, cache: newCache(cacheBytes), refs: make(map[uint64]reference), gcNeeded: make(chan struct{}, 1), pending: make(map[uint64]use), readonly: ro}
	return s, nil
}

func (s *Store) Close() error {
	var err error
	if !s.readonly {
		err = s.FlushAccess()
	}
	s.decoder.Close()
	return errors.Join(err, s.db.Close(), s.lock.Close())
}

type query interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func (s *Store) update(fn func(*sql.Tx) error) error {
	if s.readonly {
		return syscall.EROFS
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) view(fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func Errno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	var e syscall.Errno
	if errors.As(err, &e) {
		return e
	}
	var sq sqlite3.Error
	if errors.As(err, &sq) {
		switch sq.Code {
		case sqlite3.ErrFull:
			return syscall.ENOSPC
		case sqlite3.ErrBusy, sqlite3.ErrLocked:
			return syscall.EBUSY
		case sqlite3.ErrReadonly:
			return syscall.EROFS
		case sqlite3.ErrTooBig:
			return syscall.EFBIG
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return syscall.ENOENT
	}
	return syscall.EIO
}

func (s *Store) Ready() error {
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM state WHERE name='import'").Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrIncomplete
	}
	return nil
}

// Reclamation is signalled by Forget/Release without waiting for disk I/O.
// The durable work queue is the partial index of unnamed inodes.
func (s *Store) notifyGC() {
	select {
	case s.gcNeeded <- struct{}{}:
	default:
	}
}
func (s *Store) Garbage() <-chan struct{} { return s.gcNeeded }

// Reap bounds each transaction even if a file spans many gigabytes. Once
// unlinked and unreferenced, an inode cannot acquire another handle or name.
func (s *Store) Reap(ctx context.Context) error {
	var after uint64 = Root
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id uint64
		err := s.db.QueryRow("SELECT ino FROM nodes WHERE links=0 AND ino>? ORDER BY ino LIMIT 1", after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		after = id
		s.life.Lock()
		_, busy := s.refs[id]
		s.life.Unlock()
		if busy {
			continue
		}
		done := false
		for !done {
			if err = ctx.Err(); err != nil {
				return err
			}
			err = s.update(func(tx *sql.Tx) error {
				const batch = 32
				// A corrupt link count could otherwise let us commit several
				// batches before a foreign key stops the final inode deletion.
				var named bool
				if e := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM entries WHERE child=?)
					OR EXISTS(SELECT 1 FROM entries WHERE parent=?)`, id, id).Scan(&named); e != nil {
					return e
				}
				if named {
					return fmt.Errorf("%w: inode %d has zero links but is still in the namespace", ErrCorrupt, id)
				}
				r, e := tx.Exec(`DELETE FROM blocks WHERE ino=? AND idx IN
     (SELECT idx FROM blocks WHERE ino=? LIMIT ?)
     AND EXISTS(SELECT 1 FROM nodes WHERE ino=? AND links=0)`, id, id, batch, id)
				if e != nil {
					return e
				}
				count, e := r.RowsAffected()
				if e != nil {
					return e
				}
				if count == batch {
					return nil
				}
				done = true
				_, e = tx.Exec("DELETE FROM nodes WHERE links=0 AND ino=? AND ino>1", id)
				return e
			})
			if err != nil {
				return err
			}
		}
	}
}

// FinishMount runs after all kernel handlers and maintenance have stopped.
// Linux does not guarantee a separate FORGET notification on unmount.
func (s *Store) FinishMount() error {
	if err := s.FlushAccess(); err != nil {
		return err
	}
	s.life.Lock()
	clear(s.refs)
	s.life.Unlock()
	return s.Reap(context.Background())
}
