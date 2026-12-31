package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

const day = 24 * time.Hour

type Tier struct {
	Days  float64 `json:"days"`
	Level int     `json:"level"`
}
type Policy struct {
	PauseUnderLoad bool     `json:"pause_under_load"`
	Tiers          []Tier   `json:"tiers"`
	MinKiB         int64    `json:"min_kib"`
	MinGain        int      `json:"min_gain_percent"`
	HotOpens       int      `json:"hot_opens"`
	Exclude        []string `json:"exclude_names"`
	Pressure       bool     `json:"pressure"`
	ReserveMiB     int64    `json:"reserve_mib"`
	MiBPerSecond   int      `json:"mib_per_second"`
	Interval       int      `json:"interval_seconds"`
	CacheMiB       int64    `json:"cache_mib"`
}

func DefaultPolicy() Policy {
	return Policy{PauseUnderLoad: true, Tiers: []Tier{{7, 1}, {30, 6}, {90, 12}}, MinKiB: 1024, MinGain: 10, HotOpens: 3,
		Exclude:  []string{"*.db", "*.db-*", "*.sqlite", "*.sqlite3", "*.sqlite-*", "*.sqlite3-*", "*.qcow2", "*.vmdk", "*.vdi", "*.swap", "*.swp"},
		Pressure: true, ReserveMiB: 512, MiBPerSecond: 32, Interval: 21600, CacheMiB: 64}
}

func LoadPolicy(r io.Reader) (Policy, error) {
	p := DefaultPolicy()
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Policy{}, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Policy{}, errors.New("expected one JSON policy")
	}
	return p, p.Validate()
}
func (p Policy) Validate() error {
	if len(p.Tiers) < 1 || len(p.Tiers) > 19 {
		return errors.New("expected 1 to 19 tiers")
	}
	for i, t := range p.Tiers {
		if math.IsNaN(t.Days) || t.Days < 0 || t.Days > 36500 || t.Level < 1 || t.Level > 19 {
			return errors.New("days must be in [0,36500] and levels in [1,19]")
		}
		if i > 0 && (t.Days <= p.Tiers[i-1].Days || t.Level <= p.Tiers[i-1].Level) {
			return errors.New("tier ages and compression levels must strictly increase")
		}
	}
	if p.MinKiB < 0 || p.MinKiB > MaxSize/1024 || p.MinGain < 0 || p.MinGain > 99 || p.ReserveMiB < 0 || p.ReserveMiB > MaxSize/(1<<20) || p.HotOpens < 0 || p.HotOpens > 1000000 || p.MiBPerSecond < 0 || p.MiBPerSecond > 1<<20 || p.Interval <= 0 || p.Interval > 31536000 || p.CacheMiB < 0 || p.CacheMiB > 1<<20 {
		return errors.New("invalid size, rate, gain, hit count or scan interval")
	}
	for _, pattern := range p.Exclude {
		if _, err := path.Match(pattern, ""); err != nil || strings.ContainsRune(pattern, '/') || pattern == "" {
			return fmt.Errorf("invalid basename glob %q", pattern)
		}
	}
	return nil
}

// A shared block follows its warmest owner. Never rewrite a block in use.
// 0 means raw, -1 means leave the current representation alone.
func (p Policy) tier(n Node, now int64, util int) int {
	if p.HotOpens > 0 && n.Hits >= p.HotOpens && n.LastUse >= now-int64(day) {
		return 0
	}
	if n.Size < p.MinKiB*1024 {
		return -1
	}
	scale := 1.0
	if p.Pressure {
		switch {
		case util >= 95:
			scale = .25
		case util >= 85:
			scale = .5
		}
	}
	age := float64(now)/float64(day) - float64(max(n.LastUse, n.Mtime))/float64(day)
	for i := len(p.Tiers) - 1; i >= 0; i-- {
		t := p.Tiers[i]
		if age >= t.Days*scale {
			return t.Level
		}
	}
	return -1
}

