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
	var ref, repeated, one, split, clear [orderBlocks][orderWidth]byte
	for i := range orderBlocks {
		key := sha256.Sum256([]byte(fmt.Sprint(i)))
		copy(ref[i][orderRadius:], key[:16])
		copy(repeated[i][orderRadius-32:], key[:16])
		copy(repeated[i][orderRadius+32:], key[:16])
		copy(clear[i][orderRadius-32:], key[:16])
		if i == 0 {
			copy(one[i][orderRadius-32:], key[:16])
		}
		copy(split[i][orderRadius-32+(i%2)*64:], key[:16])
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
