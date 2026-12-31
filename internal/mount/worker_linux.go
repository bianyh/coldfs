package mount

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const noAtime = unix.O_NOATIME

// Use the directory descriptor to keep long store paths within sockaddr_un.
func socketPath(d *os.File, _ bool) (string, error) {
	return fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), socketName), nil
}

func prepareWorker() (<-chan os.Signal, func()) {
	// With a locked goroutine the thread-local nice value does not
	// leak to FUSE callbacks. Go discards the thread on goroutine exit.
	runtime.LockOSThread()
	_ = unix.Setpriority(unix.PRIO_PROCESS, unix.Gettid(), 10)
	trigger := make(chan os.Signal, 1)
	signal.Notify(trigger, syscall.SIGUSR1)

	return trigger, func() { signal.Stop(trigger) }
}
