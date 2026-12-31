//go:build linux || darwin

package mount

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bianyh/coldfs/internal/store"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

func fsForTest(t *testing.T) *FS {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store")
	if err := store.Init(path); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return New(s, false)
}
func ok(t *testing.T, code fuse.Status) {
	t.Helper()
	if code != fuse.OK {
		t.Fatal(code)
	}
}
func header(id uint64) fuse.InHeader { return fuse.InHeader{NodeId: id} }
func create(t *testing.T, f *FS, name string) fuse.InHeader {
	t.Helper()
	var out fuse.CreateOut
	ok(t, f.Create(nil, &fuse.CreateIn{InHeader: header(1), Mode: 0644}, name, &out))
	if out.Attr.Size != 0 || out.Attr.Mode != unix.S_IFREG|0644 || out.NodeId == 0 || out.NodeId != out.Fh {
		t.Fatal(out)
	}
	return header(out.NodeId)
}

func TestKernelReferences(t *testing.T) {
	f := fsForTest(t)
	root := header(1)
	h := create(t, f, "abc")
	var entry fuse.EntryOut
	ok(t, f.Lookup(nil, &root, "abc", &entry))
	if entry.Ino != h.NodeId || entry.Nlink != 1 {
		t.Fatal(entry)
	}
	ok(t, f.Open(nil, &fuse.OpenIn{InHeader: h}, &fuse.OpenOut{}))
	n, st := f.Write(nil, &fuse.WriteIn{InHeader: h}, []byte("contents"))
	ok(t, st)
	if n != 8 {
		t.Fatal(n)
	}
	ok(t, f.Link(nil, &fuse.LinkIn{InHeader: root, Oldnodeid: h.NodeId}, "alias", &entry))
	if entry.Nlink != 2 {
		t.Fatal(entry)
	}
	ok(t, f.Unlink(nil, &root, "abc"))
	ok(t, f.Unlink(nil, &root, "alias"))
	f.Forget(h.NodeId, 3)
	f.Release(nil, &fuse.ReleaseIn{InHeader: h})
	data, st := f.Read(nil, &fuse.ReadIn{InHeader: h, Offset: 2}, make([]byte, 8))
	ok(t, st)
	p, st := data.Bytes(nil)
	ok(t, st)
	if string(p) != "ntents" {
		t.Fatal(string(p))
	}
	data.Done()
	var attr fuse.AttrOut
	ok(t, f.GetAttr(nil, &fuse.GetAttrIn{InHeader: h}, &attr))
	if attr.Nlink != 0 {
		t.Fatal(attr)
	}
	f.Release(nil, &fuse.ReleaseIn{InHeader: h})
	if err := f.s.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.GetAttr(nil, &fuse.GetAttrIn{InHeader: h}, &attr); got != fuse.ENOENT {
		t.Fatal(got)
	}
}

func TestDirectoriesAndAttrs(t *testing.T) {
	f := fsForTest(t)
	root := header(1)
	var entry fuse.EntryOut
	ok(t, f.Mkdir(nil, &fuse.MkdirIn{InHeader: root, Mode: 0700}, "sub", &entry))
	d := header(entry.NodeId)
	ok(t, f.OpenDir(nil, &fuse.OpenIn{InHeader: d}, &fuse.OpenOut{}))
	ok(t, f.Symlink(nil, &d, "../file", "rel", &entry))
	l := header(entry.NodeId)
	target, st := f.Readlink(nil, &l)
	ok(t, st)
	if string(target) != "../file" {
		t.Fatal(target)
	}
	buf := make([]byte, 2048)
	list := fuse.NewDirEntryList(buf, 0)
	ok(t, f.ReadDir(nil, &fuse.ReadIn{InHeader: d}, list))
	if !bytes.Contains(buf, []byte("rel")) {
		t.Fatal(buf[:100])
	}
	if f.Rmdir(nil, &root, "sub") != fuse.Status(syscall.ENOTEMPTY) {
		t.Fatal("removed populated directory")
	}
	ok(t, f.Rename(nil, &fuse.RenameIn{InHeader: d, Newdir: 1}, "rel", "link"))
	ok(t, f.Rmdir(nil, &root, "sub"))
	f.ReleaseDir(&fuse.ReleaseIn{InHeader: d})
	f.Forget(d.NodeId, 1)
	h := create(t, f, "file")
	const a = "user.test"
	ok(t, f.SetXAttr(nil, &fuse.SetXAttrIn{InHeader: h, Flags: unix.XATTR_CREATE}, a, []byte("data")))
	if st := f.SetXAttr(nil, &fuse.SetXAttrIn{InHeader: h}, "security.capability", nil); st != fuse.Status(syscall.EOPNOTSUPP) {
		t.Fatal(st)
	}
	if n, st := f.GetXAttr(nil, &h, a, nil); n != 4 || st != fuse.OK {
		t.Fatal(n, st)
	}
	if _, st := f.GetXAttr(nil, &h, a, buf[:2]); st != fuse.ERANGE {
		t.Fatal(st)
	}
	n, st := f.ListXAttr(nil, &h, buf)
	ok(t, st)
	if string(buf[:n]) != a+"\x00" {
		t.Fatal(buf[:n])
	}
	ok(t, f.RemoveXAttr(nil, &h, a))
	if _, st = f.GetXAttr(nil, &h, a, buf); st != fuse.ENOATTR {
		t.Fatal(st)
	}
	req := fuse.SetAttrIn{}
	req.InHeader = h
	req.Valid = fuse.FATTR_MODE | fuse.FATTR_SIZE | fuse.FATTR_MTIME
	req.Mode = 0600
	req.Size = 9
	req.Mtime = 123
	var attr fuse.AttrOut
	ok(t, f.SetAttr(nil, &req, &attr))
	if attr.Mtime != 123 || attr.Size != 9 || attr.Mode&0777 != 0600 {
		t.Fatal(attr)
	}
	req.Mode = 04755
	if f.SetAttr(nil, &req, &attr) != fuse.EPERM {
		t.Fatal("setuid was allowed")
	}
	ro := New(f.s, true)
	if ro.Unlink(nil, &root, "file") != fuse.EROFS || ro.Open(nil, &fuse.OpenIn{InHeader: h, Flags: unix.O_RDWR}, &fuse.OpenOut{}) != fuse.EROFS {
		t.Fatal("read-only protection")
	}
	ok(t, f.Fsync(nil, &fuse.FsyncIn{InHeader: h}))
	ok(t, f.StatFs(nil, &root, &fuse.StatfsOut{}))
}

