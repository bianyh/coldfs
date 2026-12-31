//go:build windows || (linux && testdrive)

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
	"github.com/winfsp/cgofuse/fuse"
)

func driveTestStore(t *testing.T) *store.Store {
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
	return s
}

func TestDriveCaseAndOpenHandles(t *testing.T) {
	s := driveTestStore(t)
	d, err := newDrive(t.Context(), s, false)
	if err != nil {
		t.Fatal(err)
	}
	if v := d.Mkdir("/Data", 0700); v != 0 {
		t.Fatal(v)
	}
	for _, name := range []string{"/Data/..", "/data/./bad", "/DATA/bad.", "/dAta/AUX.txt", "/Data/n:s", "/Data//name", "/Data/file\\sub", "/Data/hide/../bad"} {
		if e, _ := d.Create(name, 0, 0666); e >= 0 {
			t.Fatalf("created %q", name)
		}
	}
	e, h := d.Create("/data/报告-Foo", 0, 0600)
	if e != 0 || h == 0 {
		t.Fatal(e, h)
	}
	if e, _ = d.Create("/DATA/报告-foo", 0, 0600); e != -fuse.EEXIST {
		t.Fatal("duplicate alias", e)
	}
	if e, name := d.Getpath("/DATA/报告-foo", 0); e != 0 || name != "/Data/报告-Foo" {
		t.Fatal(e, name)
	}
	want := bytes.Repeat([]byte("reference"), 23000)
	if e = d.Write("", want, 0, h); e != len(want) {
		t.Fatal(e)
	}
	if e = d.Rename("/DATA/报告-foo", "/data/报告-FOO"); e != 0 {
		t.Fatal(e)
	}
	if e, target := d.Getpath("/data/报告-foo", 0); e != 0 || target != "/Data/报告-FOO" {
		t.Fatal(e, target)
	}
	if e = d.Rename("/data", "/DATA/subdir"); e >= 0 {
		t.Error("moved directory inside itself")
	}
	if e = d.Rename("/data", "/Dir"); e != 0 {
		t.Fatal(e)
	}
	e, h2 := d.Open("/dir/报告-foo", fuse.O_RDONLY)
	if e != 0 || h != h2 {
		t.Fatal(e, h, h2)
	}
	e, newHandle := d.Create("/dir/tmp", 0, 0600)
	if e != 0 {
		t.Fatal(e)
	}
	if e = d.Rename("/DIR/tmp", "/dir/报告-FOO"); e != 0 {
		t.Fatal(e)
	}
	if e = d.Release("", h); e != 0 {
		t.Fatal(e)
	}
	if e = d.Release("", newHandle); e != 0 {
		t.Fatal(e)
	}
	if err = s.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, len(want))
	if e = d.Read("", dst, 0, h2); e != len(want) || !bytes.Equal(dst, want) {
		t.Fatalf("old handle %d read %d", h2, e)
	}
	if e = d.Release("", h2); e != 0 {
		t.Fatal(e)
	}
	if err = s.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(h2); err == nil {
		t.Fatal("unlinked inode leaked")
	}
	var st fuse.Stat_t
	if e = d.Getattr("/dir/报告-foo", &st, 0); e != 0 || st.Ino != newHandle || st.Size != 0 {
		t.Fatal(e, st)
	}
	if e = d.Rmdir("/dir"); e != -fuse.ENOTEMPTY {
		t.Fatal(e)
	}
	if e = d.Unlink("/dir/报告-foo"); e != 0 {
		t.Fatal(e)
	}
	if e = d.Rmdir("/dir"); e != 0 {
		t.Fatal(e)
	}
	if _, err = s.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestDrivePreflight(t *testing.T) {
	s := driveTestStore(t)
	for _, name := range []string{"FOO", "foo"} {
		if _, err := s.Create(store.Root, name, syscall.S_IFREG|0700, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := newDrive(t.Context(), s, false); err == nil {
		t.Fatal("case collision accepted")
	}
	if err := s.Remove(store.Root, "FOO", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(store.Root, "link", syscall.S_IFLNK|0777, "foo"); err != nil {
		t.Fatal(err)
	}
	if _, err := newDrive(t.Context(), s, false); err == nil {
		t.Fatal("unsupported link accepted")
	}
}

func TestDriveReadOnly(t *testing.T) {
	s := driveTestStore(t)
	n, err := s.Create(store.Root, "File", syscall.S_IFREG|0700, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Write(n.ID, []byte("test"), 0); err != nil {
		t.Fatal(err)
	}
	d, err := newDrive(t.Context(), s, true)
	if err != nil {
		t.Fatal(err)
	}
	e, h := d.Open("/FILE", fuse.O_RDONLY)
	if e != 0 {
		t.Fatal(e)
	}
	var st fuse.Stat_t
	if e = d.Getattr("", &st, h); e != 0 || st.Mode&0222 != 0 {
		t.Fatal(e, st)
	}
	if e, _ = d.Open("/File", fuse.O_TRUNC); e != -fuse.EROFS {
		t.Fatal(e)
	}
	if e, _ = d.Create("/f", 0, 0600); e != -fuse.EROFS {
		t.Fatal(e)
	}
	for _, status := range []int{d.Write("", []byte("X"), 1, h), d.Truncate("", 0, h), d.Mkdir("/new", 0700), d.Rename("/File", "/x"), d.Unlink("/File"), d.Chmod("/File", 0600), d.Utimens("/File", nil)} {
		if status != -fuse.EROFS {
			t.Errorf("read-only result %d", status)
		}
	}
	if d.Release("", h) != 0 {
		t.Fatal("release failed")
	}
	if err = s.FlushAccess(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Stat(n.ID); err != nil || got.Hits != 0 || got.Size != 4 {
		t.Fatal(err, got)
	}
}

func TestDriveConcurrencyAndRuntime(t *testing.T) {
	s := driveTestStore(t)
	d, err := newDrive(t.Context(), s, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	wait := startWorkers(ctx, s, Options{NoScan: true, Policy: store.DefaultPolicy()})
	defer func() { cancel(); wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if h := Runtime(s.Dir); h != nil && h.PID == os.Getpid() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no status report")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			path := "/Item" + string(rune('A'+i))
			e, h := d.Create(path, 0, 0700)
			if e != 0 {
				t.Error(e)
				return
			}
			if d.Write("", []byte("test"), 0, h) != 4 || d.Truncate("", 9, h) != 0 || d.Fsync("", true, h) != 0 {
				t.Error("write or sync")
			}
			if d.Release("", h) != 0 {
				t.Error("release")
			}
			if e := d.Rename(path, path+".dat"); e != 0 {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	e, h := d.Opendir("/")
	if e != 0 {
		t.Fatal(e)
	}
	count := 0
	if e = d.Readdir("/", func(name string, st *fuse.Stat_t, _ int64) bool {
		if st.Size != 9 || filepath.Ext(name) != ".dat" {
			t.Error(name, st)
		}
		count++
		return true
	}, 0, h); e != 0 || count != 10 {
		t.Fatal(e, count)
	}
	if d.Releasedir("/", h) != 0 {
		t.Fatal("release dir")
	}
}
