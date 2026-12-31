//go:build linux || darwin

package mount

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/bianyh/coldfs/internal/store"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func View(dir, point string, disjoint ...string) (string, error) {
	p, err := guard.Path(point, false)
	if err != nil {
		return "", err
	}
	if err = guard.Separate(p, dir); err != nil {
		return "", err
	}
	for _, other := range disjoint {
		if err = guard.Separate(other, p); err != nil {
			return "", err
		}
	}
	if err = guard.Empty(p); err != nil {
		return "", err
	}
	return p, nil
}

// A one-way, owner-only Unix socket reports volatile counters. It accepts
// no commands or path arguments, and opens no network ports.
const socketName = "runtime.sock"

func dialStatus(d *os.File) (net.Conn, error) {
	path, err := socketPath(d, false)
	if err != nil {
		return nil, err
	}
	return net.DialTimeout("unix", path, 500*time.Millisecond)
}
func listenStatus(d *os.File) (net.Listener, error) {
	path, err := socketPath(d, true)
	if err != nil {
		return nil, err
	}
	if info, e := os.Lstat(path); e == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", path)
}

func Serve(ctx context.Context, s *store.Store, point string, opt Options) error {
	if os.Geteuid() == 0 {
		return errors.New("mount as the unprivileged store owner, not root")
	}
	if err := opt.Validate(); err != nil {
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
		return fmt.Errorf("mount %q: %w (check coldfs doctor and mount permissions)", mp, err)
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
	wait := startWorkers(workerCtx, s, opt)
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
	wait()
	if opt.ReadOnly {
		return nil
	}
	return s.FinishMount()
}
