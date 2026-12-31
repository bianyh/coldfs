//go:build windows || (linux && testdrive)

package mount

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/bianyh/coldfs/internal/store"
	"github.com/winfsp/cgofuse/fuse"
)

// drive is the WinFsp path-based adapter. Entries remain case-preserving in
// SQLite. Build a folded index before publishing the volume so a store moved
// from a case-sensitive host can never expose an ambiguous directory. Only
// namespace changes need its write lock. Handles refer to stable inode IDs.
type drive struct {
	fuse.FileSystemBase
	s         *store.Store
	ro        bool
	mu        sync.RWMutex
	dirs      map[uint64]map[string]driveEntry
	ready     chan struct{}
	lifecycle sync.Mutex
	stopped   bool
}

type driveEntry struct {
	name string
	id   uint64
}

var _ fuse.FileSystemInterface = (*drive)(nil)
var _ fuse.FileSystemGetpath = (*drive)(nil)

func newDrive(ctx context.Context, s *store.Store, ro bool) (*drive, error) {
	d := &drive{s: s, ro: ro, dirs: make(map[uint64]map[string]driveEntry), ready: make(chan struct{})}
	queue := []uint64{store.Root}
	for len(queue) > 0 {
		parent := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if d.dirs[parent] != nil {
			return nil, store.ErrCorrupt
		}
		items := make(map[string]driveEntry)
		d.dirs[parent] = items
		var after uint64
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			batch, err := s.List(parent, after, 512)
			if err != nil {
				return nil, err
			}
			for _, e := range batch {
				if !guard.WindowsName(e.Name) {
					return nil, fmt.Errorf("unsupported Windows name %q", e.Name)
				}
				key := strings.ToUpper(e.Name)
				if old, ok := items[key]; ok {
					return nil, fmt.Errorf("case-insensitive name collision: %q and %q", old.name, e.Name)
				}
				switch e.Mode & syscall.S_IFMT {
				case syscall.S_IFDIR:
					queue = append(queue, e.ID)
				case syscall.S_IFREG:
				default:
					return nil, fmt.Errorf("unsupported Windows file type for %q", e.Name)
				}
				items[key] = driveEntry{e.Name, e.ID}
				after = e.Cookie
			}
			if len(batch) < 512 {
				break
			}
		}
	}
	return d, nil
}

func (d *drive) Init() { close(d.ready) }
func (d *drive) Destroy() {
	d.lifecycle.Lock()
	d.stopped = true
	d.lifecycle.Unlock()
}

func driveErr(err error) int {
	switch store.Errno(err) {
	case 0:
		return 0
	case syscall.EPERM:
		return -fuse.EPERM
	case syscall.EACCES:
		return -fuse.EACCES
	case syscall.ENOENT:
		return -fuse.ENOENT
	case syscall.EEXIST:
		return -fuse.EEXIST
	case syscall.EINVAL:
		return -fuse.EINVAL
	case syscall.EISDIR:
		return -fuse.EISDIR
	case syscall.ENOTDIR:
		return -fuse.ENOTDIR
	case syscall.ENOTEMPTY:
		return -fuse.ENOTEMPTY
	case syscall.EBUSY:
		return -fuse.EBUSY
	case syscall.EFBIG:
		return -fuse.EFBIG
	case syscall.ENOSPC:
		return -fuse.ENOSPC
	case syscall.EROFS:
		return -fuse.EROFS
	case syscall.ENAMETOOLONG:
		return -fuse.ENAMETOOLONG
	case syscall.EOPNOTSUPP:
		return -fuse.ENOTSUP
	default:
		return -fuse.EIO
	}
}

// resolve and parent are called with mu held. WinFsp FUSE paths always use
// '/' including on Windows. Reject aliases instead of cleaning a request.
func (d *drive) resolve(path string, canonical *strings.Builder) (uint64, error) {
	if path == "/" {
		if canonical != nil {
			canonical.WriteByte('/')
		}
		return store.Root, nil
	}
	if !strings.HasPrefix(path, "/") {
		return 0, syscall.EINVAL
	}
	cur := store.Root
	for name := range strings.SplitSeq(path[1:], "/") {
		if !guard.WindowsName(name) {
			return 0, syscall.EINVAL
		}
		entries, ok := d.dirs[cur]
		if !ok {
			return 0, syscall.ENOTDIR
		}
		e, ok := entries[strings.ToUpper(name)]
		if !ok {
			return 0, syscall.ENOENT
		}
		cur = e.id
		if canonical != nil {
			canonical.WriteByte('/')
			canonical.WriteString(e.name)
		}
	}
	return cur, nil
}

