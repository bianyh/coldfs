// Package guard confines operator-selected paths and validates file names.
package guard

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Contains compares path components, not common string prefixes.
func Contains(parent, child string) bool {
	if runtime.GOOS != "linux" {
		parent, child = strings.ToUpper(parent), strings.ToUpper(child)
	}
	return parent == child || parent == "/" || strings.HasPrefix(child, parent+string(filepath.Separator))
}

func Separate(a, b string) error {
	if Contains(a, b) || Contains(b, a) {
		return fmt.Errorf("directories must be disjoint: %q and %q", a, b)
	}
	// A parent bind mount can make otherwise different absolute paths
	// overlap. Match existing directory identities along the opposite path.
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		base, err := os.Stat(pair[0])
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for child := pair[1]; child != filepath.Dir(child); child = filepath.Dir(child) {
			st, e := os.Stat(child)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return e
			}
			if os.SameFile(base, st) {
				return fmt.Errorf("overlapping directories: %q and %q", a, b)
			}
		}
	}
	return nil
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

// ValidName is also checked on export: even a damaged database must not turn
// a directory entry into a path traversal.
func ValidName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return syscall.EINVAL
	}
	if runtime.GOOS == "windows" && !WindowsName(name) {
		return syscall.EINVAL
	}
	if len(name) > 255 {
		return syscall.ENAMETOOLONG
	}
	return nil
}

// WindowsName checks one DOS/Win32 component. Avoid device aliases, stream
// names, ambiguous names and characters that would be lost during conversion.
func WindowsName(name string) bool {
	if !utf8.ValidString(name) || name == "" || len(name) > 255 || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || strings.ContainsAny(name, "<>:\"/\\|?*") {
		return false
	}
	for _, c := range name {
		if c < 32 {
			return false
		}
	}
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "AUX", "CON", "CONIN$", "CONOUT$", "PRN", "NUL", "CLOCK$":
		return false
	}
	if strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT") {
		tail := base[3:]
		if utf8.RuneCountInString(tail) == 1 && strings.Contains("0123456789¹²³", tail) {
			return false
		}
	}
	return true
}
