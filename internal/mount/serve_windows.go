package mount

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/bianyh/coldfs/internal/guard"
	"github.com/bianyh/coldfs/internal/store"
	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// cgofuse loads WinFsp by base name. Remove the working directory and
// PATH from the DLL search path and preload the registered system install.
// Leave it loaded for the lifetime of this process.
var WinFsp = sync.OnceValues(func() (string, error) {
	if err := windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32); err != nil {
		return "", err
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, "Software\\WinFsp", registry.READ|registry.WOW64_32KEY)
	if err != nil {
		return "", fmt.Errorf("locate WinFsp in HKLM: %w", err)
	}
	defer key.Close()
	path, typ, err := key.GetStringValue("InstallDir")
	if err != nil {
		return "", err
	}
	if typ != registry.SZ || !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 {
		return "", errors.New("invalid WinFsp InstallDir")
	}
	suffix := map[string]string{"amd64": "x64", "arm64": "a64"}[runtime.GOARCH]
	if suffix == "" {
		return "", errors.New("unsupported WinFsp architecture")
	}
	dll := filepath.Join(path, "bin", "winfsp-"+suffix+".dll")
	handle, err := windows.LoadLibraryEx(dll, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return "", err
	}
	for _, name := range []string{"fsp_fuse_main_real", "fsp_fuse_exit", "fsp_fuse_get_context", "fsp_fuse_opt_parse", "fsp_fuse_opt_free_args"} {
		if _, err = windows.GetProcAddress(handle, name); err != nil {
			return "", fmt.Errorf("missing WinFsp export %s: %w", name, err)
		}
	}
	return dll, nil
})

func prepareWorker() (<-chan os.Signal, func()) { return nil, func() {} }

func pipeName(d *os.File, user *windows.SID) string {
	sum := sha256.Sum256([]byte(user.String() + "\x00" + strings.ToUpper(filepath.Clean(d.Name()))))
	return fmt.Sprintf("\\\\.\\pipe\\coldfs-status-%x", sum)
}

func listenStatus(d *os.File) (net.Listener, error) {
	user, err := guard.CurrentUser()
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(pipeName(d, user), &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + user.String() + ")"})
}
func dialStatus(d *os.File) (net.Conn, error) {
	user, err := guard.CurrentUser()
	if err != nil {
		return nil, err
	}
	timeout := 500 * time.Millisecond
	return winio.DialPipe(pipeName(d, user), &timeout)
}

func letter(point string) (string, error) {
	point = strings.ToUpper(strings.TrimSuffix(filepath.FromSlash(point), "\\"))
	if len(point) != 2 || point[1] != ':' || point[0] < 'D' || point[0] > 'Z' {
		return "", errors.New("expected a drive letter from D: to Z:")
	}
	return point, nil
}

func View(_ string, point string, _ ...string) (string, error) {
	mp, err := letter(point)
	if err != nil {
		return "", err
	}
	drives, err := windows.GetLogicalDrives()
	if err != nil {
		return "", err
	}
	if drives&(1<<(mp[0]-'A')) != 0 {
		return "", fmt.Errorf("drive %s is already in use", mp)
	}
	return mp, nil
}

func stopID(mp string, user *windows.SID) *uint16 {
	return windows.StringToUTF16Ptr("Local\\ColdFS-Unmount-" + user.String() + "-" + mp[:1])
}

func stopEvent(mp string, user *windows.SID) (windows.Handle, error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.String() + ")")
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateEvent(&sa, 1, 0, stopID(mp, user))
	if err != nil && h != 0 {
		return 0, errors.Join(err, windows.CloseHandle(h))
	}
	return h, err
}

// Unmount can only signal an instance in this user's logon session. It
// never invokes a generic volume removal tool, even if the drive is busy.
func Unmount(ctx context.Context, point string) error {
	mp, err := letter(point)
	if err != nil {
		return err
	}
	user, err := guard.CurrentUser()
	if err != nil {
		return err
	}
	id := stopID(mp, user)
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, id)
	if err != nil {
		return fmt.Errorf("no matching ColdFS volume on %s in this session: %w", mp, err)
	}
	err = errors.Join(windows.SetEvent(h), windows.CloseHandle(h))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s to detach: %w", mp, ctx.Err())
		case <-time.After(100 * time.Millisecond):
			h, err = windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, id)
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
				return nil
			}
			if err != nil {
				return err
			}
			if err = windows.CloseHandle(h); err != nil {
				return err
			}
		}
	}
}

func (d *drive) Statfs(_ string, st *fuse.Statfs_t) int {
	path, err := windows.UTF16PtrFromString(d.s.Dir)
	if err != nil {
		return -fuse.EIO
	}
	var free, total uint64
	if err = windows.GetDiskFreeSpaceEx(path, &free, &total, nil); err != nil {
		return -fuse.EIO
	}
	*st = fuse.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: total / 4096, Bfree: free / 4096, Bavail: free / 4096, Namemax: 255}
	return 0
}

func Serve(ctx context.Context, s *store.Store, point string, opt Options) error {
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
	if _, err = WinFsp(); err != nil {
		return fmt.Errorf("WinFsp: %w", err)
	}
	user, err := guard.CurrentUser()
	if err != nil {
		return err
	}
	event, err := stopEvent(mp, user)
	if err != nil {
		return fmt.Errorf("reserve %s: %w", mp, err)
	}
	defer windows.CloseHandle(event)
	if !opt.ReadOnly {
		if err = s.Reap(ctx); err != nil {
			return err
		}
	}
	d, err := newDrive(ctx, s, opt.ReadOnly)
	if err != nil {
		return err
	}
	host := fuse.NewFileSystemHost(d)
	host.SetCapCaseInsensitive(true)
	host.SetCapReaddirPlus(true)
	host.SetCapOpenTrunc(true)
	host.SetUseIno(true)
	rights := "FA"
	if opt.ReadOnly {
		rights = "FRFX"
	}
	args := []string{"-o", "uid=-1,gid=-1,FileSystemName=ColdFS,volname=ColdFS,FileSecurity=D:P(A;;" + rights + ";;;" + user.String() + ")"}
	if opt.Debug {
		args = append(args, "-d")
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-done:
			return
		case <-d.ready:
		}
		log.Printf("serving %q via %s", filepath.Base(s.Dir), mp)
		wait := startWorkers(workerCtx, s, opt)
		defer wait()
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
			case <-tick.C:
				state, e := windows.WaitForSingleObject(event, 0)
				if e == nil && state == uint32(windows.WAIT_TIMEOUT) {
					continue
				}
				if e != nil {
					log.Printf("unmount signal: %v", e)
				}
			}
			cancel()
			d.lifecycle.Lock()
			if !d.stopped {
				host.Unmount()
			}
			d.lifecycle.Unlock()
			return
		}
	})
	ok := host.Mount(mp, args)
	cancel()
	close(done)
	wg.Wait()
	if !ok {
		err = fmt.Errorf("WinFsp could not serve %s (check the driver, session and drive letter)", mp)
	}
	if !opt.ReadOnly {
		err = errors.Join(err, s.FinishMount())
	}
	return err
}
