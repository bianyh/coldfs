package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"
)

func immediate() Policy {
	p := DefaultPolicy()
	p.MinKiB = 0
	p.ReserveMiB = 0
	p.MiBPerSecond = 0
	p.Tiers = []Tier{{0, 6}}
	return p
}
func scan(t *testing.T, s *Store, p Policy) ScanReport {
	t.Helper()
	r, err := s.Scan(t.Context(), p, ScanOptions{})
	must(t, err)
	return r
}

func TestTierSelection(t *testing.T) {
	p := DefaultPolicy()
	now := time.Now().UnixNano()
	for _, test := range []struct{ age, used, target int }{{1, 10, -1}, {7, 10, 1}, {20, 85, 6}, {31, 10, 6}, {100, 12, 12}, {23, 95, 12}} {
		n := Node{Size: 5 << 20, LastUse: now - int64(test.age)*int64(day)}
		if got := p.tier(n, now, test.used); got != test.target {
			t.Errorf("%+v got %d", test, got)
		}
	}
	for _, config := range []string{`{"unknown":42}`, `{"tiers":[]}`, `{"min_kib":-1}`, `{"interval_seconds":0}`, `{"tiers":[{"days":0,"level":25}]}`, `{} {}`} {
		if _, err := LoadPolicy(strings.NewReader(config)); err == nil {
			t.Errorf("accepted %s", config)
		}
	}
}
func TestColdWriteAndHeat(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "log")
	p := immediate()
	data := append(bytes.Repeat([]byte("a"), BlockSize), bytes.Repeat([]byte("b"), BlockSize+100)...)
	must(t, s.Write(id, data, 0))
	dry, err := s.Scan(t.Context(), p, ScanOptions{DryRun: true})
	must(t, err)
	if dry.Candidates != 3 || dry.Compressed != 0 {
		t.Fatal(dry)
	}
	if r := scan(t, s, p); r.Compressed != 3 || r.Saved < BlockSize {
		t.Fatal(r)
	}
	buf := make([]byte, 31)
	for range 2 {
		n, err := s.Read(id, buf, BlockSize-7)
		must(t, err)
		if n != 31 || !bytes.Equal(data[BlockSize-7:BlockSize-7+31], buf) {
			t.Fatal(n, buf)
		}
	}
	if s.cache.hits == 0 {
		t.Fatal("no cache hits")
	}
	must(t, s.Write(id, []byte("Z"), 5))
	data[5] = 'Z'
	content(t, s, id, data)
	var n int
	must(t, s.db.QueryRow("SELECT count(*) FROM objects WHERE codec>0").Scan(&n))
	if n != 2 {
		t.Fatal("write modified unrelated compressed blocks", n)
	}
	for range p.HotOpens {
		s.MarkUsed(id, true, true)
	}
	if r := scan(t, s, p); r.Promoted != 2 {
		t.Fatal(r)
	}
	content(t, s, id, data)
}
func TestSkippedAndRaced(t *testing.T) {
	s := fresh(t)
	p := immediate()
	a, b := file(t, s, "normal"), file(t, s, "active.db")
	raw := bytes.Repeat([]byte("abc"), 9000)
	must(t, s.Write(a, raw, 0))
	must(t, s.Write(b, raw, 0))
	if r := scan(t, s, p); r.Candidates != 0 {
		t.Fatal(r)
	}
	must(t, s.Remove(Root, "active.db", false))
	must(t, s.Hold(a, true, false))
	if r := scan(t, s, p); r.Candidates != 0 {
		t.Fatal(r)
	}
	must(t, s.Drop(a, true, 0))
	r, err := s.Scan(t.Context(), p, ScanOptions{Progress: func(Progress) { must(t, s.Write(a, []byte("X"), 1)) }})
	must(t, err)
	if r.Raced != 1 {
		t.Fatal(r)
	}
	raw[1] = 'X'
	content(t, s, a, raw)
	random := make([]byte, BlockSize)
	rand.Read(random)
	must(t, s.Write(a, random, 0))
	if r = scan(t, s, p); r.LowGain != 1 {
		t.Fatal(r)
	}
	if r = scan(t, s, p); r.Candidates != 0 {
		t.Fatal(r)
	}
	content(t, s, a, random)
}
func TestIntegrityAndShutdown(t *testing.T) {
	s := fresh(t)
	p := immediate()
	id := file(t, s, "x")
	must(t, s.Write(id, bytes.Repeat([]byte{2}, BlockSize), 0))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Scan(ctx, p, ScanOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	scan(t, s, p)
	_, err := s.db.Exec("UPDATE objects SET payload=x'ff'")
	must(t, err)
	if _, err = s.Read(id, make([]byte, 3), 0); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if err = s.Write(id, []byte("1"), 0); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
}
