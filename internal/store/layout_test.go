package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func shifted(t *testing.T) *Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shifted")
	must(t, InitWithLayout(dir, true))
	s, err := Open(dir, 2*BlockSize)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func FuzzLayout(f *testing.F) {
	for _, head := range []int64{0, 1, 2, 4095, BlockSize - 1} {
		for _, pos := range []int64{0, head, head + 1, BlockSize, BlockSize + head, MaxSize - 1} {
			f.Add(head, pos)
		}
	}
	f.Fuzz(func(t *testing.T, head, pos int64) {
		l := layout(head)
		if !l.valid() || pos < 0 || pos >= MaxSize {
			return
		}
		index := l.index(pos)
		start, end := l.start(index), l.start(index+1)
		if start > pos || pos >= end || end-start != int64(l.capacity(index)) || l.index(start) != index || l.index(end) != index+1 {
			t.Fatal(l, pos, index, start, end)
		}
		width := l.batchSize(pos, MaxSize, 1<<20)
		if width <= 0 || width > 1<<20 || pos+width > MaxSize || pos+width < MaxSize && l.start(l.index(pos+width)) != pos+width {
			t.Fatal(l, pos, width)
		}
	})
}

func TestSampleVotesAndBounds(t *testing.T) {
	sample := make([]byte, sampleSize)
	r := rand.NewChaCha8(sha256.Sum256([]byte("reference")))
	_, err := r.Read(sample)
	must(t, err)
	for _, shift := range []int{0, 1, 7, 4096, BlockSize - 1} {
		a := sampler{}
		if a.observe(sample) != 0 {
			t.Fatal("no previous samples")
		}
		forward := append(make([]byte, shift), sample[:sampleSize-shift]...)
		if got := a.observe(forward); got != layout(shift) {
			t.Fatal("forward", shift, got)
		}
		reverse := append(bytes.Clone(sample[shift:]), make([]byte, shift)...)
		if got := a.observe(reverse); got != layout((BlockSize-shift)%BlockSize) {
			t.Fatal("reverse", shift, got)
		}
	}
	a := sampler{}
	a.observe(sample)
	one := make([]byte, sampleSize)
	copy(one[9:], sample[:BlockSize])
	if l := a.observe(one); l != 0 {
		t.Fatal("single match changed layout", l)
	}
	blank := sampler{}
	if blank.observe(make([]byte, sampleSize)) != 0 || len(blank.samples) != 0 {
		t.Fatal("recorded empty anchor")
	}
	a = sampler{samples: make(map[[16]byte][32]byte)}
	for i := range maxSamples {
		k := [16]byte{byte(i), byte(i >> 8)}
		a.samples[k] = [32]byte{}
	}
	a.observe(sample)
	if len(a.samples) > sampleSize/BlockSize {
		t.Fatal("sample index not bounded")
	}
}

func TestShiftedWritesAndTruncation(t *testing.T) {
	s := shifted(t)
	for _, first := range []int{1, 4095, BlockSize - 1} {
		id := file(t, s, fmt.Sprint("file", first))
		_, err := s.db.Exec("UPDATE nodes SET first_block=? WHERE ino=?", first, id)
		must(t, err)
		r := rand.New(rand.NewPCG(123, uint64(first)))
		var ref []byte
		for cycle := range 65 {
			pos := r.IntN(4 * BlockSize)
			if cycle < 9 {
				pos = first + (cycle/3)*BlockSize + cycle%3 - 1
			}
			if cycle%6 == 0 {
				size := int64(pos)
				_, err = s.Setattr(id, Changes{Size: &size})
				must(t, err)
				ref = append(ref[:min(pos, len(ref))], make([]byte, max(0, pos-len(ref)))...)
			} else {
				buf := bytes.Repeat([]byte{byte(cycle)}, r.IntN(BlockSize+10)+1)
				must(t, s.Write(id, buf, int64(pos)))
				ref = append(ref, make([]byte, max(0, pos+len(buf)-len(ref)))...)
				copy(ref[pos:], buf)
			}
			content(t, s, id, ref)
			if cycle%17 == 0 {
				scan(t, s, immediate())
			}
		}
		n, err := s.Stat(id)
		must(t, err)
		var dst bytes.Buffer
		must(t, s.Stream(t.Context(), n, &dst, false))
		if !bytes.Equal(ref, dst.Bytes()) {
			t.Fatal("stream changed")
		}
	}
	_, err := s.Check(t.Context())
	must(t, err)
}

