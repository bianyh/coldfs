package store

import (
	"cmp"
	"context"
	"encoding/binary"
	"os"
	"slices"
	"syscall"

	"github.com/bianyh/coldfs/internal/guard"
)

// A full block of an early revision with a four-byte header can straddle
// *two* original blocks. Even later revisions without the header would then
// need to share both to deduplicate either. Prefer the shortest observed
// leading insertion as the reference for nearby siblings.
//
// This pass only changes traversal order. It never touches stored offsets
// or establishes equality. The sampler still needs two verified whole-block
// matches and the store still compares every candidate byte for byte.
const (
	orderBlocks = 4
	orderRadius = 4096
	orderWidth  = orderRadius*2 + 16
)

type signatures struct {
	prefix [1 << 16]bool
	// At most one entry per file per sampled block. Positions are relative
	// to a previous sibling, so a negative score sorts before its reference.
	block [orderBlocks]map[[16]byte]int
}

// order only inspects one bounded page. Normal traversal below performs
// every authoritative ownership, type, metadata and error check.
func (a *sampler) order(ctx context.Context, dir *os.File, names []string) {
	if a == nil || len(names) < 2 {
		return
	}
	slices.Sort(names)
	var refs signatures
	rank := make(map[string]int, len(names))
	var buf [orderBlocks][orderWidth]byte
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if n := readWindows(dir, name, &buf); n >= 2 {
			rank[name] = refs.add(buf[:n])
		}
	}
	slices.SortStableFunc(names, func(x, y string) int { return cmp.Compare(rank[x], rank[y]) })
}

// Use the same guarded, no-follow opens and identity checks as import. Skip
// hints when a file cannot be inspected. Never probe links or special files.
func readWindows(dir *os.File, name string, dst *[orderBlocks][orderWidth]byte) int {
	var st, opened sourceInfo
	if guard.ValidName(name) != nil || statChild(dir, name, &st) != nil ||
		st.Mode&modeMask != syscall.S_IFREG || st.Size < 3*BlockSize || checkOwner(st) != nil {
		return 0
	}
	f, err := openSource(dir, name, false)
	if err != nil {
		return 0
	}
	defer f.Close()
	if sourceStat(f, &opened) != nil || stamp(opened) != stamp(st) {
		return 0
	}
	if _, err = hostXattrs(f); err != nil {
		return 0
	}
	n := int(min(int64(len(dst)), st.Size/BlockSize))
	for i := range n {
		pos := int64(i*BlockSize + BlockSize/2 - orderRadius)
		if _, err = f.ReadAt(dst[i][:], pos); err != nil {
			return 0
		}
	}
	return n
}

func (r *signatures) add(windows [][orderWidth]byte) int {
	votes := make(map[int]int)
	seen := make(map[[16]byte]bool)
	for i := range windows {
		if len(r.block[i]) == 0 {
			continue
		}
		w := &windows[i]
		var matched [16]byte
		score, valid := 0, false
		for offset := 0; offset <= 2*orderRadius; offset++ {
			if !r.prefix[binary.LittleEndian.Uint16(w[offset:])] {
				continue
			}
			sig := [16]byte(w[offset:])
			if base, ok := r.block[i][sig]; ok {
				relative := base + offset - orderRadius
				if relative < -orderRadius || relative > orderRadius {
					continue
				}
				if valid && score != relative {
					valid = false // ambiguous repeated pattern
					break
				}
				matched, score, valid = sig, relative, true
			}
		}
		if valid && !seen[matched] {
			votes[score]++
			seen[matched] = true
		}
	}
	score, best, tie := 0, 1, false
	for offset, hits := range votes {
		if hits > best {
			score, best, tie = offset, hits, false
		} else if hits == best {
			tie = true
		}
	}
	if tie {
		score = 0
	}
	for i := range windows {
		sig := [16]byte(windows[i][orderRadius:])
		if binary.LittleEndian.Uint64(sig[:]) == binary.LittleEndian.Uint64(sig[8:]) {
			continue
		}
		if r.block[i] == nil {
			r.block[i] = make(map[[16]byte]int)
		}
		if _, exists := r.block[i][sig]; !exists {
			r.block[i][sig] = score
			r.prefix[binary.LittleEndian.Uint16(sig[:])] = true
		}
	}
	return score
}
