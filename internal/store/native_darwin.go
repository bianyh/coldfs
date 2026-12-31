package store

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func publish(tmp, out string) error { return unix.RenamexNp(tmp, out, unix.RENAME_EXCL) }

func finishExport(f *os.File, path string, n Node) error {
	if err := unix.Fchmod(int(f.Fd()), n.Mode&01777); err != nil {
		return err
	}
	if err := linkTimes(path, n); err != nil {
		return err
	}
	return f.Sync()
}

func openSource(dir *os.File, name string, directory bool) (*os.File, error) {
	fd := unix.AT_FDCWD
	if dir != nil {
		fd = int(dir.Fd())
	}
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW_ANY
	if directory {
		flags |= unix.O_DIRECTORY
	}
	next, err := unix.Openat(fd, name, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("openat %q: %w", name, err)
	}
	if dir != nil {
		var p, c unix.Stat_t
		if err = unix.Fstat(fd, &p); err == nil {
			err = unix.Fstat(next, &c)
		}
		if err == nil && p.Dev != c.Dev {
			err = unix.EXDEV
		}
		if err != nil {
			unix.Close(next)
			return nil, err
		}
	}
	return os.NewFile(uintptr(next), name), nil
}
