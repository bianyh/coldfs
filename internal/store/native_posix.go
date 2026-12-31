//go:build linux || darwin

package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const supportsSymlinks = true

func sqlitePath(path string) string { return path }

func lockStore(dir string, ro bool) (*os.File, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if !ro {
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) {
				err = ErrBusy
			}
			return nil, errors.Join(err, f.Close())
		}
	}
	return f, nil
}

func allocatedBytes(_ string, fi os.FileInfo) (int64, error) {
	return fi.Sys().(*syscall.Stat_t).Blocks * 512, nil
}
func openForSync(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
}
func prepareSparse(_ *os.File, _ Node) error { return nil }
func setExportAttr(f *os.File, attr string, data []byte) error {
	return unix.Fsetxattr(int(f.Fd()), attr, data, 0)
}

func linkTimes(path string, n Node) error {
	times := []unix.Timespec{unix.NsecToTimespec(n.Atime), unix.NsecToTimespec(n.Mtime)}
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW)
}

func posixStat(st unix.Stat_t) sourceInfo {
	return sourceInfo{Dev: uint64(st.Dev), Ino: st.Ino, Nlink: uint64(st.Nlink), Mode: uint32(st.Mode), Uid: int64(st.Uid),
		Size: st.Size, Blocks: st.Blocks, Atime: st.Atim.Nano(), Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano()}
}

func sourceStat(f *os.File, out *sourceInfo) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	*out = posixStat(st)
	return nil
}
func statChild(dir *os.File, name string, out *sourceInfo) error {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	*out = posixStat(st)
	return nil
}
func readSourceLink(dir *os.File, name string, buf []byte) (int, error) {
	return unix.Readlinkat(int(dir.Fd()), name, buf)
}
func nextData(f *os.File, pos int64) (int64, error) {
	return unix.Seek(int(f.Fd()), pos, unix.SEEK_DATA)
}
func syncDir(p string) error {
	dir, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func spaceAt(path string) (storageInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return storageInfo{}, err
	}
	return volumeSpace(st.Blocks, st.Bavail, int64(st.Bsize))
}

func hostXattrs(f *os.File) (map[string][]byte, error) {
	fd := int(f.Fd())
	n, err := unix.Flistxattr(fd, nil)
	if errors.Is(err, unix.ENOTSUP) || n == 0 && err == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	n, err = unix.Flistxattr(fd, buf)
	if err != nil {
		return nil, err
	}
	attrs := map[string][]byte{}
	for _, name := range strings.Split(string(buf[:n]), "\x00") {
		if name == "" {
			continue
		}
		if !validAttr(name) {
			return nil, fmt.Errorf("unsupported extended attribute %q", name)
		}
		size, e := unix.Fgetxattr(fd, name, nil)
		if e != nil {
			return nil, e
		}
		data := make([]byte, size)
		if _, e = unix.Fgetxattr(fd, name, data); e != nil {
			return nil, e
		}
		attrs[name] = data
	}
	return attrs, nil
}
