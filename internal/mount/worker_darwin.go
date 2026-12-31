package mount

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

const noAtime = 0

func socketPath(d *os.File) string { return filepath.Join(d.Name(), socketName) }
func prepareWorker() (<-chan os.Signal, func()) {
	trigger := make(chan os.Signal, 1)
	signal.Notify(trigger, syscall.SIGUSR1)
	return trigger, func() { signal.Stop(trigger) }
}
