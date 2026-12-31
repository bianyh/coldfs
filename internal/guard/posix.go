//go:build linux || darwin

package guard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

var system = []string{
	"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/proc",
	"/root", "/run", "/sbin", "/snap", "/sys", "/usr", "/var/lib",
	"/var/run", "/var/log", "/var/spool", "/var/cache", "/lost+found",
}

func allowed(path string) error {
	if err := platformAllowed(path); err != nil {
		return err
	}
	if path == "/" || path == "/var" || path == "/home" || path == "/mnt" || path == "/tmp" || path == "/opt" || path == "/media" {
		return fmt.Errorf("refusing system or shared directory %q", path)
	}
	for _, p := range system {
		if Contains(normalizePath(p), path) {
			return fmt.Errorf("protected system path %q", p)
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "/" {
		h = normalizePath(h)
		if path == h {
			return errors.New("refusing the entire home directory")
		}
		for _, sub := range []string{".ssh", ".gnupg", ".config", ".local/share/systemd", ".aws", ".kube"} {
			if Contains(filepath.Join(h, sub), path) {
				return fmt.Errorf("protected user path %q", sub)
			}
		}
	}
	return nil
}

// Path resolves an existing directory or the parent of a new directory.
// Reject aliases instead of silently managing an unexpected directory.
func Path(arg string, newDir bool) (string, error) {
	if arg == "" {
		return "", errors.New("empty path")
	}
	p, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	p = normalizePath(p)
	if err = allowed(p); err != nil {
		return "", err
	}
	existing := p
	if newDir {
		existing = filepath.Dir(p)
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	if real != existing {
		return "", fmt.Errorf("symlink in %q, use the canonical path %q", existing, real)
	}
	var st unix.Stat_t
	if err = unix.Stat(existing, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return "", syscall.ENOTDIR
	}
	if !newDir && int64(st.Uid) != int64(os.Geteuid()) {
		return "", fmt.Errorf("directory %q must belong to the current user", p)
	}
	if err = checkMount(p); err != nil {
		return "", err
	}
	return p, nil
}

// SecureDir checks permissions on an existing private store.
func SecureDir(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0077 != 0 || int64(st.Uid) != int64(os.Geteuid()) {
		return fmt.Errorf("expected a private store owned by this user (chmod 700): %q", path)
	}
	return nil
}

func PrivateDir(dir string) error                { return os.Mkdir(dir, 0700) }
func TempDir(dir, prefix string) (string, error) { return os.MkdirTemp(dir, prefix) }
func StoreFile(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if int64(st.Uid) != int64(os.Geteuid()) || st.Nlink != 1 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 {
		return fmt.Errorf("unsafe store file %q", filepath.Base(path))
	}
	return nil
}
