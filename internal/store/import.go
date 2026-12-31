package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/klauspost/compress/zstd"
)

type ImportOptions struct {
	Resume bool
	Policy Policy
	// If set, cold *new* objects are compressed as they enter the store.
	Compress bool
}

type packer struct {
	level, gain int
	enc         *zstd.Encoder
}

func (s *Store) encode(p *packer, hash, raw []byte) ([]byte, int, int, error) {
	if p == nil {
		return raw, 0, 0, nil
	}
	payload := p.enc.EncodeAll(raw, nil)
	tried := attempt(p.level, p.gain)
	if len(payload) >= len(raw) || len(payload)*100 > len(raw)*(100-p.gain) {
		return raw, 0, tried, nil
	}
	_, err := s.decode(object{digest: hash, size: len(raw), codec: p.level, data: payload})
	return payload, p.level, tried, err
}

type importer struct {
	hints        *sampler
	tx           *sql.Tx
	names, bytes int
	started      time.Time
	s            *Store
	opt          ImportOptions
	enc          map[int]*packer
	buf          []byte
	now          int64
	util         int
}

func (im *importer) packFor(st sourceInfo, name string) (*packer, error) {
	if !im.opt.Compress {
		return nil, nil
	}
	p := im.opt.Policy
	for _, pat := range p.Exclude {
		if match, _ := path.Match(pat, name); match {
			return nil, nil
		}
	}
	level := p.tier(Node{Size: st.Size, LastUse: st.Atime, Mtime: st.Mtime}, im.now, im.util)
	if level < 1 {
		return nil, nil
	}
	if im.enc[level] == nil {
		enc, err := newEncoder(level)
		if err != nil {
			return nil, err
		}
		im.enc[level] = &packer{level, p.MinGain, enc}
	}
	return im.enc[level], nil
}
func newEncoder(level int) (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)), zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true), zstd.WithEncoderCRC(true), zstd.WithWindowSize(BlockSize))
}

func sourceID(st sourceInfo) string { return fmt.Sprintf("%d:%d", st.Dev, st.Ino) }
func checkOwner(st sourceInfo) error {
	if st.Uid != int64(os.Geteuid()) || st.Mode&06000 != 0 {
		return errors.New("refusing foreign-owned or set-ID source")
	}
	return nil
}

func stamp(st sourceInfo) string {
	return fmt.Sprintf("%s:%d:%d:%d:%d", sourceID(st), st.Mode, st.Size, st.Mtime, st.Ctime)
}

func (im *importer) closePackers(result *error) {
	for _, p := range im.enc {
		if err := p.enc.Close(); err != nil {
			*result = errors.Join(*result, err)
		}
	}
}