func (d *drive) parent(path string) (uint64, string, error) {
	i := strings.LastIndexByte(path, '/')
	if i < 0 || !guard.WindowsName(path[i+1:]) {
		return 0, "", syscall.EINVAL
	}
	parent, err := d.resolve(path[:max(i, 1)], nil)
	if err != nil {
		return 0, "", err
	}
	if d.dirs[parent] == nil {
		return 0, "", syscall.ENOTDIR
	}
	return parent, path[i+1:], nil
}

func (d *drive) Getpath(path string, _ uint64) (int, string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var result strings.Builder
	_, err := d.resolve(path, &result)
	if err != nil {
		return driveErr(err), ""
	}
	return 0, result.String()
}

func driveStat(n store.Node, ro bool) fuse.Stat_t {
	mode := n.Mode
	if ro {
		mode &^= 0222
	}
	return fuse.Stat_t{Ino: n.ID, Mode: mode, Nlink: n.Nlink(), Size: n.Size, Blocks: (n.Allocated + 511) / 512, Blksize: 4096,
		Atim: fuse.NewTimespec(time.Unix(0, n.Atime)), Mtim: fuse.NewTimespec(time.Unix(0, n.Mtime)),
		Ctim: fuse.NewTimespec(time.Unix(0, n.Ctime)), Birthtim: fuse.NewTimespec(time.Unix(0, n.Ctime))}
}

func (d *drive) inode(path string, fh uint64) (uint64, error) {
	if fh != 0 && fh != ^uint64(0) {
		return fh, nil
	}
	return d.resolve(path, nil)
}

func (d *drive) Getattr(path string, stat *fuse.Stat_t, fh uint64) int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, err := d.inode(path, fh)
	if err != nil {
		return driveErr(err)
	}
	n, err := d.s.Stat(id)
	if err != nil {
		return driveErr(err)
	}
	*stat = driveStat(n, d.ro)
	return 0
}

func (d *drive) hold(id uint64, file bool) (int, uint64) {
	if err := d.s.Hold(id, true, false); err != nil {
		return driveErr(err), 0
	}
	if file && !d.ro {
		d.s.MarkUsed(id, true, true)
	}
	return 0, id
}

func (d *drive) Open(path string, flags int) (int, uint64) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, err := d.resolve(path, nil)
	if err != nil {
		return driveErr(err), 0
	}
	if d.dirs[id] != nil {
		return -fuse.EISDIR, 0
	}
	if flags&(fuse.O_ACCMODE|fuse.O_TRUNC) != 0 {
		if d.ro {
			return -fuse.EROFS, 0
		}
		n, err := d.s.Stat(id)
		if err != nil {
			return driveErr(err), 0
		}
		if n.Mode&0200 == 0 {
			return -fuse.EACCES, 0
		}
	}
	if flags&fuse.O_TRUNC != 0 {
		size := int64(0)
		if _, err := d.s.Setattr(id, store.Changes{Size: &size}); err != nil {
			return driveErr(err), 0
		}
	}
	return d.hold(id, true)
}

func (d *drive) Opendir(path string) (int, uint64) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, err := d.resolve(path, nil)
	if err != nil {
		return driveErr(err), 0
	}
	if d.dirs[id] == nil {
		return -fuse.ENOTDIR, 0
	}
	return d.hold(id, false)
}