func TestShiftedSparseSeek(t *testing.T) {
	s := shifted(t)
	id := file(t, s, "sparse")
	const first = 15
	_, err := s.db.Exec("UPDATE nodes SET first_block=? WHERE ino=?", first, id)
	must(t, err)
	must(t, s.Write(id, []byte{'x'}, 0))
	must(t, s.Write(id, []byte{'z'}, first+BlockSize+8))
	size := int64(4<<30 + first + 20)
	_, err = s.Setattr(id, Changes{Size: &size})
	must(t, err)
	must(t, s.Write(id, []byte("end"), size-3))
	for _, tc := range []struct {
		pos, result int64
		kind        uint32
	}{
		{0, first, SeekHole}, {first, first + BlockSize, SeekData}, {first, first, SeekHole},
		{first + BlockSize, first + 2*BlockSize, SeekHole}, {first + 2*BlockSize, 4<<30 + first, SeekData},
		{size - 3, size, SeekHole},
	} {
		got, err := s.Seek(id, tc.pos, tc.kind)
		if err != nil || got != tc.result {
			t.Fatal(tc, got, err)
		}
	}
	if _, err = s.Seek(id, size, SeekData); !errors.Is(err, syscall.ENXIO) {
		t.Fatal(err)
	}
	buff := make([]byte, 8)
	count, err := s.Read(id, buff, size-5)
	if count != 5 || err != nil || !bytes.Equal(buff[:5], []byte{0, 0, 'e', 'n', 'd'}) {
		t.Fatal(count, err, buff)
	}
	for _, limit := range []int64{first + BlockSize, first, first - 1, 0} {
		_, err = s.Setattr(id, Changes{Size: &limit})
		must(t, err)
		_, err = s.Check(t.Context())
		must(t, err)
	}
}

func TestShiftedImportResumeAndBackup(t *testing.T) {
	s := shifted(t)
	src := t.TempDir()
	base := make([]byte, 8*BlockSize)
	rng := rand.NewChaCha8(sha256.Sum256([]byte("partial")))
	_, err := rng.Read(base)
	must(t, err)
	data := bytes.Repeat(base, 6)
	must(t, os.WriteFile(filepath.Join(src, "old"), data, 0600))
	must(t, os.WriteFile(filepath.Join(src, "new"), append([]byte("release!"), data...), 0600))
	_, err = s.db.Exec(`CREATE TRIGGER injected BEFORE INSERT ON blocks
	WHEN new.idx=34 AND (SELECT first_block FROM nodes WHERE ino=new.ino)>0
	BEGIN SELECT RAISE(ABORT,'interrupted after checkpoint'); END`)
	must(t, err)
	opt := ImportOptions{Policy: immediate(), Compress: true}
	if err = s.Import(t.Context(), src, opt); err == nil || !errors.Is(s.Ready(), ErrIncomplete) {
		t.Fatal("incomplete import accepted", err)
	}
	var size, first int64
	must(t, s.db.QueryRow("SELECT size,first_block FROM nodes WHERE first_block>0").Scan(&size, &first))
	if size <= first || (size-first)%BlockSize != 0 {
		t.Fatal("bad checkpoint", size, first)
	}
	_, err = s.db.Exec("DROP TRIGGER injected")
	must(t, err)
	opt.Resume = true
	must(t, s.Import(t.Context(), src, opt))
	_, err = s.Compare(t.Context(), src)
	must(t, err)
	st, err := s.Stats()
	must(t, err)
	if st.Format != 3 || st.Aligned != 1 || st.Stored >= 3<<20 {
		t.Fatal(st)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	must(t, s.Backup(t.Context(), backup))
	clone, err := Open(backup, 0)
	must(t, err)
	defer clone.Close()
	if clone.format != shiftedVersion {
		t.Fatal(clone.format)
	}
	_, err = clone.Compare(t.Context(), src)
	must(t, err)
	dst := filepath.Join(t.TempDir(), "recovered")
	must(t, clone.Export(t.Context(), dst))
	for _, name := range []string{"new", "old"} {
		want, err := os.ReadFile(filepath.Join(src, name))
		must(t, err)
		got, err := os.ReadFile(filepath.Join(dst, name))
		must(t, err)
		if !bytes.Equal(want, got) {
			t.Fatal(name)
		}
	}
}

func TestShiftedBounds(t *testing.T) {
	s := shifted(t)
	id := file(t, s, "bad")
	must(t, s.Write(id, []byte("payload"), 0))
	_, err := s.db.Exec("UPDATE nodes SET first_block=1 WHERE ino=?", id)
	must(t, err)
	if _, err = s.Read(id, make([]byte, 9), 0); !errors.Is(err, ErrCorrupt) {
		t.Fatal("overlap accepted", err)
	}
	if _, err = s.Check(t.Context()); !errors.Is(err, ErrCorrupt) {
		t.Fatal("bad bounds accepted", err)
	}
	if err = s.Export(t.Context(), filepath.Join(t.TempDir(), "bad")); !errors.Is(err, ErrCorrupt) {
		t.Fatal("export succeeded", err)
	}
	_, err = s.db.Exec("PRAGMA user_version=2")
	must(t, err)
	if db, e := Inspect(s.Dir); e == nil {
		db.Close()
		t.Fatal("silent format downgrade")
	}
}
