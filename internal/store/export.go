package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/bianyh/coldfs/internal/guard"
)

// stage creates a private sibling, then publishes it without replacing any
// pre-existing name. Export never writes through a stored symlink.
func (s *Store) stage(dst string, write func(string) error) error {
	if err := s.Ready(); err != nil {
		return err
	}
	out, err := guard.Path(dst, true)
	if err != nil {
		return err
	}
	if err = guard.Separate(s.Dir, out); err != nil {
		return err
	}
	if _, err = os.Lstat(out); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(out)
	tmp, err := guard.TempDir(parent, ".coldfs-stage-")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err = write(tmp); err != nil {
		return err
	}
	if err = publish(tmp, out); err != nil {
		return err
	}
	published = true
	return syncDir(parent)
}

func (s *Store) Export(ctx context.Context, dst string) error {
	return s.stage(dst, func(tmp string) error {
		if err := s.view(func(tx *sql.Tx) error { return s.checkStructure(ctx, tx) }); err != nil {
			return err
		}
		root, err := os.OpenRoot(tmp)
		if err != nil {
			return err
		}
		defer root.Close()
		linked := map[uint64]string{}
		return s.Walk(ctx, func(name string, n Node, post bool) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if n.IsDir() && !post {
				if name == "." {
					return nil
				}
				return root.Mkdir(name, 0700)
			}
			if n.Links > 1 && !n.IsDir() {
				if first, ok := linked[n.ID]; ok {
					return root.Link(first, name)
				}
				linked[n.ID] = name
			}
			if err := s.exportNode(ctx, tmp, root, name, n); err != nil {
				return fmt.Errorf("export %q: %w", name, err)
			}
			return nil
		})
	})
}
func (s *Store) exportNode(ctx context.Context, tmp string, root *os.Root, name string, n Node) error {

	if n.Kind() == syscall.S_IFLNK {
		if !supportsSymlinks {
			return fmt.Errorf("symbolic links cannot be exported on this platform")
		}
		target, err := s.Readlink(n.ID)
		if err != nil {
			return err
		}
		if err = root.Symlink(target, name); err != nil {
			return err
		}
		return linkTimes(filepath.Join(tmp, name), n)
	}
	var f *os.File
	var err error
	switch n.Kind() {
	case syscall.S_IFDIR:
		f, err = root.Open(name)
	case syscall.S_IFREG:
		f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	default:
		return ErrCorrupt
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if !n.IsDir() {
		if err = prepareSparse(f, n); err != nil {
			return err
		}
		if err = s.Stream(ctx, n, f, true); err != nil {
			return err
		}
	}

	names, err := s.ListXattr(n.ID)
	if err != nil {
		return err
	}
	for _, attr := range names {
		data, e := s.GetXattr(n.ID, attr)
		if e != nil {
			return e
		}
		if e = setExportAttr(f, attr, data); e != nil {
			return e
		}
	}
	if err = finishExport(f, filepath.Join(tmp, name), n); err != nil {
		return err
	}
	return f.Close()
}

// Backup is an offline, independently checked copy. A WAL sidecar is never
// copied in isolation. VACUUM INTO creates a consistent, compact snapshot.
func (s *Store) Backup(ctx context.Context, dst string) error {
	return s.stage(dst, func(tmp string) error {
		if err := guard.LocalStorage(tmp); err != nil {
			return err
		}
		dest := filepath.Join(tmp, dbName)
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dest); err != nil {
			return err
		}
		if err := os.Chmod(dest, 0600); err != nil {
			return err
		}
		clone, err := connect(tmp, false)
		if err != nil {
			return err
		}
		if _, err = clone.Exec("PRAGMA journal_mode=WAL"); err != nil {
			return errors.Join(err, clone.Close())
		}
		if err = clone.Close(); err != nil {
			return err
		}
		copy, err := Open(tmp, 0)
		if err != nil {
			return err
		}
		_, err = copy.Check(ctx)
		if err = errors.Join(err, copy.Close()); err != nil {
			return err
		}
		f, err := openForSync(dest)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close(), syncDir(tmp))
	})
}
