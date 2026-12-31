package mount

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/bianyh/coldfs/internal/store"
)

type Options struct {
	Policy                          store.Policy
	ReadOnly, NoExec, NoScan, Debug bool
}

func (o Options) Validate() error {
	if runtime.GOOS == "windows" && o.NoExec {
		return errors.New("WinFsp cannot enforce --noexec on this volume")
	}
	return o.Policy.Validate()
}

type Health struct {
	Paused      bool             `json:"paused_for_load"`
	PID         int              `json:"pid"`
	ReadOnly    bool             `json:"read_only"`
	Running     bool             `json:"scan_running"`
	LastScan    time.Time        `json:"last_scan"`
	Report      store.ScanReport `json:"last_report"`
	Error       string           `json:"last_error,omitempty"`
	CacheHits   uint64           `json:"cache_hits"`
	CacheMisses uint64           `json:"cache_misses"`
	CacheBytes  int64            `json:"cache_bytes"`
}
type service struct {
	sync.Mutex
	health Health
	s      *store.Store
	policy store.Policy
}

func (m *service) maintenance(ctx context.Context) {
	trigger, stop := prepareWorker()
	defer stop()
	for ctx.Err() == nil {
		m.Lock()
		m.health.Running = true
		m.Unlock()
		r, err := m.s.Scan(ctx, m.policy, store.ScanOptions{Background: true, Paused: func(v bool) { m.Lock(); m.health.Paused = v; m.Unlock() }})
		m.Lock()
		m.health.Running = false
		m.health.Paused = false
		m.health.LastScan = time.Now().UTC()
		m.health.Report = r
		m.health.Error = ""
		if err != nil && ctx.Err() == nil {
			m.health.Error = err.Error()
			log.Printf("maintenance: %v", err)
		} else if r.Compressed+r.Promoted > 0 {
			log.Printf("maintenance: compressed %d, promoted %d, net payload savings %d bytes", r.Compressed, r.Promoted, r.Saved)
		}
		m.Unlock()
		select {
		case <-trigger:
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(m.policy.Interval) * time.Second):
		}
	}
}

func (m *service) collect(ctx context.Context) {
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.s.Garbage():
		case <-retry.C:
		}
		if err := m.s.Reap(ctx); err != nil && ctx.Err() == nil {
			log.Printf("reclaim unlinked files: %v", err)
		}
	}
}

func (m *service) flushLoop(ctx context.Context) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := m.s.FlushAccess(); err != nil {
				log.Printf("access accounting: %v", err)
			}
		}
	}
}

func Runtime(dir string) *Health {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	conn, err := dialStatus(d)
	if err != nil {
		return nil
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return nil
	}
	var h Health
	if json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&h) != nil {
		return nil
	}
	return &h
}
func (m *service) report(ctx context.Context) {
	d, err := os.Open(m.s.Dir)
	if err != nil {
		log.Printf("metrics: %v", err)
		return
	}
	defer d.Close()
	ln, err := listenStatus(d)
	if err != nil {
		log.Printf("metrics: %v", err)
		return
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	for {
		conn, e := ln.Accept()
		if e != nil {
			return
		}
		m.Lock()
		h := m.health
		m.Unlock()
		h.CacheHits, h.CacheMisses, h.CacheBytes = m.s.CacheUsage()
		if err = conn.SetWriteDeadline(time.Now().Add(time.Second)); err == nil {
			_ = json.NewEncoder(conn).Encode(h)
		}
		_ = conn.Close()
	}
}

// startWorkers is called once the platform has established a mount.
func startWorkers(workerCtx context.Context, s *store.Store, opt Options) func() {
	m := &service{s: s, policy: opt.Policy, health: Health{PID: os.Getpid(), ReadOnly: opt.ReadOnly}}
	var wg sync.WaitGroup
	wg.Go(func() { m.report(workerCtx) })
	if !opt.ReadOnly {
		wg.Go(func() { m.flushLoop(workerCtx) })
		wg.Go(func() { m.collect(workerCtx) })
		if !opt.NoScan {
			wg.Go(func() { m.maintenance(workerCtx) })
		}
	}
	return wg.Wait
}
