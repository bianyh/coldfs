package store

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func publish(tmp, out string) error {
	return unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, out, unix.RENAME_NOREPLACE)
}
func finishExport(f *os.File, _ string, n Node) error {
	fd := int(f.Fd())
	if err := unix.Fchmod(fd, n.Mode&01777); err != nil {
		return err
	}
	times := []unix.Timespec{unix.NsecToTimespec(n.Atime), unix.NsecToTimespec(n.Mtime)}
	if err := unix.UtimesNanoAt(fd, "", times, unix.AT_EMPTY_PATH); err != nil {
		return err
	}
	return f.Sync()
}
func openSource(dir *os.File, name string, directory bool) (*os.File, error) {
	dirfd := unix.AT_FDCWD
	if dir != nil {
		dirfd = int(dir.Fd())
	}
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NOATIME | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	how := unix.OpenHow{Flags: uint64(flags), Resolve: unix.RESOLVE_NO_SYMLINKS}
	if dir != nil {
		how.Resolve |= unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV
	}
	fd, err := unix.Openat2(dirfd, name, &how)
	if err != nil {
		return nil, fmt.Errorf("openat2 %q: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}
