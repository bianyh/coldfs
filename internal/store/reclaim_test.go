package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/rand/v2"
	"syscall"
	"testing"
	"time"
)

func putAtAge(t *testing.T, s *Store, name string, data []byte, days int) uint64 {
	t.Helper()
	id := file(t, s, name)
	must(t, s.Write(id, data, 0))
	touch := time.Now().Add(-time.Duration(days) * day).UnixNano()
	_, err := s.db.Exec("UPDATE nodes SET last_use=?,mtime=? WHERE ino=?", touch, touch, id)
	must(t, err)
	return id
}

func codecOf(t *testing.T, s *Store, id uint64) int {
	t.Helper()
	var codec int
	must(t, s.db.QueryRow("SELECT codec FROM blocks b JOIN objects o ON o.id=b.object WHERE b.ino=? AND idx=0", id).Scan(&codec))
	return codec
}

func TestReclaimOldestFirstAndVerifiedTrial(t *testing.T) {
	s := fresh(t)
	p := immediate()
	p.Tiers = []Tier{{7, 1}, {30, 6}}
	data := func(n byte) []byte { return bytes.Repeat([]byte{n}, BlockSize) }
	// Insert in the reverse of age order. A cold alias shares with a hot file.
	freshID := putAtAge(t, s, "today", data(1), 0)
	newer := putAtAge(t, s, "recent", data(2), 10)
	older := putAtAge(t, s, "older", data(3), 50)
	oldest := putAtAge(t, s, "oldest", data(4), 180)
	alias := putAtAge(t, s, "archive", data(1), 250)
	excluded := putAtAge(t, s, "write.db", data(5), 270)
	opened := putAtAge(t, s, "open", data(6), 300)
	must(t, s.Hold(opened, true, false))
	defer s.Drop(opened, true, 0)
	before, err := s.Stats()
	must(t, err)
	opt := ReclaimOptions{SaveBytes: BlockSize, DryRun: true}
	trial, err := s.Reclaim(t.Context(), p, opt)
	must(t, err)
	if !trial.Reached || trial.Shortfall != 0 || trial.Selected != 2 || trial.Committed != 0 || trial.Verified < BlockSize || trial.Saved != 0 {
		t.Fatal(trial)
	}
	current, err := s.Stats()
	must(t, err)
	if before.Stored != current.Stored || current.Compressed != 0 {
		t.Fatal(before, current)
	}
	opt.DryRun = false
	r, err := s.Reclaim(t.Context(), p, opt)
	must(t, err)
	if !r.Reached || r.Committed != 2 || r.Verified != trial.Verified || r.Saved != trial.Verified || r.Saved >= 2*BlockSize {
		t.Fatal(r)
	}
	for _, id := range []uint64{oldest, older} {
		if codecOf(t, s, id) != 6 {
			t.Errorf("older object %d skipped", id)
		}
	}
	for _, id := range []uint64{freshID, newer, alias, excluded, opened} {
		if codecOf(t, s, id) != 0 {
			t.Errorf("unexpected conversion %d", id)
		}
	}
	current, err = s.Stats()
	must(t, err)
	if before.Stored-current.Stored != r.Saved {
		t.Fatal(before, current, r)
	}
	content(t, s, oldest, data(4))
	_, err = s.Check(t.Context())
	must(t, err)
}

func TestReclaimBlockedByWarmestOwnerAndEveryName(t *testing.T) {
	s := fresh(t)
	p := immediate()
	p.Tiers = []Tier{{15, 3}}
	raw := bytes.Repeat([]byte("cold"), BlockSize/4)
	id := putAtAge(t, s, "old", raw, 45)
	alias := putAtAge(t, s, "hot", raw, 0)
	opt := ReclaimOptions{SaveBytes: 1}
	for i := 0; i < 4; i++ {
		r, err := s.Reclaim(t.Context(), p, opt)
		if !errors.Is(err, ErrUnmet) || r.Reached || r.Committed != 0 || r.Shortfall != 1 || r.Skipped != 1 {
			t.Fatal(i, r, err)
		}
		switch i {
		case 0:
			must(t, s.Hold(alias, true, false))
			must(t, s.Remove(Root, "hot", false))
		case 1:
			must(t, s.Drop(alias, true, 0))
			_, err = s.Link(Root, "log.sqlite", id)
			must(t, err)
		case 2:
			must(t, s.Remove(Root, "log.sqlite", false))
			s.MarkUsed(id, true, true)
		}
	}
	content(t, s, id, raw)
}

