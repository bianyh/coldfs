package store

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"slices"
)

// A layout is the optional short first block of a v3 file. Zero is the
// ordinary uniform layout used by all v2 files. It is immutable after import,
// including across truncation. Only the origin changes, so all later block
// addresses remain constant-time arithmetic.
type layout int64

func (l layout) valid() bool { return l >= 0 && l < BlockSize }
func (l layout) index(pos int64) int64 {
	if l == 0 {
		return pos / BlockSize
	}
	if pos < int64(l) {
		return 0
	}
	return 1 + (pos-int64(l))/BlockSize
}
func (l layout) start(idx int64) int64 {
	if idx == 0 || l == 0 {
		return idx * BlockSize
	}
	return int64(l) + (idx-1)*BlockSize
}
func (l layout) capacity(idx int64) int {
	if idx == 0 && l > 0 {
		return int(l)
	}
	return BlockSize
}

// Batch buffers end on a logical block boundary unless they reach EOF.
// This also makes import checkpoints legal resume positions.
func (l layout) batchSize(pos, size int64, limit int) int64 {
	if size-pos <= int64(limit) {
		return size - pos
	}
	end := pos + int64(limit)
	return l.start(l.index(end)) - pos
}

func (s *Store) layout(q query, ino uint64) (layout, error) {
	if s.format != shiftedVersion {
		return 0, nil
	}
	var first layout
	if err := q.QueryRow("SELECT first_block FROM nodes WHERE ino=?", ino).Scan(&first); err != nil {
		return 0, err
	}
	if !first.valid() {
		return 0, ErrCorrupt
	}
	return first, nil
}

const (
	sampleSize = 8 * BlockSize
	maxSamples = 32768
	maxProbes  = 48
)

// The sampler lives only during an opt-in import or estimate. A 16-bit
// filter cheaply rejects most byte positions. A matching 16-byte window
// merely nominates a position. Two different full-size blocks must match
// before changing the origin. Actual deduplication still compares the
// decoded object byte for byte. Even a bad hint can only affect space use.
type sampler struct {
	prefix  [1 << 16]bool
	samples map[[16]byte][32]byte
}

// Filesystem enumeration can be hash ordered. Group nearby names in a
// fixed-size page before deciding which revision supplies the reference
// boundaries. Planning and import use the same ordering and memory limit.
func (a *sampler) order(names []string) {
	if a != nil {
		slices.Sort(names)
	}
}

func (a *sampler) choose(f *os.File, size int64, buf []byte) (layout, error) {
	if a == nil || size < 3*BlockSize {
		return 0, nil
	}
	sample := buf[:min(int64(sampleSize), size, int64(len(buf)))]
	if _, err := f.ReadAt(sample, 0); err != nil {
		return 0, err
	}
	return a.observe(sample), nil
}

func (a *sampler) observe(sample []byte) layout {
	const middle = BlockSize / 2
	var first layout
	if len(a.samples) > 0 {
		votes := make(map[layout]int)
		seen := make(map[[32]byte]bool)
		probes := 0
		probe := func(pos int) {
			sig := [16]byte(sample[pos+middle:])
			hash, ok := a.samples[sig]
			if !ok || seen[hash] {
				return
			}
			probes++
			if sha256.Sum256(sample[pos:pos+BlockSize]) != hash {
				return
			}
			seen[hash] = true
			origin := layout(pos % BlockSize)
			votes[origin]++
			if votes[origin] > votes[first] || votes[origin] == votes[first] && origin < first {
				first = origin
			}
		}
		// Prefer the standard layout on ties and in already aligned data.
		for i := 0; i+BlockSize <= len(sample); i += BlockSize {
			probe(i)
		}
		if votes[0] < 2 {
			for i := 0; i+BlockSize <= len(sample) && probes < maxProbes; i++ {
				if i%BlockSize != 0 && a.prefix[binary.LittleEndian.Uint16(sample[i+middle:])] {
					probe(i)
				}
			}
		}
		if votes[first] < 2 {
			first = 0
		}
	}
	if a.samples == nil {
		a.samples = make(map[[16]byte][32]byte)
	}
	if len(a.samples)+sampleSize/BlockSize > maxSamples {
		clear(a.samples)
		clear(a.prefix[:])
	}
	for i := int(first); i+BlockSize <= len(sample); i += BlockSize {
		sig := [16]byte(sample[i+middle:])
		if binary.LittleEndian.Uint64(sig[:]) == binary.LittleEndian.Uint64(sig[8:]) {
			continue
		}
		a.prefix[binary.LittleEndian.Uint16(sig[:])] = true
		a.samples[sig] = sha256.Sum256(sample[i : i+BlockSize])
	}
	return first
}
