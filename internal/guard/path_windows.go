package guard

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func CurrentUser() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil, errors.New("run ColdFS in the user's own session")
	}
	return u.User.Sid, nil
}

func ownedBy(sid, user *windows.SID) bool {
	// Elevated Windows tokens can default the owner of newly created files
	// to the local Administrators group. Private DACL checks still apply.
	return sid.Equals(user) || (sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) && windows.GetCurrentProcessToken().IsElevated())
}

func OwnsHandle(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	user, err := CurrentUser()
	if err != nil {
		return err
	}
	if !ownedBy(owner, user) {
		return errors.New("foreign-owned file or directory")
	}
	return nil
}

// OpenMetadata never follows a final junction, symlink or cloud placeholder.
func OpenMetadata(path string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

func allowedWindows(path string) error {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(path) || len(path) <= 3 {
		return errors.New("use a subdirectory on a local drive")
	}
	for _, name := range strings.Split(path[3:], "\\") {
		if !WindowsName(name) {
			return fmt.Errorf("unsafe Windows path component %q", name)
		}
	}
	system, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return err
	}
	for _, root := range []string{system, os.Getenv("ProgramData"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramW6432")} {
		if root != "" && Contains(filepath.Clean(root), path) {
			return fmt.Errorf("protected Windows directory %q", root)
		}
	}
	for _, name := range []string{"Windows", "Program Files", "Program Files (x86)", "ProgramData", "System Volume Information", "$Recycle.Bin", "Recovery", "Boot", "EFI", "PerfLogs", "WindowsApps", "Documents and Settings"} {
		if Contains(volume+"\\"+name, path) {
			return fmt.Errorf("protected Windows directory %q", name)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if strings.EqualFold(path, home) || strings.EqualFold(path, volume+"\\Users") {
		return errors.New("refusing an entire user profile or profiles root")
	}
	for _, sub := range []string{".ssh", ".gnupg", ".aws", ".kube", ".config", "AppData\\Roaming\\Microsoft", "AppData\\Local\\Microsoft"} {
		if Contains(filepath.Join(home, sub), path) {
			return fmt.Errorf("protected profile directory %q", sub)
		}
	}
	for _, sub := range []string{"AppData", "AppData\\Local", "AppData\\Roaming", "AppData\\LocalLow"} {
		if strings.EqualFold(filepath.Join(home, sub), path) {
			return errors.New("refusing application data root")
		}
	}
	return nil
}

func Path(arg string, newDir bool) (string, error) {
	if arg == "" || strings.HasPrefix(filepath.FromSlash(arg), "\\\\") || (filepath.VolumeName(arg) != "" && !filepath.IsAbs(arg)) {
		return "", errors.New("empty, device, network or drive-relative paths are unsupported")
	}
	p, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	if err = allowedWindows(p); err != nil {
		return "", err
	}
	existing := p
	if newDir {
		existing = filepath.Dir(p)
	}
	if err = LocalStorage(existing); err != nil {
		return "", err
	}
	// Validate every component, including mount points and UNC redirections.
	for sub := existing; len(sub) > 3; sub = filepath.Dir(sub) {
		name, e := windows.UTF16PtrFromString(sub)
		if e != nil {
			return "", e
		}
		attr, e := windows.GetFileAttributes(name)
		if e != nil {
			return "", e
		}
		if attr&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return "", fmt.Errorf("reparse point in %q", sub)
		}
		if attr&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return "", syscall.ENOTDIR
		}
	}
	h, err := OpenMetadata(existing)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	const capacity = 32768
	buf := make([]uint16, capacity)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], capacity, 0)
	if err != nil {
		return "", err
	}
	if n == 0 || n >= capacity {
		return "", syscall.ENAMETOOLONG
	}
	real := strings.TrimPrefix(windows.UTF16ToString(buf[:n]), "\\\\?\\")
	if !strings.EqualFold(existing, real) {
		// Windows commonly abbreviates the username in TEMP. Reject drive aliases,
		// resolve short names only after checking all components, then recheck
		// the canonical path against the protected directories.
		if !strings.EqualFold(filepath.VolumeName(real), filepath.VolumeName(existing)) {
			return "", errors.New("drive alias is not a canonical local path")
		}
		p = real
		if newDir {
			p = filepath.Join(real, filepath.Base(arg))
		}
		if err = allowedWindows(p); err != nil {
			return "", err
		}
	}
	if !newDir {
		if err = OwnsHandle(h); err != nil {
			return "", fmt.Errorf("%q: %w", p, err)
		}
	}
	return p, nil
}

func LocalStorage(dir string) error {
	drive := filepath.VolumeName(dir)
	if len(drive) != 2 || drive[1] != ':' {
		return errors.New("expected a local drive")
	}
	root, err := windows.UTF16PtrFromString(drive + "\\")
	if err != nil {
		return err
	}
	typ := windows.GetDriveType(root)
	if typ != windows.DRIVE_FIXED && typ != windows.DRIVE_REMOVABLE {
		return errors.New("ColdFS requires local NTFS storage")
	}
	var format [64]uint16
	if err = windows.GetVolumeInformation(root, nil, 0, nil, nil, nil, &format[0], uint32(len(format))); err != nil {
		return err
	}
	if !strings.EqualFold(windows.UTF16ToString(format[:]), "NTFS") {
		return errors.New("Windows stores and migration directories require NTFS")
	}
	return nil
}

// Supply a protected DACL at creation so that no inherited sharing permission
// is ever present, even briefly. Child files inherit this restriction.
func PrivateDir(dir string) error {
	user, err := CurrentUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + user.String() + "D:P(A;OICI;FA;;;" + user.String() + ")(A;OICI;FA;;;SY)")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	if err = windows.CreateDirectory(path, &sa); err != nil {
		return &os.PathError{Op: "mkdir", Path: dir, Err: err}
	}
	return SecureDir(dir)
}
func TempDir(parent, prefix string) (string, error) {
	for range 8 {
		dir := filepath.Join(parent, prefix+rand.Text())
		if err := PrivateDir(dir); err == nil {
			return dir, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return "", os.ErrExist
}

func SecureDir(path string) error { return privateObject(path, true) }
func StoreFile(path string) error { return privateObject(path, false) }
func privateObject(path string, directory bool) error {
	h, err := OpenMetadata(path)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var st windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &st); err != nil {
		return err
	}
	if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (st.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory || (!directory && st.NumberOfLinks != 1) {
		return fmt.Errorf("unsafe store object %q", filepath.Base(path))
	}
	if err = OwnsHandle(h); err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if acl == nil || acl.AceCount == 0 {
		return errors.New("missing private store ACL")
	}
	user, err := CurrentUser()
	if err != nil {
		return err
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err = windows.GetAce(acl, i, &ace); err != nil {
			return err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return errors.New("unexpected store access rule")
		}
		// GetAce returns an ACCESS_ALLOWED_ACE whose variable-length SID starts
		// at SidStart and is owned by the descriptor. Check that its fixed
		// header and all 32-bit subauthorities fit before invoking SID APIs.
		const sidOffset = int(unsafe.Offsetof(windows.ACCESS_ALLOWED_ACE{}.SidStart))
		remaining := int(ace.Header.AceSize) - sidOffset
		if remaining < 8 || 8+4*int((ace.SidStart>>8)&0xff) > remaining {
			return errors.New("truncated store access rule")
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsValid() {
			return errors.New("invalid store access SID")
		}
		if !sid.Equals(user) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return errors.New("store ACL must allow only the current user and SYSTEM")
		}
	}
	return nil
}
