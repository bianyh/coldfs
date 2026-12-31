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
	"golang.org/x/sys/unix"
)

type Inventory struct {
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
	f, err := openSource(unix.AT_FDCWD, root, true, true)
	if err != nil {
		return in.Inventory, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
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

func (in *inventory) inspect(name string, f *os.File, st unix.Stat_t, n Node) error {
	if err := in.ctx.Err(); err != nil {
		return err
	}
	fd := int(f.Fd())
	attrs, err := hostXattrs(fd)
	if err != nil {
		return err
	}
	if in.match != nil {
		if n.Mode != st.Mode&^06000 || n.Mtime != st.Mtim.Nano() {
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
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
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
	var after unix.Stat_t
	if err = unix.Fstat(fd, &after); err != nil {
		return err
	}
	if stamp(st) != stamp(after) {
		return errors.New("source changed while reading")
	}
	return nil
}

func (in *inventory) entry(fd int, parent uint64, base, rel string) error {
	if err := guard.ValidName(base); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := checkOwner(st); err != nil {
		return err
	}
	var n Node
	var err error
	kind := st.Mode & unix.S_IFMT
	if in.match != nil {
		n, err = in.match.Lookup(parent, base)
		if err != nil {
			return err
		}
		if n.Kind() != kind || n.Mtime != st.Mtim.Nano() {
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
	if st.Nlink > 1 && kind != unix.S_IFDIR {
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
	case unix.S_IFLNK:
		in.Symlinks++
		if in.match != nil {
			target, e := in.match.Readlink(n.ID)
			if e != nil {
				return e
			}
			b := make([]byte, 4096)
			size, e := unix.Readlinkat(fd, base, b)
			if e != nil {
				return e
			}
			if string(b[:size]) != target {
				return errors.New("symlink target differs")
			}
		}
		return nil
	case unix.S_IFDIR, unix.S_IFREG:
	default:
		return fmt.Errorf("special file (mode %o)", st.Mode)
	}
	f, err := openSource(fd, base, kind == unix.S_IFDIR, false)
	if err != nil {
		return err
	}
	defer f.Close()
	var opened unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &opened); err != nil {
		return err
	}
	if stamp(st) != stamp(opened) {
		return errors.New("source changed while opening")
	}
	return in.inspect(rel, f, st, n)
}

func (in *inventory) contents(f *os.File, st unix.Stat_t, id uint64, pack *packer) error {
	for pos := int64(0); pos < st.Size; {
		if err := in.ctx.Err(); err != nil {
			return err
		}
		if st.Blocks*512 < st.Size {
			off, err := unix.Seek(int(f.Fd()), pos, unix.SEEK_DATA)
			if errors.Is(err, unix.ENXIO) {
				off = st.Size
			} else if errors.Is(err, unix.EINVAL) {
				off = pos
			} else if err != nil {
				return err
			}
			if in.match != nil && off > pos {
				db, e := in.match.Seek(id, pos, unix.SEEK_DATA)
				if e == nil {
					off = min(off, db)
				} else if !errors.Is(e, syscall.ENXIO) {
					return e
				}
			}
			if off >= st.Size {
				break
			}
			pos = max(pos, off/BlockSize*BlockSize)
		}
		buf := in.buf[:min(int64(len(in.buf)), st.Size-pos)]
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
			in.estimate(buf, pack)
		}
		pos += int64(len(buf))
	}
	return nil
}

func (in *inventory) estimate(buf []byte, pack *packer) {
	// Bound transient RAM on multi-terabyte inventories. Missing a match
	// across windows overestimates payload size, never deletes anything.
	for start := 0; start < len(buf); start += BlockSize {
		raw := bytes.TrimRight(buf[start:min(start+BlockSize, len(buf))], "\x00")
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
