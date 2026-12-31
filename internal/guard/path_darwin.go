package guard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// macOS exposes these two well-known aliases to its private data volume.
// All other symlinks are rejected by Path, including links below this prefix.
func normalizePath(p string) string {
	for _, prefix := range []string{"/tmp", "/var"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return "/private" + p
		}
	}
	return p
}

func platformAllowed(p string) error {
	for _, root := range []string{"/System", "/Library", "/Applications", "/Users/Shared", "/Network", "/cores", "/private/etc", "/private/var/root", "/private/var/db", "/private/var/log", "/private/var/run", "/private/var/vm", "/private/var/spool", "/private/var/audit", "/private/var/at", "/private/var/backups", "/private/var/protected", "/private/var/containers", "/private/var/empty", "/private/var/networkd", "/private/var/Keychains"} {
		if Contains(root, p) {
			return fmt.Errorf("protected macOS directory %q", root)
		}
	}
	for _, root := range []string{"/Users", "/Volumes", "/private", "/private/var", "/private/tmp", "/private/var/tmp", "/private/var/folders"} {
		if strings.EqualFold(p, root) {
			return fmt.Errorf("refusing shared directory %q", root)
		}
	}
	if h, e := os.UserHomeDir(); e == nil && (strings.EqualFold(normalizePath(h), p) || Contains(filepath.Join(normalizePath(h), "Library"), p)) {
		return errors.New("protected home or application data")
	}
	return nil
}

func volumes() ([]unix.Statfs_t, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	v := make([]unix.Statfs_t, n+16)
	n, err = unix.Getfsstat(v, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	if n >= len(v) {
		return nil, errors.New("mount list changed during validation")
	}
	return v[:n], nil
}

func checkMount(path string) error {
	v, err := volumes()
	if err != nil {
		return err
	}
	for _, m := range v {
		point := unix.ByteSliceToString(m.Mntonname[:])
		if Contains(path, point) {
			return fmt.Errorf("nested mount at %q", point)
		}
	}
	return nil
}

func LocalStorage(dir string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	fs := unix.ByteSliceToString(st.Fstypename[:])
	if st.Flags&unix.MNT_LOCAL == 0 || (fs != "apfs" && fs != "hfs") {
		return errors.New("macOS stores require local APFS or HFS+")
	}
	return nil
}

func MountedView(arg string) (string, error) {
	p, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	p = normalizePath(p)
	if err = allowed(p); err != nil {
		return "", err
	}
	v, err := volumes()
	if err != nil {
		return "", err
	}
	for _, m := range v {
		if unix.ByteSliceToString(m.Mntonname[:]) != p {
			continue
		}
		fs := unix.ByteSliceToString(m.Fstypename[:])
		from := unix.ByteSliceToString(m.Mntfromname[:])
		if (fs == "macfuse" || fs == "osxfuse") && (from == "coldfs" || strings.HasPrefix(from, "coldfs@")) && m.Owner == uint32(os.Geteuid()) {
			return p, nil
		}
	}
	return "", errors.New("no matching ColdFS macFUSE volume for this user")
}
