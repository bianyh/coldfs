//go:build linux || darwin

// Package mount exposes a store through the FUSE protocol. Kernel
// nodeids are stable, non-recycled SQLite inode numbers, never host paths.
package mount

import (
	"log"
	"math"
	"os"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/store"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

type FS struct {
	fuse.RawFileSystem
	s        *store.Store
	owner    fuse.Owner
	readonly bool
}

func New(s *store.Store, ro bool) *FS {
	return &FS{RawFileSystem: fuse.NewDefaultRawFileSystem(), s: s, readonly: ro, owner: fuse.Owner{Uid: ownerID(os.Geteuid()), Gid: ownerID(os.Getegid())}}
}
func ownerID(v int) uint32 {
	if v < 0 || int64(v) > math.MaxUint32 {
		return math.MaxUint32 // reserved uid/gid, never substitute root
	}
	return uint32(v)
}
func (f *FS) String() string { return "coldfs" }
func status(err error) fuse.Status {
	e := store.Errno(err)
	if e == syscall.ENODATA {
		return fuse.ENOATTR
	}
	if e > math.MaxInt32 {
		return fuse.EIO
	}
	if e == syscall.EIO {
		log.Printf("I/O failure: %v", err)
	}
	return fuse.Status(e)
}
func (f *FS) attr(n store.Node) fuse.Attr {
	// scanNode has already rejected negative sizes and allocations.
	a := fuse.Attr{Ino: n.ID, Size: uint64(max(n.Size, 0)), Blocks: (uint64(max(n.Allocated, 0)) + 511) / 512, Mode: n.Mode, Nlink: n.Nlink(), Owner: f.owner, Blksize: 4096}
	at, mt, ct := time.Unix(0, n.Atime), time.Unix(0, n.Mtime), time.Unix(0, n.Ctime)
	a.SetTimes(&at, &mt, &ct)
	return a
}

func (f *FS) entry(n store.Node, err error, open bool, out *fuse.EntryOut) fuse.Status {
	if err != nil {
		return status(err)
	}
	if err = f.s.Hold(n.ID, open, true); err != nil {
		return status(err)
	}
	out.NodeId = n.ID
	out.Generation = 1
	out.Attr = f.attr(n)
	out.SetEntryTimeout(time.Second)
	out.SetAttrTimeout(250 * time.Millisecond)
	return fuse.OK
}
func (f *FS) Lookup(_ <-chan struct{}, in *fuse.InHeader, name string, out *fuse.EntryOut) fuse.Status {
	n, e := f.s.Lookup(in.NodeId, name)
	return f.entry(n, e, false, out)
}
func (f *FS) Forget(id, count uint64) {
	if err := f.s.Drop(id, false, count); err != nil {
		log.Printf("forget inode %d: %v", id, err)
	}
}
func (f *FS) GetAttr(_ <-chan struct{}, in *fuse.GetAttrIn, out *fuse.AttrOut) fuse.Status {
	n, err := f.s.Stat(in.NodeId)
	if err != nil {
		return status(err)
	}
	out.Attr = f.attr(n)
	out.SetTimeout(250 * time.Millisecond)
	return fuse.OK
}
func (f *FS) SetAttr(_ <-chan struct{}, in *fuse.SetAttrIn, out *fuse.AttrOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	var ch store.Changes
	if uid, ok := in.GetUID(); ok && uid != f.owner.Uid {
		return fuse.EPERM
	}
	if gid, ok := in.GetGID(); ok && gid != f.owner.Gid {
		return fuse.EPERM
	}
	if mode, ok := in.GetMode(); ok {
		if mode&06000 != 0 {
			return fuse.EPERM
		}
		ch.Mode = &mode
	}
	if size, ok := in.GetSize(); ok {
		if size > store.MaxSize {
			return fuse.Status(syscall.EFBIG)
		}
		v := int64(size)
		ch.Size = &v
	}
	if t, ok := in.GetATime(); ok {
		v := t.UnixNano()
		ch.Atime = &v
	}
	if t, ok := in.GetMTime(); ok {
		v := t.UnixNano()
		ch.Mtime = &v
	}
	n, err := f.s.Setattr(in.NodeId, ch)
	if err != nil {
		return status(err)
	}
	out.Attr = f.attr(n)
	return fuse.OK
}

func (f *FS) Mknod(_ <-chan struct{}, in *fuse.MknodIn, name string, out *fuse.EntryOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	if in.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return fuse.Status(syscall.EOPNOTSUPP)
	}
	n, err := f.s.Create(in.NodeId, name, in.Mode, "")
	return f.entry(n, err, false, out)
}
func (f *FS) Mkdir(_ <-chan struct{}, in *fuse.MkdirIn, name string, out *fuse.EntryOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	n, err := f.s.Create(in.NodeId, name, in.Mode|syscall.S_IFDIR, "")
	return f.entry(n, err, false, out)
}
func (f *FS) Unlink(_ <-chan struct{}, in *fuse.InHeader, name string) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	return status(f.s.Remove(in.NodeId, name, false))
}
func (f *FS) Rmdir(_ <-chan struct{}, in *fuse.InHeader, name string) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	return status(f.s.Remove(in.NodeId, name, true))
}
func (f *FS) Rename(_ <-chan struct{}, in *fuse.RenameIn, from, to string) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	return status(f.s.Rename(in.NodeId, from, in.Newdir, to, in.Flags))
}
func (f *FS) Link(_ <-chan struct{}, in *fuse.LinkIn, name string, out *fuse.EntryOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	n, err := f.s.Link(in.NodeId, name, in.Oldnodeid)
	return f.entry(n, err, false, out)
}
func (f *FS) Symlink(_ <-chan struct{}, in *fuse.InHeader, target, name string, out *fuse.EntryOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	n, err := f.s.Create(in.NodeId, name, unix.S_IFLNK|0777, target)
	return f.entry(n, err, false, out)
}
func (f *FS) Readlink(_ <-chan struct{}, in *fuse.InHeader) ([]byte, fuse.Status) {
	val, err := f.s.Readlink(in.NodeId)
	return []byte(val), status(err)
}

