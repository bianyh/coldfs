package mount

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/bianyh/coldfs/internal/guard"
)

const noAtime = 0

// Darwin's sockaddr_un has just 104 bytes for a path. Even a default
// temporary directory can be too long. Identify the open store by its file
// identity, inside an owner-only directory on the system sticky volume.
func socketPath(d *os.File, create bool) (string, error) {
	base := fmt.Sprintf("/private/tmp/.coldfs-status-%d", os.Geteuid())
	if create {
		if err := os.Mkdir(base, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	if err := guard.SecureDir(base); err != nil {
		return "", err
	}
	info, err := d.Stat()
	if err != nil {
		return "", err
	}
	st := info.Sys().(*syscall.Stat_t)
	return filepath.Join(base, fmt.Sprintf("%x-%x-%s", uint32(st.Dev), st.Ino, socketName)), nil
}

func prepareWorker() (<-chan os.Signal, func()) {
	trigger := make(chan os.Signal, 1)
	signal.Notify(trigger, syscall.SIGUSR1)
	return trigger, func() { signal.Stop(trigger) }
}
