package store

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOrderShiftedRevisions(t *testing.T) {
	// The first name is deliberately not the reference with the shortest
	// header. Each revision also independently changes every fourth block.
	const revisions = 8
	base := make([]byte, 12*BlockSize)
	stream := rand.NewChaCha8(sha256.Sum256([]byte("edited-revisions")))
	_, err := stream.Read(base)
	must(t, err)
	var files [revisions][]byte
	for i := range files {
		b := bytes.Clone(base)
		for j := (i % 4) * BlockSize; j < len(b); j += 4 * BlockSize {
			_, err := stream.Read(b[j : j+BlockSize])
			must(t, err)
		}
		files[i] = append(bytes.Repeat([]byte{byte(i + 1)}, i), b[:len(b)-i]...)
	}
	// Every possible revision gets a turn as the first directory entry.
	var baseline int64
	for start := range revisions {
		src := t.TempDir()
		for i := range revisions {
			must(t, os.WriteFile(filepath.Join(src, fmt.Sprint(i)), files[(i+start)%revisions], 0600))
		}
		plan, err := PlanWithLayout(t.Context(), src, immediate(), true, true)
		must(t, err)
		if start == 0 {
			baseline = plan.Payload
		}
		if plan.Payload != baseline || plan.Payload > int64(len(base))*4 {
			t.Fatal("order changed the estimate", start, plan.Payload, baseline)
		}
		if start != 4 {
			continue
		}
		s := shifted(t)
		must(t, s.Import(t.Context(), src, ImportOptions{Policy: immediate(), Compress: true}))
		_, err = s.Compare(t.Context(), src)
		must(t, err)
		_, err = s.Check(t.Context())
		must(t, err)
		st, err := s.Stats()
		must(t, err)
		if st.Stored != baseline || st.Aligned != revisions-1 {
			t.Fatal("import and estimate disagree", st, baseline)
		}
	}
}

func TestOrderIgnoresAmbiguousSamples(t *testing.T) {
	var refs signatures
	var ref, repeated, one, split, clear [orderBlocks]orderSample
	for i := range orderBlocks {
		key := sha256.Sum256([]byte(fmt.Sprint(i)))
		copy(ref[i].start[orderRadius:], key[:16])
		copy(repeated[i].start[orderRadius-32:], key[:16])
		copy(repeated[i].start[orderRadius+32:], key[:16])
		copy(clear[i].start[orderRadius-32:], key[:16])
		if i == 0 {
			copy(one[i].start[orderRadius-32:], key[:16])
		}
		copy(split[i].start[orderRadius-32+(i%2)*64:], key[:16])
	}
	if refs.add(ref[:]) != 0 || refs.add(repeated[:]) != 0 || refs.add(one[:]) != 0 ||
		refs.add(split[:]) != 0 || refs.add(clear[:]) != -32 {
		t.Fatal("did not require two unambiguous matching windows")
	}
	names := []string{"b", "a"}
	var disabled *sampler
	disabled.order(t.Context(), nil, names)
	if !slices.Equal(names, []string{"b", "a"}) {
		t.Fatal("v2 order changed")
	}
}

func TestLongPrefixWithRepeatedBlockFragments(t *testing.T) {
	// This is the pattern used by the Linux mount crash test. A single
	// midpoint window mistakes the 65535-byte insertion for a one-byte
	// deletion because fragments repeat every 16384 bytes.
	rng := rand.NewChaCha8(sha256.Sum256([]byte("periodic")))
	var base []byte
	for range 8 {
		part := make([]byte, BlockSize/8)
		_, err := rng.Read(part)
		must(t, err)
		base = append(base, bytes.Repeat(part, 8)...)
	}
	src := t.TempDir()
	heads := []int{0, 1, 7, 4095, 4096, 65535, 65536, BlockSize - 1}
	for i, shift := range heads {
		must(t, os.WriteFile(filepath.Join(src, fmt.Sprint(i)), append(bytes.Repeat([]byte{byte(i + 1)}, shift), base...), 0600))
	}
	s := shifted(t)
	must(t, s.Import(t.Context(), src, ImportOptions{Policy: immediate(), Compress: true}))
	for i, want := range heads {
		n, err := s.Lookup(Root, fmt.Sprint(i))
		must(t, err)
		got, err := s.layout(s.db, n.ID)
		must(t, err)
		if got != layout(want) {
			t.Errorf("revision %d: first block %d, want %d", i, got, want)
		}
	}
	_, err := s.Compare(t.Context(), src)
	must(t, err)
}