func (f *FS) Create(_ <-chan struct{}, in *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	n, err := f.s.Create(in.NodeId, name, in.Mode|unix.S_IFREG, "")
	out.Fh = n.ID
	return f.entry(n, err, true, &out.EntryOut)
}
func (f *FS) Open(_ <-chan struct{}, in *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	if f.readonly && in.Flags&(unix.O_ACCMODE|unix.O_TRUNC) != 0 {
		return fuse.EROFS
	}
	if err := f.s.Hold(in.NodeId, true, false); err != nil {
		return status(err)
	}
	if in.Flags&unix.O_TRUNC != 0 {
		if _, err := f.s.Setattr(in.NodeId, store.Changes{Size: new(int64)}); err != nil {
			if dropErr := f.s.Drop(in.NodeId, true, 0); dropErr != nil {
				log.Printf("failed open, release inode %d: %v", in.NodeId, dropErr)
			}
			return status(err)
		}
	}
	if !f.readonly {
		f.s.MarkUsed(in.NodeId, true, false)
	}
	out.Fh = in.NodeId
	// This is the sole writer. Repacking immutable blocks does not change
	// contents. Keep kernel pages across opens for mmap and executable reuse.
	out.OpenFlags = fuse.FOPEN_KEEP_CACHE
	return fuse.OK
}
func (f *FS) Read(_ <-chan struct{}, in *fuse.ReadIn, buf []byte) (fuse.ReadResult, fuse.Status) {
	if in.Offset > store.MaxSize {
		return nil, fuse.Status(syscall.EFBIG)
	}
	n, err := f.s.Read(in.NodeId, buf, int64(in.Offset))
	if err != nil {
		return nil, status(err)
	}
	if !f.readonly {
		f.s.MarkUsed(in.NodeId, false, in.Flags&noAtime == 0)
	}
	return fuse.ReadResultData(buf[:n]), fuse.OK
}
func (f *FS) Write(_ <-chan struct{}, in *fuse.WriteIn, data []byte) (uint32, fuse.Status) {
	if f.readonly {
		return 0, fuse.EROFS
	}
	size := int64(len(data))
	if in.Offset > store.MaxSize || size > math.MaxUint32 {
		return 0, fuse.Status(syscall.EFBIG)
	}
	if err := f.s.Write(in.NodeId, data, int64(in.Offset)); err != nil {
		return 0, status(err)
	}
	return uint32(size), fuse.OK
}
func (f *FS) Lseek(_ <-chan struct{}, in *fuse.LseekIn, out *fuse.LseekOut) fuse.Status {
	if in.Offset > store.MaxSize {
		return fuse.Status(syscall.EFBIG)
	}
	var whence uint32
	switch in.Whence {
	case unix.SEEK_DATA:
		whence = store.SeekData
	case unix.SEEK_HOLE:
		whence = store.SeekHole
	default:
		return fuse.EINVAL
	}
	pos, err := f.s.Seek(in.NodeId, int64(in.Offset), whence)
	if err != nil {
		return status(err)
	}
	if pos < 0 || pos > store.MaxSize {
		return fuse.EIO
	}
	out.Offset = uint64(pos)
	return fuse.OK
}
func (f *FS) Release(_ <-chan struct{}, in *fuse.ReleaseIn) {
	if err := f.s.Drop(in.NodeId, true, 0); err != nil {
		log.Printf("release inode %d: %v", in.NodeId, err)
	}
}