type ScanOptions struct {
	Background bool
	Paused     func(bool)
	DryRun     bool
	// Restore accepts an inode, or Root for the entire store. It expands
	// unique objects in place and keeps all aliases and logical bytes.
	Restore  uint64
	Progress func(Progress)
}
type Progress struct {
	Object   int64
	From, To int
	Bytes    int
}
type ScanReport struct {
	Examined   int64 `json:"examined_objects"`
	Candidates int64 `json:"candidates"`
	Compressed int64 `json:"compressed"`
	Promoted   int64 `json:"promoted"`
	LowGain    int64 `json:"low_gain"`
	Raced      int64 `json:"raced"`
	Saved      int64 `json:"net_payload_bytes_saved"`
	DryRun     bool  `json:"dry_run"`
}
type storageInfo struct {
	free        int64
	usedPercent int
}

func (s *Store) space() (storageInfo, error) {
	return spaceAt(s.Dir)
}
func spaceAt(path string) (storageInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return storageInfo{}, err
	}
	if st.Blocks == 0 {
		return storageInfo{}, syscall.EIO
	}
	return storageInfo{int64(st.Bavail) * st.Bsize, int(100 * (st.Blocks - st.Bavail) / st.Blocks)}, nil
}

type plan struct {
	id                            int64
	codec, attempted, raw, target int
}
type selection struct {
	p       Policy
	now     int64
	util    int
	restore uint64
}

func (s *Store) batch(after, stop int64, restore uint64) ([]plan, error) {
	query := "SELECT id,codec,attempted,raw_size FROM objects WHERE id>? AND id<=?"
	args := []any{after, stop}
	if restore != 0 {
		query += " AND codec>0"
	}
	if restore > Root {
		query += " AND id IN (SELECT object FROM blocks WHERE ino=?)"
		args = append(args, restore)
	}
	rows, err := s.db.Query(query+" ORDER BY id LIMIT 256", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []plan
	for rows.Next() {
		var x plan
		if err = rows.Scan(&x.id, &x.codec, &x.attempted, &x.raw); err != nil {
			return nil, err
		}
		batch = append(batch, x)
	}
	return batch, rows.Err()
}

// Called under life. Repeated just before a representation change inside
// the write transaction, to catch a new link, mutation, access or unlink.
func (s *Store) desired(q query, x plan, sel selection) (int, error) {
	if sel.restore != 0 {
		return 0, nil
	}
	p := sel.p
	rows, err := q.Query(`SELECT n.ino,n.size,n.last_use,n.mtime,n.hits,e.name
 FROM nodes n JOIN entries e ON e.child=n.ino WHERE n.ino IN
 (SELECT DISTINCT ino FROM blocks WHERE object=?)`, x.id)
	if err != nil {
		return -1, err
	}
	defer rows.Close()
	target := 20
	for rows.Next() {
		var n Node
		var name string
		if err = rows.Scan(&n.ID, &n.Size, &n.LastUse, &n.Mtime, &n.Hits, &name); err != nil {
			return -1, err
		}
		if s.refs[n.ID].opens != 0 || s.pending[n.ID].when != 0 {
			return -1, nil
		}
		for _, pat := range p.Exclude {
			if match, _ := path.Match(pat, name); match {
				return -1, nil
			}
		}
		t := p.tier(n, sel.now, sel.util)
		if t < 0 {
			return -1, nil
		}
		target = min(target, t)
	}
	if err = rows.Err(); err != nil {
		return -1, err
	}
	if target == 20 || target == x.codec || target > 0 && (x.codec >= target || x.attempted >= attempt(target, p.MinGain)) {
		return -1, nil
	}
	return target, nil
}
func attempt(level, gain int) int { return level*100 + (99 - gain) }

func (s *Store) convert(x plan, sel selection, enc map[int]*zstd.Encoder) (delta int, low, raced bool, err error) {
	var o object
	o.id = x.id
	err = s.db.QueryRow("SELECT digest,raw_size,codec,payload FROM objects WHERE id=?", x.id).Scan(&o.digest, &o.size, &o.codec, &o.data)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, true, nil
	}
	if err != nil {
		return
	}
	raw, err := s.decode(o, false)
	if err != nil {
		return
	}
	payload := raw
	tried := 0
	if x.target > 0 {
		encoder := enc[x.target]
		if encoder == nil {
			encoder, err = newEncoder(x.target)
			if err != nil {
				return
			}
			enc[x.target] = encoder
		}
		payload = encoder.EncodeAll(raw, nil)
		tried = attempt(x.target, sel.p.MinGain)
		low = len(payload) >= len(o.data) || len(payload)*100 > len(raw)*(100-sel.p.MinGain)
		if !low {
			check := o
			check.data = payload
			check.codec = x.target
			if _, err = s.decode(check, false); err != nil {
				return
			}
		}
	}
	// Serializing only the final commit keeps encoding and verification off
	// the foreground request path.
	s.life.Lock()
	defer s.life.Unlock()
	err = s.update(func(tx *sql.Tx) error {
		target, e := s.desired(tx, x, sel)
		if e != nil {
			return e
		}
		if target != x.target {
			raced = true
			return nil
		}
		var r sql.Result
		if low {
			r, e = tx.Exec("UPDATE objects SET attempted=? WHERE id=? AND codec=? AND digest=?", tried, x.id, x.codec, o.digest)
		} else {
			r, e = tx.Exec("UPDATE objects SET codec=?,payload=?,attempted=? WHERE id=? AND codec=? AND digest=?", x.target, payload, tried, x.id, x.codec, o.digest)
		}
		if e != nil {
			return e
		}
		n, e := r.RowsAffected()
		raced = n == 0
		return e
	})
	if err == nil && !low && !raced {
		delta = len(o.data) - len(payload)
	}
	return
}

