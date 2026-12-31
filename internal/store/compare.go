package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
)

type Inventory struct {
	Aligned      int64    `json:"shift_aligned_files"`
	Files        int64    `json:"files"`
	Directories  int64    `json:"directories"`
	Symlinks     int64    `json:"symlinks"`
	Hardlinks    int64    `json:"extra_hardlinks"`
	Logical      int64    `json:"logical_bytes"`
	Allocated    int64    `json:"source_allocated_bytes"`
	Eligible     int64    `json:"eligible_bytes"`
	Estimated    bool     `json:"estimated"`
	Payload      int64    `json:"estimated_payload_bytes"`
	DedupSaved   int64    `json:"estimated_dedup_saved_bytes"`
	ZstdSaved    int64    `json:"estimated_compression_saved_bytes"`
	WindowResets int      `json:"dedup_window_resets"`
	Problems     int      `json:"problems"`
	Examples     []string `json:"examples,omitempty"`
}

type inventory struct {
	Inventory
	ctx         context.Context
	match       *Store
	policy      importer
	links       map[string]uint64
	names       map[uint64]string
	hashes      map[[32]byte]struct{}
	buf, stored []byte
}

func checkSource(root string) error {
	for _, marker := range []string{"cold-v1", dbName} {
		if _, e := os.Lstat(filepath.Join(root, marker)); e == nil {
			return errors.New("cannot import a store as plain data; export it first")
		} else if !os.IsNotExist(e) {
			return e
		}
	}
	return nil
}

func Plan(ctx context.Context, src string, p Policy, estimate bool) (Inventory, error) {
	return PlanWithLayout(ctx, src, p, estimate, false)
}

func PlanWithLayout(ctx context.Context, src string, p Policy, estimate, alignShifts bool) (Inventory, error) {
	if alignShifts && !estimate {
		return Inventory{}, errors.New("--align-shifts requires --estimate for plan")
	}
	if err := p.Validate(); err != nil {
		return Inventory{}, err
	}
	in := &inventory{ctx: ctx, hashes: make(map[[32]byte]struct{})}
	in.policy = importer{opt: ImportOptions{Policy: p, Compress: true}, enc: make(map[int]*packer), now: time.Now().UnixNano()}
	defer func() {
		for _, p := range in.policy.enc {
			p.enc.Close()
		}
	}()
	if alignShifts {
		in.policy.hints = &sampler{}
	}
	in.Estimated = estimate
	return in.run(src)
}

// Compare performs an independent read of the source with O_NOATIME. It
// checks both sides of sparse ranges without materializing large holes.
func (s *Store) Compare(ctx context.Context, src string) (Inventory, error) {
	in := &inventory{ctx: ctx, match: s}
	return in.run(src)
}

func (in *inventory) run(src string) (Inventory, error) {
	root, err := guard.Path(src, false)
	if err != nil {
		return in.Inventory, err
	}
	if in.match != nil {
		if err = guard.Separate(root, in.match.Dir); err != nil {
			return in.Inventory, err
		}
	} else {
		if err = checkSource(root); err != nil {
			return in.Inventory, err
		}
		disk, e := spaceAt(root)
		if e != nil {
			return in.Inventory, e
		}
		in.policy.util = disk.usedPercent
	}
	f, err := openSource(nil, root, true)
	if err != nil {
		return in.Inventory, err
	}
	defer f.Close()
	var st sourceInfo
	if err = sourceStat(f, &st); err != nil {
		return in.Inventory, err
	}
	if err = checkOwner(st); err != nil {
		return in.Inventory, err
	}
	in.links = make(map[string]uint64)
	in.names = make(map[uint64]string)
	in.buf = make([]byte, 1<<20)
	var n Node
	if in.match != nil {
		in.stored = make([]byte, len(in.buf))
		n, err = in.match.Stat(Root)
		if err != nil {
			return in.Inventory, err
		}
	}
	err = in.inspect(".", f, st, n)
	if err == nil && in.Problems > 0 {
		err = fmt.Errorf("%d entries failed validation", in.Problems)
	}
	return in.Inventory, err
}

