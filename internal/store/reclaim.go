package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Reclaim is an offline, compression-only pass. A payload target can be
// predicted by trial encoding. A free-space target always requires a real
// measurement, because filesystem allocation and WAL checkpoints are external
// to the compressor.
type ReclaimOptions struct {
	SaveBytes, FreeBytes int64
	DryRun               bool
	Progress             func(Progress)
}

type ReclaimReport struct {
	Goal            string `json:"goal"`
	Target          int64  `json:"target_bytes"`
	DryRun          bool   `json:"dry_run"`
	Reached         bool   `json:"target_reached"`
	Shortfall       int64  `json:"shortfall_bytes"`
	Examined        int64  `json:"examined_objects"`
	Skipped         int64  `json:"skipped_objects"`
	LowGain         int64  `json:"low_gain"`
	Raced           int64  `json:"raced"`
	Selected        int64  `json:"selected_objects"`
	Committed       int64  `json:"committed_objects"`
	Verified        int64  `json:"verified_payload_savings_bytes"`
	Saved           int64  `json:"committed_payload_savings_bytes"`
	AllocatedBefore int64  `json:"store_allocated_before_bytes"`
	AllocatedAfter  int64  `json:"store_allocated_after_bytes"`
	FreeBefore      int64  `json:"free_before_bytes"`
	FreeAfter       int64  `json:"free_after_bytes"`
}

var ErrUnmet = errors.New("reclaim target not reached")

func (o ReclaimOptions) Validate() error {
	if o.SaveBytes < 0 || o.FreeBytes < 0 || o.SaveBytes > MaxSize || o.FreeBytes > MaxSize || (o.SaveBytes == 0) == (o.FreeBytes == 0) {
		return errors.New("specify exactly one positive payload or free-space goal")
	}
	if o.DryRun && o.FreeBytes != 0 {
		return errors.New("a free-space goal needs real filesystem measurements, use --save-mib for a trial")
	}
	return nil
}

func (r *ReclaimReport) updateGoal() {
	value := r.Verified
	if r.Goal == "free_space" {
		value = r.FreeAfter
	}
	r.Shortfall = max(int64(0), r.Target-value)
	r.Reached = r.Shortfall == 0
}

// Keep the order on a dedicated SQLite connection, backed by the temporary
// database if it outgrows memory. Never keep a reader on the main database
// during a conversion: a long snapshot would pin the WAL and defeat reclaim.
// A shared object inherits the MOST RECENT access of all of its owners.
func reclaimOrder(ctx context.Context, c *sql.Conn) error {
	_, err := c.ExecContext(ctx, `
		DROP TABLE IF EXISTS temp.cold_order;
		CREATE TEMP TABLE cold_order(seq INTEGER PRIMARY KEY, object INTEGER NOT NULL);
		INSERT INTO cold_order(object)
		SELECT b.object FROM blocks b JOIN nodes n ON n.ino=b.ino
		GROUP BY b.object ORDER BY max(max(n.last_use,n.mtime)), b.object`)
	return err
}

func reclaimBatch(ctx context.Context, c *sql.Conn, after int64) ([]plan, int64, error) {
	rows, err := c.QueryContext(ctx, `SELECT r.seq,o.id,o.codec,o.attempted,o.raw_size
		FROM temp.cold_order r JOIN main.objects o ON o.id=r.object
		WHERE r.seq>? ORDER BY r.seq LIMIT 256`, after)
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	items := make([]plan, 0, 256)
	for rows.Next() {
		var x plan
		if err = rows.Scan(&after, &x.id, &x.codec, &x.attempted, &x.raw); err != nil {
			return nil, after, err
		}
		items = append(items, x)
	}
	return items, after, rows.Err()
}

func (s *Store) reclaimMeasure(ctx context.Context, r *ReclaimReport) error {
	if !r.DryRun {
		var busy, frames, done int
		if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil {
			return err
		}
		if busy != 0 {
			return fmt.Errorf("cannot checkpoint the store: %w", ErrBusy)
		}
	}
	allocated, err := s.storeAllocation()
	if err != nil {
		return err
	}
	disk, err := s.space()
	if err != nil {
		return err
	}
	r.AllocatedAfter = allocated
	r.FreeAfter = disk.free
	r.updateGoal()
	return nil
}

