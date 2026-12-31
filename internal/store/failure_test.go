package store

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSQLiteFull(t *testing.T) {
	s := fresh(t)
	s.db.SetMaxOpenConns(1)
	id := file(t, s, "keep")
	must(t, s.Write(id, []byte("keep"), 0))
	var pages int
	must(t, s.db.QueryRow("PRAGMA page_count").Scan(&pages))
	_, err := s.db.Exec("PRAGMA max_page_count=1")
	must(t, err)
	payload := make([]byte, BlockSize*4)
	rand.Read(payload)
	err = s.Write(id, payload, 0)
	if Errno(err) != syscall.ENOSPC {
		t.Fatalf("max_page_count=%d, error=%v", pages, err)
	}
	content(t, s, id, []byte("keep"))
	_, err = s.Check(t.Context())
	must(t, err)
}

func TestProtectionAndReserve(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "a")
	data := bytes.Repeat([]byte{7}, BlockSize)
	must(t, s.Write(id, data, 0))
	p := immediate()
	p.ReserveMiB = MaxSize >> 20
	if _, err := s.Scan(t.Context(), p, ScanOptions{}); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	content(t, s, id, data)
	if err := s.Export(t.Context(), filepath.Join(s.Dir, "danger")); err == nil {
		t.Fatal("nested export was allowed")
	}
	if err := os.Link(filepath.Join(s.Dir, dbName), filepath.Join(t.TempDir(), "extra")); err != nil {
		t.Fatal(err)
	}
	if other, err := Inspect(s.Dir); err == nil {
		other.Close()
		t.Fatal("hardlinked database allowed")
	}
}

func TestOldColdNewWarm(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "a")
	data := bytes.Repeat([]byte{11}, BlockSize)
	must(t, s.Write(id, data, 0))
	p := DefaultPolicy()
	p.MinKiB = 1
	p.ReserveMiB = 0
	if r := scan(t, s, p); r.Candidates != 0 {
		t.Fatal(r)
	}
	old := time.Now().Add(-100 * day).UnixNano()
	_, err := s.db.Exec("UPDATE nodes SET last_use=?,mtime=? WHERE ino=?", old, old, id)
	must(t, err)
	if r := scan(t, s, p); r.Compressed != 1 {
		t.Fatal(r)
	}
	for range p.HotOpens {
		s.MarkUsed(id, true, true)
	}
	if r := scan(t, s, p); r.Promoted != 1 {
		t.Fatal(r)
	}
	content(t, s, id, data)
}
func TestParallelScanAndWrite(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "data")
	data := make([]byte, BlockSize*5)
	for i := range data {
		data[i] = byte(i/BlockSize + 1)
	}
	must(t, s.Write(id, data, 0))
	done := make(chan error)
	go func() {
		for range 10 {
			if _, err := s.Scan(t.Context(), immediate(), ScanOptions{}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := range 50 {
		pos := i * 9973
		must(t, s.Write(id, []byte{byte(i)}, int64(pos)))
		data[pos] = byte(i)
	}
	must(t, <-done)
	content(t, s, id, data)
	_, err := s.Check(t.Context())
	must(t, err)
}

func TestResumeCommittedPrefix(t *testing.T) {
	s := fresh(t)
	root := t.TempDir()
	name := filepath.Join(root, "big")
	data := bytes.Repeat([]byte("important"), 600000)
	must(t, os.WriteFile(name, data, 0600))
	_, err := s.db.Exec("CREATE TRIGGER fault BEFORE INSERT ON blocks WHEN new.idx=17 BEGIN SELECT RAISE(ABORT,'injected after checkpoint'); END")
	must(t, err)
	opt := ImportOptions{Policy: immediate(), Compress: true}
	if err = s.Import(t.Context(), root, opt); err == nil {
		t.Fatal("missing injected failure")
	}
	if !errors.Is(s.Ready(), ErrIncomplete) {
		t.Fatal("incomplete database accessible")
	}
	node, err := s.Resolve("big")
	must(t, err)
	if node.Size != 2<<20 {
		t.Fatalf("unexpected committed prefix %d", node.Size)
	}
	_, err = s.db.Exec("DROP TRIGGER fault")
	must(t, err)
	opt.Resume = true
	must(t, s.Import(t.Context(), root, opt))
	_, err = s.Check(t.Context())
	must(t, err)
	_, err = s.Compare(t.Context(), root)
	must(t, err)
}

func TestReapRejectsInconsistentLinkCount(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "keep")
	// More than two GC batches must survive the failed reclamation.
	data := bytes.Repeat([]byte{7}, 70*BlockSize)
	must(t, s.Write(id, data, 0))
	_, err := s.db.Exec("UPDATE nodes SET links=0 WHERE ino=?", id)
	must(t, err)
	if err = s.Reap(t.Context()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("reclaimed a named inode: %v", err)
	}
	content(t, s, id, data)
	var blocks int
	must(t, s.db.QueryRow("SELECT count(*) FROM blocks WHERE ino=?", id).Scan(&blocks))
	if blocks != 70 {
		t.Fatalf("expected 70 intact blocks, got %d", blocks)
	}
}

func TestReclamationDoesNotDeleteOpenOrSharedData(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "large")
	other := file(t, s, "other")
	block := bytes.Repeat([]byte{'a'}, BlockSize)
	must(t, s.Write(id, bytes.Repeat(block, 70), 0))
	must(t, s.Write(other, block, 0))
	must(t, s.Hold(id, true, false))
	must(t, s.Remove(Root, "large", false))
	must(t, s.Reap(t.Context()))
	n, err := s.Stat(id)
	must(t, err)
	if n.Size != 70*BlockSize {
		t.Fatal(n)
	}
	must(t, s.Drop(id, true, 0))
	if err = s.Hold(id, true, false); !errors.Is(err, syscall.ENOENT) {
		t.Fatal(err)
	}
	must(t, s.Reap(t.Context()))
	content(t, s, other, block)
	stats, err := s.Stats()
	must(t, err)
	if stats.Objects != 1 || stats.Orphans != 0 || stats.Blocks != 1 {
		t.Fatal(stats)
	}
	_, err = s.Check(t.Context())
	must(t, err)
}

func TestWarmCacheDoesNotMaskCorruptStorage(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		s := fresh(t)
		source := t.TempDir()
		data := bytes.Repeat([]byte("ok"), BlockSize/2)
		must(t, os.WriteFile(filepath.Join(source, "data"), data, 0600))
		must(t, s.Import(t.Context(), source, ImportOptions{Policy: immediate(), Compress: compressed}))
		node, err := s.Resolve("data")
		must(t, err)
		content(t, s, node.ID, data)
		content(t, s, node.ID, data)
		hits, misses, used := s.CacheUsage()
		if hits != 1 || misses != 1 || used == 0 {
			t.Fatalf("unexpected cache state: %d hits, %d misses, %d bytes", hits, misses, used)
		}
		_, err = s.db.Exec("UPDATE objects SET payload=zeroblob(length(payload))")
		must(t, err)
		if r, err := s.Compare(t.Context(), source); err == nil || r.Problems != 1 {
			t.Fatalf("verify accepted corrupt storage: %+v %v", r, err)
		}
		if _, err = s.Check(t.Context()); !errors.Is(err, ErrCorrupt) {
			t.Fatal(err)
		}
		if err = s.Write(node.ID, []byte{1}, 4); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("modified corrupt block: %v", err)
		}
	}
}
