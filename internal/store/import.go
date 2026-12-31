package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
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

func (im *importer) packFor(st unix.Stat_t, name string) (*packer, error) {
	if !im.opt.Compress {
		return nil, nil
	}
	p := im.opt.Policy
	for _, pat := range p.Exclude {
		if match, _ := path.Match(pat, name); match {
			return nil, nil
		}
	}
	level := p.tier(Node{Size: st.Size, LastUse: st.Atim.Nano(), Mtime: st.Mtim.Nano()}, im.now, im.util)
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

func sourceID(st unix.Stat_t) string { return fmt.Sprintf("%d:%d", st.Dev, st.Ino) }
func checkOwner(st unix.Stat_t) error {
	if st.Uid != uint32(os.Geteuid()) || st.Mode&06000 != 0 {
		return errors.New("refusing foreign-owned or set-ID source")
	}
	return nil
}

func stamp(st unix.Stat_t) string {
	return fmt.Sprintf("%s:%d:%d:%d:%d", sourceID(st), st.Mode, st.Size, st.Mtim.Nano(), st.Ctim.Nano())
}

// A partial import is never mountable. The source must remain quiescent.
// Committed prefix lengths, source identity and ctime allow resumption even
// in the middle of a large file; no source is renamed, followed or deleted.
func (s *Store) Import(ctx context.Context, src string, opt ImportOptions) error {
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
	f, err := openSource(unix.AT_FDCWD, root, true, true)
	if err != nil {
		return err
	}
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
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
	defer func() {
		for _, p := range im.enc {
			p.enc.Close()
		}
	}()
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
func (im *importer) run(ctx context.Context, f *os.File, st unix.Stat_t) error {
	im.s.writer.Lock()
	defer im.s.writer.Unlock()
	defer func() {
		if im.tx != nil {
			im.tx.Rollback()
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

func openSource(dirfd int, name string, directory, root bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NOATIME | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	how := unix.OpenHow{Flags: uint64(flags), Resolve: unix.RESOLVE_NO_SYMLINKS}
	if !root {
		how.Resolve |= unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV
	}
	fd, err := unix.Openat2(dirfd, name, &how)
	if err != nil {
		return nil, fmt.Errorf("openat2 %q: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (im *importer) directory(ctx context.Context, dir *os.File, id uint64, before unix.Stat_t) error {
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
		for _, name := range names {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = im.entry(ctx, int(dir.Fd()), id, name); err != nil {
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
	return im.finish(int(dir.Fd()), id, before)
}

func (im *importer) entry(ctx context.Context, fd int, parent uint64, name string) error {
	if err := guard.ValidName(name); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := checkOwner(st); err != nil {
		return err
	}
	kind := st.Mode & unix.S_IFMT
	var target any
	var length int
	switch kind {
	case unix.S_IFLNK:
		buf := make([]byte, 4096)
		n, err := unix.Readlinkat(fd, name, buf)
		if err != nil {
			return err
		}
		if n == len(buf) {
			return syscall.ENAMETOOLONG
		}
		length = n
		target = buf[:n]
	case unix.S_IFREG, unix.S_IFDIR:
	default:
		return fmt.Errorf("unsupported special file (mode %o)", st.Mode)
	}
	var id uint64
	var done bool
	err := func(tx *sql.Tx) error {
		var key string
		e := tx.QueryRow("SELECT ino,stamp,complete FROM staging WHERE source=?", sourceID(st)).Scan(&id, &key, &done)
		if errors.Is(e, sql.ErrNoRows) {
			r, err := tx.Exec("INSERT INTO nodes(mode,size,atime,mtime,ctime,last_use,target) VALUES (?,?,?,?,?,?,?)", st.Mode, length, st.Atim.Nano(), st.Mtim.Nano(), st.Ctim.Nano(), st.Atim.Nano(), target)
			if err != nil {
				return err
			}
			newID, err := r.LastInsertId()
			if err != nil {
				return err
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
	if done && kind != unix.S_IFDIR {
		return nil
	}
	if kind == unix.S_IFLNK {
		var after unix.Stat_t
		if err = unix.Fstatat(fd, name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if stamp(st) != stamp(after) {
			return errors.New("symlink changed")
		}
		_, err = im.tx.Exec("UPDATE staging SET complete=1 WHERE ino=?", id)
		return err
	}
	f, err := openSource(fd, name, kind == unix.S_IFDIR, false)
	if err != nil {
		return err
	}
	defer f.Close()
	var opened unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &opened); err != nil {
		return err
	}
	if stamp(st) != stamp(opened) {
		return errors.New("source changed while opening")
	}
	if kind == unix.S_IFDIR {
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
	for pos := n.Size; pos < st.Size; {
		if err = ctx.Err(); err != nil {
			return err
		}
		if st.Blocks*512 < st.Size {
			data, e := unix.Seek(int(f.Fd()), pos, unix.SEEK_DATA)
			if errors.Is(e, unix.ENXIO) {
				break
			}
			if e == nil {
				pos = max(pos, data/BlockSize*BlockSize)
			} else if !errors.Is(e, unix.EINVAL) {
				return e
			}
		}
		chunk := im.buf[:min(st.Size-pos, int64(len(im.buf)))]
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
	return im.finish(int(f.Fd()), id, st)
}

func (im *importer) finish(fd int, id uint64, before unix.Stat_t) error {
	attrs, err := hostXattrs(fd)
	if err != nil {
		return err
	}
	var after unix.Stat_t
	if err = unix.Fstat(fd, &after); err != nil {
		return err
	}
	if stamp(before) != stamp(after) {
		return errors.New("source changed during import")
	}
	size := before.Size
	if before.Mode&unix.S_IFMT == unix.S_IFDIR {
		size = 0
	}
	tx := im.tx
	for name, value := range attrs {
		if _, e := tx.Exec("INSERT OR REPLACE INTO xattrs VALUES (?,?,?)", id, name, value); e != nil {
			return e
		}
	}
	if _, e := tx.Exec("UPDATE nodes SET mode=?,size=?,atime=?,mtime=?,ctime=?,last_use=? WHERE ino=?", before.Mode&^06000, size, before.Atim.Nano(), before.Mtim.Nano(), before.Ctim.Nano(), before.Atim.Nano(), id); e != nil {
		return e
	}
	_, e := tx.Exec("UPDATE staging SET complete=1 WHERE ino=?", id)
	return e
}

func hostXattrs(fd int) (map[string][]byte, error) {
	n, err := unix.Flistxattr(fd, nil)
	if errors.Is(err, unix.ENOTSUP) || n == 0 && err == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	n, err = unix.Flistxattr(fd, buf)
	if err != nil {
		return nil, err
	}
	attrs := map[string][]byte{}
	for _, name := range strings.Split(string(buf[:n]), "\x00") {
		if name == "" {
			continue
		}
		if !validAttr(name) {
			return nil, fmt.Errorf("unsupported extended attribute %q", name)
		}
		size, e := unix.Fgetxattr(fd, name, nil)
		if e != nil {
			return nil, e
		}
		data := make([]byte, size)
		if _, e = unix.Fgetxattr(fd, name, data); e != nil {
			return nil, e
		}
		attrs[name] = data
	}
	return attrs, nil
}
