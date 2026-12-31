// Package guard confines operator-selected paths. Store data never supplies a host path.
package guard

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var system = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/proc", "/root", "/run", "/sbin", "/snap", "/sys", "/usr", "/var/lib", "/var/run", "/var/log", "/var/spool", "/var/cache", "/lost+found"}

// Contains compares path components, not common string prefixes.
func Contains(parent, child string) bool {
	return parent == child || parent == "/" || strings.HasPrefix(child, parent+"/")
}

func Separate(a, b string) error {
	if Contains(a, b) || Contains(b, a) {
		return fmt.Errorf("directories must be disjoint: %q and %q", a, b)
	}
	return nil
}

func allowed(path string) error {
	if path == "/" || path == "/var" || path == "/home" || path == "/mnt" || path == "/tmp" || path == "/opt" || path == "/media" {
		return fmt.Errorf("refusing system or shared directory %q", path)
	}
	for _, p := range system {
		if Contains(p, path) {
			return fmt.Errorf("protected system path %q", p)
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "/" {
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
	if !newDir && st.Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("directory %q must belong to the current user", p)
	}
	if err = checkMount(p); err != nil {
		return "", err
	}
	return p, nil
}

// Reject mounted subtrees (including same-device bind mounts). Also check the
// underlying filesystem path for aliases of protected directories.
func checkMount(path string) error {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) < 6 {
			return errors.New("invalid mountinfo")
		}
		decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
		root, mp := decode.Replace(fields[3]), decode.Replace(fields[4])
		if Contains(path, mp) {
			return fmt.Errorf("mount at or below %q: %q", path, mp)
		}
		if mp != "/" && root != "/" && Contains(mp, path) {
			if err := allowed(filepath.Join(root, strings.TrimPrefix(path, mp))); err != nil {
				return err
			}
		}
	}
	return scan.Err()
}

func Empty(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if names, err := f.Readdirnames(1); len(names) != 0 {
		return fmt.Errorf("directory %q is not empty", path)
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// SecureDir checks permissions on an existing private store.
func SecureDir(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0077 != 0 || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("expected a private store owned by this user (chmod 700): %q", path)
	}
	return nil
}

// ValidName is also checked on export: even a damaged database must not turn
// a directory entry into a path traversal.
func ValidName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return syscall.EINVAL
	}
	if len(name) > 255 {
		return syscall.ENAMETOOLONG
	}
	return nil
}