func (d *drive) create(path string, directory, open bool) (int, uint64) {
	if d.ro {
		return -fuse.EROFS, 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p, name, err := d.parent(path)
	if err != nil {
		return driveErr(err), 0
	}
	key := strings.ToUpper(name)
	if _, ok := d.dirs[p][key]; ok {
		return -fuse.EEXIST, 0
	}
	mode := uint32(syscall.S_IFREG | 0700)
	if directory {
		mode = syscall.S_IFDIR | 0700
	}
	n, err := d.s.Create(p, name, mode, "")
	if err != nil {
		return driveErr(err), 0
	}
	d.dirs[p][key] = driveEntry{name, n.ID}
	if directory {
		d.dirs[n.ID] = make(map[string]driveEntry)
	}
	if open {
		return d.hold(n.ID, true)
	}
	return 0, 0
}
func (d *drive) Create(path string, _ int, _ uint32) (int, uint64) {
	return d.create(path, false, true)
}
func (d *drive) Mkdir(path string, _ uint32) int { e, _ := d.create(path, true, false); return e }
func (d *drive) Mknod(path string, mode uint32, _ uint64) int {
	if mode&syscall.S_IFMT != syscall.S_IFREG {
		return -fuse.ENOTSUP
	}
	e, _ := d.create(path, false, false)
	return e
}

func (d *drive) remove(path string, directory bool) int {
	if d.ro {
		return -fuse.EROFS
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p, name, err := d.parent(path)
	if err != nil {
		return driveErr(err)
	}
	key := strings.ToUpper(name)
	e, ok := d.dirs[p][key]
	if !ok {
		return -fuse.ENOENT
	}
	if err = d.s.Remove(p, e.name, directory); err != nil {
		return driveErr(err)
	}
	delete(d.dirs[p], key)
	if directory {
		delete(d.dirs, e.id)
	}
	return 0
}
func (d *drive) Unlink(path string) int { return d.remove(path, false) }
func (d *drive) Rmdir(path string) int  { return d.remove(path, true) }

func (d *drive) Rename(oldpath, newpath string) int {
	if d.ro {
		return -fuse.EROFS
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p, old, err := d.parent(oldpath)
	if err != nil {
		return driveErr(err)
	}
	srcKey := strings.ToUpper(old)
	src, ok := d.dirs[p][srcKey]
	if !ok {
		return -fuse.ENOENT
	}
	q, name, err := d.parent(newpath)
	if err != nil {
		return driveErr(err)
	}
	key := strings.ToUpper(name)
	dst, exists := d.dirs[q][key]
	if exists && (p != q || srcKey != key) {
		if dst.id == src.id {
			return 0
		} // distinct hard links to the same file
		name = dst.name
	}
	if err = d.s.Rename(p, src.name, q, name, 0); err != nil {
		return driveErr(err)
	}
	if exists && dst.id != src.id {
		delete(d.dirs, dst.id)
	}
	delete(d.dirs[p], srcKey)
	d.dirs[q][key] = driveEntry{name, src.id}
	return 0
}

func (d *drive) Read(_ string, buff []byte, ofst int64, fh uint64) int {
	n, err := d.s.Read(fh, buff, ofst)
	if err != nil {
		return driveErr(err)
	}
	if n > 0 && !d.ro {
		d.s.MarkUsed(fh, false, true)
	}
	return n
}

func (d *drive) Write(_ string, buff []byte, ofst int64, fh uint64) int {
	if d.ro {
		return -fuse.EROFS
	}
	if err := d.s.Write(fh, buff, ofst); err != nil {
		return driveErr(err)
	}
	return len(buff)
}

func (d *drive) set(path string, fh uint64, c store.Changes) int {
	if d.ro {
		return -fuse.EROFS
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, err := d.inode(path, fh)
	if err != nil {
		return driveErr(err)
	}
	_, err = d.s.Setattr(id, c)
	return driveErr(err)
}
func (d *drive) Truncate(path string, size int64, fh uint64) int {
	return d.set(path, fh, store.Changes{Size: &size})
}
func (d *drive) Chmod(path string, mode uint32) int {
	mode = 0500 | mode&0200
	return d.set(path, 0, store.Changes{Mode: &mode})
}
func (d *drive) Utimens(path string, t []fuse.Timespec) int {
	a := time.Now().UnixNano()
	m := a
	if len(t) != 0 {
		if len(t) != 2 {
			return -fuse.EINVAL
		}
		a, m = t[0].Time().UnixNano(), t[1].Time().UnixNano()
	}
	return d.set(path, 0, store.Changes{Atime: &a, Mtime: &m})
}

// FUSE's zero-offset directory mode hands the complete snapshot to WinFsp,
// which manages the resume marker and "."/".." for Windows callers.
func (d *drive) Readdir(path string, fill func(string, *fuse.Stat_t, int64) bool, _ int64, fh uint64) int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, err := d.inode(path, fh)
	if err != nil {
		return driveErr(err)
	}
	var after uint64
	for {
		entries, err := d.s.List(id, after, 256)
		if err != nil {
			return driveErr(err)
		}
		for _, e := range entries {
			n, err := d.s.Stat(e.ID)
			if err != nil {
				return driveErr(err)
			}
			stat := driveStat(n, d.ro)
			if !fill(e.Name, &stat, 0) {
				return 0
			}
			after = e.Cookie
		}
		if len(entries) < 256 {
			return 0
		}
	}
}

func (d *drive) Release(_ string, fh uint64) int                { return driveErr(d.s.Drop(fh, true, 0)) }
func (d *drive) Releasedir(path string, fh uint64) int          { return d.Release(path, fh) }
func (d *drive) Flush(_ string, _ uint64) int                   { return 0 }
func (d *drive) Fsync(_ string, _ bool, _ uint64) int           { return driveErr(d.s.FlushAccess()) }
func (d *drive) Fsyncdir(path string, data bool, fh uint64) int { return d.Fsync(path, data, fh) }
