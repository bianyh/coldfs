package guard

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func platformAllowed(string) error  { return nil }
func normalizePath(p string) string { return p }

var decodePath = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")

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
		root, mp := decodePath.Replace(fields[3]), decodePath.Replace(fields[4])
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

// LocalStorage rejects known remote and stacked FUSE filesystems. SQLite's
// WAL relies on same-host shared memory, locking and fsync semantics.
func LocalStorage(dir string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	switch st.Type {
	case unix.NFS_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.FUSE_SUPER_MAGIC, unix.V9FS_MAGIC:
		return errors.New("store must reside on a local filesystem with reliable locks and fsync")
	}
	return nil
}

// MountedView reads procfs instead of stat'ing a disconnected FUSE endpoint.
func MountedView(arg string) (string, error) {
	p, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	if err = allowed(p); err != nil {
		return "", err
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, 1<<20)
	found := false
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) < 10 || decodePath.Replace(fields[4]) != p {
			continue
		}
		// Reject stacked and bind-mounted views, even when their source is another ColdFS mount.
		if found || fields[3] != "/" || fields[len(fields)-3] != "fuse.coldfs" || fields[len(fields)-2] != "coldfs" {
			return "", errors.New("not a single ColdFS mount")
		}
		if !strings.Contains(","+fields[len(fields)-1]+",", fmt.Sprintf(",user_id=%d,", os.Geteuid())) {
			return "", errors.New("mount does not belong to this user")
		}
		found = true
	}
	if err = scan.Err(); err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("no ColdFS mount at this path")
	}
	return p, nil
}