func TestReclaimNoPromotionAndLowGain(t *testing.T) {
	s := fresh(t)
	p := immediate()
	id := putAtAge(t, s, "hot", bytes.Repeat([]byte{1}, BlockSize), 60)
	scan(t, s, p)
	if codecOf(t, s, id) == 0 {
		t.Fatal("setup failed")
	}
	for range p.HotOpens {
		s.MarkUsed(id, true, true)
	}
	b := make([]byte, BlockSize)
	stream := rand.NewChaCha8(sha256.Sum256([]byte("incompressible test")))
	_, err := stream.Read(b)
	must(t, err)
	raw := putAtAge(t, s, "noise", b, 80)
	r, err := s.Reclaim(t.Context(), p, ReclaimOptions{SaveBytes: 1 << 20})
	if !errors.Is(err, ErrUnmet) || r.Saved != 0 || r.LowGain != 1 || codecOf(t, s, id) == 0 || codecOf(t, s, raw) != 0 {
		t.Fatal(r, err)
	}
	content(t, s, raw, b)
}

func TestReclaimReserveCancellationAndFree(t *testing.T) {
	s := fresh(t)
	p := immediate()
	id := putAtAge(t, s, "data", bytes.Repeat([]byte{2}, BlockSize), 80)
	for _, opt := range []ReclaimOptions{{}, {SaveBytes: -1}, {FreeBytes: -1}, {SaveBytes: 1, FreeBytes: 2}, {FreeBytes: 1, DryRun: true}} {
		if _, err := s.Reclaim(t.Context(), p, opt); err == nil {
			t.Fatal("invalid options", opt)
		}
	}
	r, err := s.Reclaim(t.Context(), p, ReclaimOptions{FreeBytes: 1})
	must(t, err)
	if r.Examined != 0 || !r.Reached || r.FreeAfter == 0 {
		t.Fatal(r)
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, err = s.Reclaim(ctx, p, ReclaimOptions{SaveBytes: 1, Progress: func(Progress) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	p.ReserveMiB = MaxSize >> 20
	if _, err = s.Reclaim(t.Context(), p, ReclaimOptions{SaveBytes: 1}); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if codecOf(t, s, id) != 0 {
		t.Fatal("wrote after cancellation or reserve")
	}
	p.ReserveMiB = 0
	r, err = s.Reclaim(t.Context(), p, ReclaimOptions{FreeBytes: MaxSize})
	if !errors.Is(err, ErrUnmet) || r.Reached || r.Committed != 1 || r.Shortfall != MaxSize-r.FreeAfter {
		t.Fatal(r, err)
	}
	_, err = s.Check(t.Context())
	must(t, err)
}

func TestReclaimRevalidatesAndDeduplicates(t *testing.T) {
	s := fresh(t)
	data := bytes.Repeat([]byte("aaaa"), BlockSize/4)
	id := putAtAge(t, s, "a", data, 10)
	putAtAge(t, s, "alias", data, 10)
	r, err := s.Reclaim(t.Context(), immediate(), ReclaimOptions{SaveBytes: 1, Progress: func(Progress) { must(t, s.Hold(id, true, false)) }})
	if !errors.Is(err, ErrUnmet) || r.Raced != 1 || r.Examined != 1 || r.Committed != 0 {
		t.Fatal(r, err)
	}
	must(t, s.Drop(id, true, 0))
	r, err = s.Reclaim(t.Context(), immediate(), ReclaimOptions{SaveBytes: 1})
	must(t, err)
	if r.Examined != 1 || r.Committed != 1 || r.Saved <= 0 || r.Saved >= BlockSize {
		t.Fatal(r)
	}
}

func TestReclaimBatchBoundaries(t *testing.T) {
	s := fresh(t)
	id := file(t, s, "many")
	for i := range 519 {
		b := bytes.Repeat([]byte{byte(i), byte(i >> 8), 42}, 300)
		must(t, s.Write(id, b, int64(i*BlockSize)))
	}
	r, err := s.Reclaim(t.Context(), immediate(), ReclaimOptions{SaveBytes: 1 << 30})
	if !errors.Is(err, ErrUnmet) || r.Examined != 519 || r.Committed != 519 {
		t.Fatal(r, err)
	}
	_, err = s.Check(t.Context())
	must(t, err)
}