func (in *inventory) issue(name string, e error) {
	in.Problems++
	if len(in.Examples) < 20 {
		in.Examples = append(in.Examples, fmt.Sprintf("%q: %v", name, e))
	}
}

func (in *inventory) inspect(name string, f *os.File, st sourceInfo, n Node) error {
	if err := in.ctx.Err(); err != nil {
		return err
	}
	fd := f
	attrs, err := hostXattrs(fd)
	if err != nil {
		return err
	}
	if in.match != nil {
		if n.Mode != st.Mode&^06000 || n.Mtime != st.Mtime {
			return errors.New("mode or mtime differs")
		}
		names, e := in.match.ListXattr(n.ID)
		if e != nil {
			return e
		}
		if len(names) != len(attrs) {
			return errors.New("extended attribute count differs")
		}
		for _, attr := range names {
			got, e := in.match.GetXattr(n.ID, attr)
			if e != nil {
				return e
			}
			want, ok := attrs[attr]
			if !ok || !bytes.Equal(got, want) {
				return fmt.Errorf("attribute %q differs", attr)
			}
		}
	}
	if st.Mode&modeMask == syscall.S_IFDIR {
		in.Directories++
		count := 0
		for {
			names, e := f.Readdirnames(256)
			if e == io.EOF {
				break
			}
			if e != nil {
				return e
			}
			in.policy.hints.order(in.ctx, fd, names)
			for _, child := range names {
				if err = in.ctx.Err(); err != nil {
					return err
				}
				rel := filepath.Join(name, child)
				if err = in.entry(fd, n.ID, child, rel); err != nil {
					in.issue(rel, err)
				}
				count++
			}
		}
		if in.match != nil {
			var total int
			if err = in.match.db.QueryRow("SELECT count(*) FROM entries WHERE parent=?", n.ID).Scan(&total); err != nil {
				return err
			}
			if count != total {
				return fmt.Errorf("entry count differs: source %d, store %d", count, total)
			}
		}
	} else {
		in.Files++
		in.Logical += st.Size
		in.Allocated += st.Blocks * 512
		if st.Size > MaxSize {
			return syscall.EFBIG
		}
		if in.match != nil && n.Size != st.Size {
			return errors.New("size differs")
		}
		var pack *packer
		if in.match == nil {
			pack, err = in.policy.packFor(st, filepath.Base(name))
			if err != nil {
				return err
			}
			if pack != nil {
				in.Eligible += st.Size
			}
		}
		if in.Estimated || in.match != nil {
			if err = in.contents(f, st, n.ID, pack); err != nil {
				return err
			}
		}
	}
	var after sourceInfo
	if err = sourceStat(fd, &after); err != nil {
		return err
	}
	if stamp(st) != stamp(after) {
		return errors.New("source changed while reading")
	}
	return nil
}

