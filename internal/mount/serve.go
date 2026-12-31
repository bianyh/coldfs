package mount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/bianyh/coldfs/internal/store"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

type Options struct {
	Policy                          store.Policy
	ReadOnly, NoExec, NoScan, Debug bool
}

func View(dir, point string) (string, error) {
	p, err := guard.Path(point, false)
	if err != nil {
		return "", err
	}
	if err = guard.Separate(p, dir); err != nil {
		return "", err
	}
	if err = guard.Empty(p); err != nil {
		return "", err
	}
	return p, nil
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
	// With a locked goroutine the thread-local nice value does not
	// leak to FUSE callbacks. Go discards the thread on goroutine exit.
	runtime.LockOSThread()
	_ = unix.Setpriority(unix.PRIO_PROCESS, unix.Gettid(), 10)
	trigger := make(chan os.Signal, 1)
	signal.Notify(trigger, syscall.SIGUSR1)
	defer signal.Stop(trigger)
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

// A one-way, owner-only Unix socket reports volatile counters. It accepts
// no commands or path arguments, and opens no network ports.
const socketName = "runtime.sock"

// Use the directory descriptor to keep long store paths within sockaddr_un.
func socketPath(d *os.File) string { return fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), socketName) }
func Runtime(dir string) *Health {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	conn, err := net.DialTimeout("unix", socketPath(d), 500*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	var h Health
	if json.NewDecoder(conn).Decode(&h) != nil {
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
	path := socketPath(d)
	if info, e := os.Lstat(path); e == nil && info.Mode()&os.ModeSocket != 0 {
		if err = os.Remove(path); err != nil {
			log.Printf("metrics: %v", err)
			return
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		log.Printf("metrics: %v", err)
		return
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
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
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = json.NewEncoder(conn).Encode(h)
		conn.Close()
	}
}

func Serve(ctx context.Context, s *store.Store, point string, opt Options) error {
	if os.Geteuid() == 0 {
		return errors.New("mount as the unprivileged store owner, not root")
	}
	if err := opt.Policy.Validate(); err != nil {
		return err
	}
	if err := s.Ready(); err != nil {
		return err
	}
	mp, err := View(s.Dir, point)
	if err != nil {
		return err
	}
	if !opt.ReadOnly {
		if err = s.Reap(ctx); err != nil {
			return err
		}
	}
	args := []string{"default_permissions", "nodev", "nosuid"}
	if opt.ReadOnly {
		args = append(args, "ro")
	}
	if opt.NoExec {
		args = append(args, "noexec")
	}
	// Leave EnableLocks disabled: there is only one mount and the local
	// Linux VFS arbitrates flock and POSIX byte range locks for all callers.
	opts := &fuse.MountOptions{Name: "coldfs", FsName: "coldfs", Options: args, DisableReadDirPlus: true,
		MaxWrite: 1 << 20, MaxReadAhead: 512 << 10, MaxBackground: 16, MaxInflightRequestBytes: 32 << 20, Debug: opt.Debug}
	server, err := fuse.NewServer(New(s, opt.ReadOnly), mp, opts)
	if err != nil {
		return fmt.Errorf("mount %q: %w (check /dev/fuse, fusermount3 and mount permissions)", mp, err)
	}
	done := make(chan struct{})
	go func() { server.Serve(); close(done) }()
	if err = server.WaitMount(); err != nil {
		if e := server.Unmount(); e != nil {
			log.Printf("mount startup failed, waiting for manual unmount: %v", e)
		}
		<-done
		return err
	}
	log.Printf("serving %q via %q", filepath.Base(s.Dir), mp)
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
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
	select {
	case <-done:
	case <-ctx.Done():
		for {
			if err = server.Unmount(); err == nil {
				<-done
				break
			}
			log.Printf("cannot unmount yet: %v; close open files to finish shutdown", err)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				continue
			}
			break
		}
	}
	cancel()
	wg.Wait()
	if opt.ReadOnly {
		return nil
	}
	return s.FinishMount()
}