// A partial import is never mountable. The source must remain quiescent.
// Committed prefix lengths, source identity and ctime allow resumption even
// in the middle of a large file; no source is renamed, followed or deleted.
func (s *Store) Import(ctx context.Context, src string, opt ImportOptions) (err error) {
	if err := opt.Policy.Validate(); err != nil {
		return err
	}
	root, err := guard.Path(src, false)
	if err != nil {
		return err
	}
	if err = guard.Separate(root, s.Dir); err != nil {
		return err
	}
	if err = checkSource(root); err != nil {
		return err
	}
	disk, err := s.space()
	if err != nil {
		return err
	}
	f, err := openSource(nil, root, true)
	if err != nil {
		return err
	}
	defer f.Close()
	var st sourceInfo
	if err = sourceStat(f, &st); err != nil {
		return err
	}
	if err = checkOwner(st); err != nil {
		return err
	}
	key := fmt.Sprintf("%x:%s", root, sourceID(st))
	err = s.update(func(tx *sql.Tx) error {
		var old string
		e := tx.QueryRow("SELECT value FROM state WHERE name='import'").Scan(&old)
		if e == nil {
			if !opt.Resume {
				return ErrIncomplete
			}
			if old != key {
				return errors.New("resume source differs from original")
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if opt.Resume {
			return errors.New("no import to resume")
		}
		var n int
		if e = tx.QueryRow("SELECT count(*) FROM nodes WHERE ino<>1").Scan(&n); e != nil {
			return e
		}
		if n != 0 {
			return errors.New("import requires a fresh store")
		}
		if _, e = tx.Exec("INSERT INTO state VALUES ('import',?)", key); e != nil {
			return e
		}
		_, e = tx.Exec("INSERT INTO staging(ino,source,stamp) VALUES (1,?,?)", sourceID(st), stamp(st))
		return e
	})
	if err != nil {
		return err
	}
	im := importer{s: s, opt: opt, enc: make(map[int]*packer), buf: make([]byte, 2<<20), now: time.Now().UnixNano(), util: disk.usedPercent}
	if s.format == shiftedVersion {
		im.hints = &sampler{}
	}
	defer im.closePackers(&err)
	if err = im.run(ctx, f, st); err != nil {
		return err
	}
	return s.update(func(tx *sql.Tx) error {
		var count int
		if e := tx.QueryRow("SELECT count(*) FROM staging WHERE complete=0").Scan(&count); e != nil {
			return e
		}
		if count > 0 {
			return fmt.Errorf("%d unfinished entries", count)
		}
		_, e := tx.Exec("DELETE FROM staging; DELETE FROM state WHERE name='import'")
		return e
	})
}

// Group small files in bounded transactions. Checkpoints also persist the
// verified prefix length during a multi-gigabyte import. Only the offline
// importer may delay its commits, never the mounted write path.
func (im *importer) run(ctx context.Context, f *os.File, st sourceInfo) (err error) {
	im.s.writer.Lock()
	defer im.s.writer.Unlock()
	defer func() {
		if im.tx != nil {
			if e := im.tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
				err = errors.Join(err, e)
			}
		}
	}()
	if err := im.begin(); err != nil {
		return err
	}
	if err := im.directory(ctx, f, Root, st); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return im.tx.Commit()
}
func (im *importer) begin() error {
	disk, err := im.s.space()
	if err != nil {
		return err
	}
	if disk.free < (im.opt.Policy.ReserveMiB<<20)+(4<<20) {
		return fmt.Errorf("import reserve reached: %w", syscall.ENOSPC)
	}
	im.names = 0
	im.bytes = 0
	im.started = time.Now()
	im.tx, err = im.s.db.Begin()
	return err
}
func (im *importer) checkpoint() error {
	if im.names < 128 && im.bytes < 2<<20 && time.Since(im.started) < 500*time.Millisecond {
		return nil
	}
	if err := im.tx.Commit(); err != nil {
		return err
	}
	return im.begin()
}

func (im *importer) directory(ctx context.Context, dir *os.File, id uint64, before sourceInfo) error {
	var recorded string
	if err := im.tx.QueryRow("SELECT stamp FROM staging WHERE ino=?", id).Scan(&recorded); err != nil {
		return err
	}
	if recorded != stamp(before) {
		return errors.New("source directory changed since import began")
	}
	count := 0
	for {
		names, err := dir.Readdirnames(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		im.hints.order(ctx, dir, names)
		for _, name := range names {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = im.entry(ctx, dir, id, name); err != nil {
				return fmt.Errorf("%q: %w", name, err)
			}
			count++
			im.names++
			if err = im.checkpoint(); err != nil {
				return err
			}
		}
	}
	var stored int
	if err := im.tx.QueryRow("SELECT count(*) FROM entries WHERE parent=?", id).Scan(&stored); err != nil {
		return err
	}
	if stored != count {
		return errors.New("source directory contents changed")
	}
	return im.finish(dir, id, before)
}

func (im *importer) entry(ctx context.Context, fd *os.File, parent uint64, name string) error {
	if err := guard.ValidName(name); err != nil {
		return err
	}
	var st sourceInfo
	if err := statChild(fd, name, &st); err != nil {
		return err
	}
	if err := checkOwner(st); err != nil {
		return err
	}
	kind := st.Mode & modeMask
	var target any
	var length int
	switch kind {
	case syscall.S_IFLNK:
		buf := make([]byte, 4096)
		n, err := readSourceLink(fd, name, buf)
		if err != nil {
			return err
		}
		if n == len(buf) {
			return syscall.ENAMETOOLONG
		}
		length = n
		target = buf[:n]
	case syscall.S_IFREG, syscall.S_IFDIR:
	default:
		return fmt.Errorf("unsupported special file (mode %o)", st.Mode)
	}
	var id uint64
	var done bool
	err := func(tx *sql.Tx) error {
		var key string
		e := tx.QueryRow("SELECT ino,stamp,complete FROM staging WHERE source=?", sourceID(st)).Scan(&id, &key, &done)
		if errors.Is(e, sql.ErrNoRows) {
			r, err := tx.Exec("INSERT INTO nodes(mode,size,atime,mtime,ctime,last_use,target) VALUES (?,?,?,?,?,?,?)", st.Mode, length, st.Atime, st.Mtime, st.Ctime, st.Atime, target)
			if err != nil {
				return err
			}
			newID, err := r.LastInsertId()
			if err != nil {
				return err
			}
			if newID <= 1 {
				return ErrCorrupt
			}
			id = uint64(newID)
			if _, err = tx.Exec("INSERT INTO staging(ino,source,stamp) VALUES (?,?,?)", id, sourceID(st), stamp(st)); err != nil {
				return err
			}
		} else if e != nil {
			return e
		} else if key != stamp(st) {
			return errors.New("source metadata changed since import began")
		}
		existing, e := lookup(tx, parent, name)
		if e == nil {
			if existing.ID != id {
				return errors.New("source entry replaced")
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		return addEntry(tx, parent, name, id, im.now)
	}(im.tx)
	if err != nil {
		return err
	}
	if done && kind != syscall.S_IFDIR {
		return nil
	}
	if kind == syscall.S_IFLNK {
		var after sourceInfo
		if err = statChild(fd, name, &after); err != nil {
			return err
		}
		if stamp(st) != stamp(after) {
			return errors.New("symlink changed")
		}
		_, err = im.tx.Exec("UPDATE staging SET complete=1 WHERE ino=?", id)
		return err
	}
	f, err := openSource(fd, name, kind == syscall.S_IFDIR)
	if err != nil {
		return err
	}
	defer f.Close()
	var opened sourceInfo
	if err = sourceStat(f, &opened); err != nil {
		return err
	}
	if stamp(st) != stamp(opened) {
		return errors.New("source changed while opening")
	}
	if kind == syscall.S_IFDIR {
		return im.directory(ctx, f, id, st)
	}
	n, err := stat(im.tx, id)
	if err != nil {
		return err
	}
	if st.Size > MaxSize || n.Size > st.Size {
		return syscall.EFBIG
	}
	pack, err := im.packFor(st, name)
	if err != nil {
		return err
	}
	l, err := im.s.layout(im.tx, id)
	if err != nil {
		return err
	}
	if n.Size == 0 && im.hints != nil {
		l, err = im.hints.choose(f, st.Size, im.buf)
		if err != nil {
			return err
		}
		if _, err = im.tx.Exec("UPDATE nodes SET first_block=? WHERE ino=?", l, id); err != nil {
			return err
		}
	}
	for pos := n.Size; pos < st.Size; {
		if err = ctx.Err(); err != nil {
			return err
		}
		if st.Blocks*512 < st.Size {
			data, e := nextData(f, pos)
			if errors.Is(e, syscall.ENXIO) {
				break
			}
			if e == nil {
				if data >= st.Size {
					break
				}
				pos = max(pos, l.start(l.index(data)))
			} else if !errors.Is(e, syscall.EINVAL) {
				return e
			}
		}
		chunk := im.buf[:l.batchSize(pos, st.Size, len(im.buf))]
		if _, err = f.ReadAt(chunk, pos); err != nil {
			return err
		}
		if err = im.s.writeTx(im.tx, id, chunk, pos, pack); err != nil {
			return err
		}
		pos += int64(len(chunk))
		im.bytes += len(chunk)
		if err = im.checkpoint(); err != nil {
			return err
		}
	}
	return im.finish(f, id, st)
}

func (im *importer) finish(fd *os.File, id uint64, before sourceInfo) error {
	attrs, err := hostXattrs(fd)
	if err != nil {
		return err
	}
	var after sourceInfo
	if err = sourceStat(fd, &after); err != nil {
		return err
	}
	if stamp(before) != stamp(after) {
		return errors.New("source changed during import")
	}
	size := before.Size
	if before.Mode&modeMask == syscall.S_IFDIR {
		size = 0
	}
	tx := im.tx
	for name, value := range attrs {
		if _, e := tx.Exec("INSERT OR REPLACE INTO xattrs VALUES (?,?,?)", id, name, value); e != nil {
			return e
		}
	}
	if _, e := tx.Exec("UPDATE nodes SET mode=?,size=?,atime=?,mtime=?,ctime=?,last_use=? WHERE ino=?", before.Mode&^06000, size, before.Atime, before.Mtime, before.Ctime, before.Atime, id); e != nil {
		return e
	}
	_, e := tx.Exec("UPDATE staging SET complete=1 WHERE ino=?", id)
	return e
}