func TestScanWhileOpenAndReport(t *testing.T) {
	f := fsForTest(t)
	h := create(t, f, "fixture")
	_, st := f.Write(nil, &fuse.WriteIn{InHeader: h}, bytes.Repeat([]byte("a"), store.BlockSize))
	ok(t, st)
	p := store.DefaultPolicy()
	p.Tiers = []store.Tier{{Days: 0, Level: 3}}
	p.MinKiB = 1
	p.ReserveMiB = 0
	svc := &service{s: f.s, policy: p, health: Health{PID: os.Getpid()}}
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	wg.Go(func() { svc.report(ctx) })
	defer func() { cancel(); wg.Wait() }()
	deadline := time.Now().Add(time.Second)
	for Runtime(f.s.Dir) == nil {
		if time.Now().After(deadline) {
			t.Fatal("runtime report unavailable")
		}
		time.Sleep(time.Millisecond)
	}
	for i := range 12 {
		wg.Go(func() {
			res, st := f.Read(nil, &fuse.ReadIn{InHeader: h, Offset: uint64(i)}, make([]byte, 1024))
			if st != fuse.OK || res.Size() != 1024 {
				t.Errorf("read: %v", st)
				return
			}
			res.Done()
		})
	}
	r, err := f.s.Scan(ctx, p, store.ScanOptions{})
	if err != nil || r.Candidates != 0 {
		t.Fatal(err, r)
	}
}

func TestMountGuards(t *testing.T) {
	f := fsForTest(t)
	if _, err := View(f.s.Dir, f.s.Dir); err == nil {
		t.Fatal("nested view")
	}
	view := t.TempDir()
	if _, err := View(f.s.Dir, view); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(view, "x"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := View(f.s.Dir, view); err == nil {
		t.Fatal("non-empty view")
	}
}

func TestRejectRequestOffsetOverflow(t *testing.T) {
	f := fsForTest(t)
	in := create(t, f, "valid")
	for _, off := range []uint64{store.MaxSize + 1, 1 << 63, ^uint64(0)} {
		large := fuse.Status(syscall.EFBIG)
		if _, rc := f.Read(nil, &fuse.ReadIn{InHeader: in, Offset: off}, make([]byte, 1)); rc != large {
			t.Fatal(off, rc)
		}
		if _, rc := f.Write(nil, &fuse.WriteIn{InHeader: in, Offset: off}, []byte{1}); rc != large {
			t.Fatal(off, rc)
		}
		if rc := f.Lseek(nil, &fuse.LseekIn{InHeader: in, Offset: off, Whence: unix.SEEK_HOLE}, &fuse.LseekOut{}); rc != large {
			t.Fatal(off, rc)
		}
	}
	if n, err := f.s.Stat(in.NodeId); err != nil || n.Size != 0 {
		t.Fatal(n, err)
	}
	f.Release(nil, &fuse.ReleaseIn{InHeader: in})
	f.Forget(in.NodeId, 1)
}