func (s *Store) Reclaim(ctx context.Context, p Policy, opt ReclaimOptions) (r ReclaimReport, err error) {
	if err = opt.Validate(); err != nil {
		return
	}
	if err = p.Validate(); err != nil {
		return
	}
	r.Goal, r.Target, r.DryRun = "payload_savings", opt.SaveBytes, opt.DryRun
	if opt.FreeBytes > 0 {
		r.Goal, r.Target = "free_space", opt.FreeBytes
	}
	r.Shortfall = r.Target
	if !s.scanMu.TryLock() {
		return r, ErrBusy
	}
	defer s.scanMu.Unlock()
	if err = s.Ready(); err != nil {
		return
	}
	if !opt.DryRun {
		if s.readonly {
			return r, syscall.EROFS
		}
		if err = s.FlushAccess(); err != nil {
			return
		}
	}
	if err = s.reclaimMeasure(ctx, &r); err != nil {
		return
	}
	r.FreeBefore, r.AllocatedBefore = r.FreeAfter, r.AllocatedAfter
	if r.Reached {
		return
	}
	disk, err := s.space()
	if err != nil {
		return r, err
	}
	sel := selection{p: p, now: time.Now().UnixNano(), util: disk.usedPercent, preview: opt.DryRun}
	// Release the temp database before taking the final allocation reading.
	err = s.reclaimPass(ctx, sel, opt, &r)
	// Even after interruption, account for committed changes. Never hide
	// the original error or wait indefinitely on a busy checkpoint.
	measure, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if e := s.reclaimMeasure(measure, &r); e != nil {
		err = errors.Join(err, e)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && !r.Reached {
		err = ErrUnmet
	}
	return
}

func (s *Store) reclaimPass(ctx context.Context, sel selection, opt ReclaimOptions, r *ReclaimReport) (err error) {
	order, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer order.Close()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, e := order.ExecContext(cleanup, "DROP TABLE IF EXISTS temp.cold_order")
		err = errors.Join(err, e)
	}()
	if err = reclaimOrder(ctx, order); err != nil {
		return err
	}
	enc := make(map[int]*zstd.Encoder)
	defer func() {
		for _, e := range enc {
			e.Close()
		}
	}()
	limit := limiter{rate: sel.p.MiBPerSecond}
	var last, sinceMeasure int64
	for {
		batch, next, err := reclaimBatch(ctx, order, last)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		last = next
		for _, x := range batch {
			if err = ctx.Err(); err != nil {
				return err
			}
			r.Examined++
			s.life.Lock()
			x.target, err = s.desired(s.db, x, sel)
			s.life.Unlock()
			if err != nil {
				return err
			}
			if x.target <= 0 {
				r.Skipped++
				continue
			}
			if err = limit.wait(ctx, x.raw); err != nil {
				return err
			}
			if !opt.DryRun {
				disk, e := s.space()
				if e != nil {
					return e
				}
				if disk.free < (sel.p.ReserveMiB<<20)+3*int64(x.raw) {
					return fmt.Errorf("reclaim reserve reached: %w", syscall.ENOSPC)
				}
			}
			if opt.Progress != nil {
				opt.Progress(Progress{x.id, x.codec, x.target, x.raw})
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			delta, low, raced, e := s.convert(x, sel, enc)
			if e != nil {
				return fmt.Errorf("reclaim object %d: %w", x.id, e)
			}
			switch {
			case raced:
				r.Raced++
				continue
			case low:
				r.LowGain++
				continue
			}
			r.Selected++
			r.Verified += int64(delta)
			if !opt.DryRun {
				r.Committed++
				r.Saved += int64(delta)
			}
			if opt.FreeBytes > 0 {
				sinceMeasure += int64(delta)
				if sinceMeasure >= min(int64(16<<20), r.Shortfall) {
					if err = s.reclaimMeasure(ctx, r); err != nil {
						return err
					}
					sinceMeasure = 0
				}
			} else {
				r.updateGoal()
			}
			if r.Reached {
				return nil
			}
		}
	}
}
