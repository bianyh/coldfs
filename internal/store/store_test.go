package store

import (
	"bytes"
	"database/sql"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fresh(t testing.TB) *Store {
	t.Helper()
	d := filepath.Join(t.TempDir(), "private? #库")
	must(t, Init(d))
	s, err := Open(d, 3*BlockSize)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}
func file(t testing.TB, s *Store, name string) uint64 {
	t.Helper()
	n, err := s.Create(Root, name, unix.S_IFREG|0640, "")
	must(t, err)
	return n.ID
}
func content(t testing.TB, s *Store, id uint64, expect []byte) {
	t.Helper()
	n, err := s.Stat(id)
	must(t, err)
	if n.Size != int64(len(expect)) {
		t.Fatalf("size=%d want=%d", n.Size, len(expect))
	}
	got := bytes.Repeat([]byte{0x55}, len(expect)+1)
	count, err := s.Read(id, got, 0)
	must(t, err)
	if count != len(expect) || !bytes.Equal(expect, got[:count]) {
		t.Fatalf("read differs, count=%d size=%d", count, len(expect))
	}
}

func TestStoreLock(t *testing.T) {
	s := fresh(t)
	if _, err := Open(s.Dir, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("second open: %v", err)
	}
	v, err := Inspect(s.Dir)
	must(t, err)
	defer v.Close()
	if _, err = v.Create(Root, "x", unix.S_IFREG, ""); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("write on inspect: %v", err)
	}
}

func TestRandomWritesAndTruncates(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "a")
	r := rand.New(rand.NewPCG(33, 71))
	var ref []byte
	for i := range 150 {
		off := r.IntN(5 * BlockSize)
		if i%5 == 0 {
			length := int64(off)
			_, err := s.Setattr(id, Changes{Size: &length})
			must(t, err)
			ref = append(ref[:min(off, len(ref))], make([]byte, max(0, off-len(ref)))...)
		} else {
			p := bytes.Repeat([]byte{byte(i % 17)}, r.IntN(BlockSize+1024)+1)
			must(t, s.Write(id, p, int64(off)))
			ref = append(ref, make([]byte, max(0, off+len(p)-len(ref)))...)
			copy(ref[off:], p)
		}
		content(t, s, id, ref)
	}
}

func TestSharingAndOpenUnlink(t *testing.T) {
	s := fresh(t)
	a, b := file(t, s, "a"), file(t, s, "b")
	data := bytes.Repeat([]byte("a"), 2*BlockSize)
	for _, id := range []uint64{a, b} {
		must(t, s.Write(id, data, 0))
	}
	var count, refs int
	must(t, s.db.QueryRow("SELECT count(*),sum(refs) FROM objects").Scan(&count, &refs))
	if count != 1 || refs != 4 {
		t.Fatalf("objects=%d refs=%d", count, refs)
	}
	n, err := s.Link(Root, "c", a)
	must(t, err)
	if n.Links != 2 {
		t.Fatal(n)
	}
	must(t, s.Hold(b, true, true))
	must(t, s.Rename(Root, "a", Root, "b", 0))
	must(t, s.Write(a, []byte("z"), 0))
	content(t, s, b, data)
	n, err = s.Resolve("c")
	must(t, err)
	data[0] = 'z'
	content(t, s, n.ID, data)
	must(t, s.Drop(b, false, 1))
	must(t, s.Drop(b, true, 0))
	must(t, s.Reap(t.Context()))
	if _, err = s.Stat(b); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestDirectoryMoves(t *testing.T) {
	s := fresh(t)
	a, err := s.Create(Root, "a", unix.S_IFDIR|0755, "")
	must(t, err)
	_, err = s.Create(a.ID, "inside", unix.S_IFDIR|0700, "")
	must(t, err)
	if err = s.Rename(Root, "a", a.ID, "b", 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatal(err)
	}
	b := file(t, s, "b")
	if err = s.Rename(Root, "b", Root, "a", unix.RENAME_NOREPLACE); !errors.Is(err, syscall.EEXIST) {
		t.Fatal(err)
	}
	must(t, s.Rename(Root, "a", Root, "b", unix.RENAME_EXCHANGE))
	n, err := s.Resolve("/b/inside")
	must(t, err)
	if !n.IsDir() {
		t.Fatal(n)
	}
	n, err = s.Resolve("a")
	must(t, err)
	if n.ID != b {
		t.Fatal(n)
	}
	if err = s.Remove(Root, "b", true); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatal(err)
	}
}

func TestConcurrentWrites(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "race")
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if err := s.Write(id, []byte{byte(i + 1)}, int64(i)); err != nil {
				t.Error(err)
			}
			if _, err := s.Read(id, make([]byte, 32), 0); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	want := make([]byte, 32)
	for i := range want {
		want[i] = byte(i + 1)
	}
	content(t, s, id, want)
}

func TestTransactionRollback(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "full")
	must(t, s.Write(id, []byte("initial"), 0))
	_, err := s.db.Exec("CREATE TRIGGER fault BEFORE INSERT ON blocks WHEN new.idx=1 BEGIN SELECT RAISE(ABORT,'simulated full'); END")
	must(t, err)
	if err = s.Write(id, bytes.Repeat([]byte{1}, 2*BlockSize), 0); err == nil {
		t.Fatal("injected failure was ignored")
	}
	content(t, s, id, []byte("initial"))
}