// All writes and directory operations already commit with synchronous=FULL.
// fsync additionally drains buffered access accounting.
func (f *FS) Flush(_ <-chan struct{}, _ *fuse.FlushIn) fuse.Status { return fuse.OK }
func (f *FS) Fsync(_ <-chan struct{}, _ *fuse.FsyncIn) fuse.Status { return status(f.s.FlushAccess()) }
func (f *FS) FsyncDir(_ <-chan struct{}, _ *fuse.FsyncIn) fuse.Status {
	return status(f.s.FlushAccess())
}

func (f *FS) OpenDir(_ <-chan struct{}, in *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	out.Fh = in.NodeId
	return status(f.s.Hold(in.NodeId, true, false))
}
func (f *FS) ReleaseDir(in *fuse.ReleaseIn) { f.Release(nil, in) }
func (f *FS) ReadDir(_ <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	if in.Offset == 0 && !out.AddDirEntry(fuse.DirEntry{Ino: in.NodeId, Mode: unix.S_IFDIR, Name: ".", Off: 1}) {
		return fuse.OK
	}
	if in.Offset < 2 {
		parent, err := f.s.Parent(in.NodeId)
		if err != nil {
			parent = in.NodeId
		}
		if !out.AddDirEntry(fuse.DirEntry{Ino: parent, Mode: unix.S_IFDIR, Name: "..", Off: 2}) {
			return fuse.OK
		}
	}
	var after uint64
	if in.Offset > 2 {
		after = in.Offset - 2
	}
	for {
		list, err := f.s.List(in.NodeId, after, 256)
		if err != nil {
			return status(err)
		}
		for _, entry := range list {
			if !out.AddDirEntry(fuse.DirEntry{Ino: entry.ID, Mode: entry.Mode, Name: entry.Name, Off: entry.Cookie + 2}) {
				return fuse.OK
			}
			after = entry.Cookie
		}
		if len(list) < 256 {
			return fuse.OK
		}
	}
}

func attrResult(data, dest []byte, err error) (uint32, fuse.Status) {
	if err != nil {
		return 0, status(err)
	}
	size := int64(len(data))
	if size > math.MaxUint32 {
		return 0, fuse.Status(syscall.E2BIG)
	}
	n := uint32(size)
	if len(dest) == 0 {
		return n, fuse.OK
	}
	if len(dest) < len(data) {
		return n, fuse.ERANGE
	}
	copy(dest, data)
	return n, fuse.OK
}
func (f *FS) GetXAttr(_ <-chan struct{}, in *fuse.InHeader, name string, dest []byte) (uint32, fuse.Status) {
	data, err := f.s.GetXattr(in.NodeId, name)
	return attrResult(data, dest, err)
}
func (f *FS) ListXAttr(_ <-chan struct{}, in *fuse.InHeader, dest []byte) (uint32, fuse.Status) {
	names, err := f.s.ListXattr(in.NodeId)
	var data []byte
	for _, name := range names {
		data = append(data, name...)
		data = append(data, 0)
	}
	return attrResult(data, dest, err)
}
func (f *FS) SetXAttr(_ <-chan struct{}, in *fuse.SetXAttrIn, name string, data []byte) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	var flags uint32
	switch in.Flags {
	case 0:
	case unix.XATTR_CREATE:
		flags = store.XattrCreate
	case unix.XATTR_REPLACE:
		flags = store.XattrReplace
	default:
		return fuse.EINVAL
	}
	return status(f.s.SetXattr(in.NodeId, name, data, flags, false))
}
func (f *FS) RemoveXAttr(_ <-chan struct{}, in *fuse.InHeader, name string) fuse.Status {
	if f.readonly {
		return fuse.EROFS
	}
	return status(f.s.SetXattr(in.NodeId, name, nil, 0, true))
}

func (f *FS) StatFs(_ <-chan struct{}, _ *fuse.InHeader, out *fuse.StatfsOut) fuse.Status {
	var st syscall.Statfs_t
	if err := syscall.Statfs(f.s.Dir, &st); err != nil {
		return status(err)
	}
	out.FromStatfsT(&st)
	out.NameLen = 255
	return fuse.OK
}