func (in *inventory) entry(fd *os.File, parent uint64, base, rel string) error {
	if err := guard.ValidName(base); err != nil {
		return err
	}
	var st sourceInfo
	if err := statChild(fd, base, &st); err != nil {
		return err
	}
	if err := checkOwner(st); err != nil {
		return err
	}
	var n Node
	var err error
	kind := st.Mode & modeMask
	if in.match != nil {
		n, err = in.match.Lookup(parent, base)
		if err != nil {
			return err
		}
		if n.Kind() != kind || n.Mtime != st.Mtime {
			return errors.New("file type or mtime differs")
		}
		if n.Links > 1 && !n.IsDir() {
			prev, seen := in.names[n.ID]
			in.names[n.ID] = sourceID(st)
			if st.Nlink == 1 || seen && prev != sourceID(st) {
				return errors.New("unexpected hard link")
			}
		}
	}
	if st.Nlink > 1 && kind != syscall.S_IFDIR {
		key := sourceID(st)
		if first, ok := in.links[key]; ok {
			if first != n.ID {
				return errors.New("hard link identity differs")
			}
			in.Hardlinks++
			return nil
		}
		in.links[key] = n.ID
	}
	switch kind {
	case syscall.S_IFLNK:
		in.Symlinks++
		if in.match != nil {
			target, e := in.match.Readlink(n.ID)
			if e != nil {
				return e
			}
			b := make([]byte, 4096)
			size, e := readSourceLink(fd, base, b)
			if e != nil {
				return e
			}
			if string(b[:size]) != target {
				return errors.New("symlink target differs")
			}
		}
		return nil
	case syscall.S_IFDIR, syscall.S_IFREG:
	default:
		return fmt.Errorf("special file (mode %o)", st.Mode)
	}
	f, err := openSource(fd, base, kind == syscall.S_IFDIR)
	if err != nil {
		return err
	}
	defer f.Close()
	var opened sourceInfo
	if err = sourceStat(f, &opened); err != nil {
		return err
	}
	if stamp(st) != stamp(opened) {
		return errors.New("source changed while opening")
	}
	return in.inspect(rel, f, st, n)
}

func (in *inventory) contents(f *os.File, st sourceInfo, id uint64, pack *packer) error {
	l, err := in.policy.hints.choose(f, st.Size, in.buf)
	if err != nil {
		return err
	}
	if l != 0 {
		in.Aligned++
	}
	for pos := int64(0); pos < st.Size; {
		if err := in.ctx.Err(); err != nil {
			return err
		}
		if st.Blocks*512 < st.Size {
			off, err := nextData(f, pos)
			if errors.Is(err, syscall.ENXIO) {
				off = st.Size
			} else if errors.Is(err, syscall.EINVAL) {
				off = pos
			} else if err != nil {
				return err
			}
			if in.match != nil && off > pos {
				db, e := in.match.Seek(id, pos, SeekData)
				if e == nil {
					off = min(off, db)
				} else if !errors.Is(e, syscall.ENXIO) {
					return e
				}
			}
			if off >= st.Size {
				break
			}
			pos = max(pos, l.start(l.index(off)))
		}
		buf := in.buf[:l.batchSize(pos, st.Size, len(in.buf))]
		if _, err := f.ReadAt(buf, pos); err != nil {
			return err
		}
		if in.match != nil {
			// A verification pass must detect disk damage even after a warm read.
			n, err := in.match.read(id, in.stored[:len(buf)], pos, nil)
			if err != nil {
				return err
			}
			if !bytes.Equal(in.stored[:n], buf) {
				return fmt.Errorf("data differs in range [%d,%d)", pos, pos+int64(len(buf)))
			}
		} else {
			in.estimate(buf, pack, l, pos)
		}
		pos += int64(len(buf))
	}
	return nil
}

func (in *inventory) estimate(buf []byte, pack *packer, l layout, pos int64) {
	// Bound transient RAM on multi-terabyte inventories. Missing a match
	// across windows overestimates payload size, never deletes anything.
	for start := 0; start < len(buf); {
		end := min(len(buf), start+l.capacity(l.index(pos+int64(start))))
		raw := bytes.TrimRight(buf[start:end], "\x00")
		start = end
		if len(raw) == 0 {
			continue
		}
		digest := sha256.Sum256(raw)
		if _, ok := in.hashes[digest]; ok {
			in.DedupSaved += int64(len(raw))
			continue
		}
		if len(in.hashes) >= 262144 {
			clear(in.hashes)
			in.WindowResets++
		}
		in.hashes[digest] = struct{}{}
		size := len(raw)
		if pack != nil {
			compressed := pack.enc.EncodeAll(raw, nil)
			if len(compressed)*100 <= len(raw)*(100-pack.gain) {
				size = len(compressed)
			}
		}
		in.Payload += int64(size)
		in.ZstdSaved += int64(len(raw) - size)
	}
}