func (s *Store) Scan(ctx context.Context, p Policy, opt ScanOptions) (report ScanReport, err error) {
	report.DryRun = opt.DryRun
	if err = p.Validate(); err != nil {
		return
	}
	if !s.scanMu.TryLock() {
		return report, ErrBusy
	}
	defer s.scanMu.Unlock()
	if err = s.Ready(); err != nil {
		return
	}
	if !opt.DryRun {
		if err = s.FlushAccess(); err != nil {
			return
		}
	}
	disk, err := s.space()
	if err != nil {
		return
	}
	sel := selection{p: p, now: time.Now().UnixNano(), util: disk.usedPercent, restore: opt.Restore}
	enc := make(map[int]*zstd.Encoder)
	defer func() {
		for _, e := range enc {
			e.Close()
		}
	}()
	var last, stop int64
	if err = s.db.QueryRow("SELECT coalesce(max(id),0) FROM objects").Scan(&stop); err != nil {
		return
	}
	limit := limiter{rate: p.MiBPerSecond, adaptive: opt.Background && p.PauseUnderLoad, paused: opt.Paused}
	for last < stop {
		if err = ctx.Err(); err != nil {
			return
		}
		if err = limit.wait(ctx, 0); err != nil {
			return
		}
		items, e := s.batch(last, stop, opt.Restore)
		if e != nil {
			return report, e
		}
		if len(items) == 0 {
			break
		}
		for _, x := range items {
			if err = ctx.Err(); err != nil {
				return
			}
			last = x.id
			report.Examined++
			if opt.Restore == 0 && x.codec == 0 && x.attempted >= attempt(p.Tiers[len(p.Tiers)-1].Level, p.MinGain) {
				continue
			}
			s.life.Lock()
			x.target, err = s.desired(s.db, x, sel)
			s.life.Unlock()
			if err != nil {
				return
			}
			if x.target < 0 {
				continue
			}
			report.Candidates++
			if opt.Progress != nil {
				opt.Progress(Progress{x.id, x.codec, x.target, x.raw})
			}
			if opt.DryRun {
				continue
			}
			if err = limit.wait(ctx, x.raw); err != nil {
				return
			}
			disk, e := s.space()
			if e != nil {
				return report, e
			}
			if disk.free < (p.ReserveMiB<<20)+int64(x.raw)*3 {
				if x.target == 0 && opt.Restore == 0 {
					continue
				}
				return report, fmt.Errorf("maintenance reserve reached: %w", syscall.ENOSPC)
			}
			delta, low, raced, e := s.convert(x, sel, enc)
			if e != nil {
				return report, fmt.Errorf("object %d: %w", x.id, e)
			}
			report.Saved += int64(delta)
			switch {
			case raced:
				report.Raced++
			case low:
				report.LowGain++
			case x.target == 0:
				report.Promoted++
			default:
				report.Compressed++
			}
		}
	}
	if opt.Restore != 0 && !opt.DryRun {
		now := time.Now().UnixNano()
		err = s.update(func(tx *sql.Tx) error {
			_, e := tx.Exec("UPDATE nodes SET last_use=?,hits=0 WHERE (mode&61440)=32768 AND (?=1 OR ino=?)", now, opt.Restore, opt.Restore)
			return e
		})
	}
	return
}
