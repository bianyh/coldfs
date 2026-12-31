package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/bianyh/coldfs/internal/guard"
	"golang.org/x/sys/windows"
)

const supportsSymlinks = false

func sqlitePath(path string) string { return "/" + filepath.ToSlash(path) }

// Directory handles do not support FlushFileBuffers. Publication below uses
// MOVEFILE_WRITE_THROUGH. SQLite handles durable WAL commits separately.
func syncDir(string) error { return nil }

func publish(tmp, out string) error {
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(out)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func lockStore(dir string, ro bool) (*os.File, error) {
	if ro {
		return os.Open(dir)
	}
	name := filepath.Join(dir, "coldfs.lock")
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	if err = guard.StoreFile(name); err == nil {
		err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	}
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			err = ErrBusy
		}
		return nil, errors.Join(err, windows.CloseHandle(h))
	}
	return os.NewFile(uintptr(h), name), nil
}

func spaceAt(path string) (storageInfo, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return storageInfo{}, err
	}
	var free, total, unused uint64
	if err = windows.GetDiskFreeSpaceEx(p, &free, &total, &unused); err != nil {
		return storageInfo{}, err
	}
	return volumeSpace(total, free, 1)
}

func allocation(h windows.Handle) (int64, error) {
	var info [3]int64 // FILE_STANDARD_INFO, AllocationSize at offset zero
	if err := windows.GetFileInformationByHandleEx(h, windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0, fmt.Errorf("FileStandardInfo: %w", err)
	}
	if info[0] < 0 {
		return 0, syscall.EIO
	}
	return info[0], nil
}

func allocatedBytes(path string, _ os.FileInfo) (int64, error) {
	h, err := guard.OpenMetadata(path)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	return allocation(h)
}

func openForSync(path string) (*os.File, error) {
	if err := guard.StoreFile(path); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR, 0)
}

func readSourceLink(_ *os.File, _ string, _ []byte) (int, error) { return 0, syscall.EOPNOTSUPP }
func linkTimes(string, Node) error                               { return syscall.EOPNOTSUPP }
func setExportAttr(_ *os.File, attr string, _ []byte) error {
	return fmt.Errorf("NTFS export cannot represent extended attribute %q", attr)
}

func prepareSparse(f *os.File, n Node) error {
	if n.Size < BlockSize {
		return nil
	}
	var returned uint32
	return windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil)
}

func finishExport(f *os.File, path string, n Node) error {
	if !n.IsDir() {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	if err := os.Chtimes(path, time.Unix(0, n.Atime), time.Unix(0, n.Mtime)); err != nil {
		return err
	}
	if !n.IsDir() && n.Mode&0200 == 0 {
		return os.Chmod(path, 0400)
	}
	return nil
}

func nextData(f *os.File, pos int64) (int64, error) {
	// FSCTL_QUERY_ALLOCATED_RANGES returns the first extent also on
	// ERROR_MORE_DATA. Query only one extent and advance with the importer.
	query := [2]int64{pos, MaxSize - pos}
	var extent [2]int64
	var count uint32
	err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_QUERY_ALLOCATED_RANGES, (*byte)(unsafe.Pointer(&query)), 16, (*byte)(unsafe.Pointer(&extent)), 16, &count, nil)
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return 0, err
	}
	if count == 0 && err == nil {
		return 0, syscall.ENXIO
	}
	if count != 16 {
		return 0, syscall.EIO
	}
	return max(pos, extent[0]), nil
}

func childPath(parent *os.File, name string) (string, error) {
	if parent == nil {
		return name, nil
	}
	if err := guard.ValidName(name); err != nil {
		return "", err
	}
	return filepath.Join(parent.Name(), name), nil
}

func openSource(parent *os.File, name string, directory bool) (*os.File, error) {
	path, err := childPath(parent, name)
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Do not share delete or write access while importing this handle.
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "CreateFile source", Path: path, Err: err}
	}
	var st windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &st); err == nil {
		if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (st.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
			err = errors.New("reparse point or changed file type")
		}
	}
	if err != nil {
		return nil, errors.Join(err, windows.CloseHandle(h))
	}
	return os.NewFile(uintptr(h), path), nil
}

func statChild(parent *os.File, name string, out *sourceInfo) error {
	path, err := childPath(parent, name)
	if err != nil {
		return err
	}
	h, err := guard.OpenMetadata(path)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return statHandle(h, out)
}
func sourceStat(f *os.File, out *sourceInfo) error {
	if err := statHandle(windows.Handle(f.Fd()), out); err != nil {
		return &os.PathError{Op: "stat NTFS source", Path: f.Name(), Err: err}
	}
	return nil
}
func statHandle(h windows.Handle, out *sourceInfo) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("GetFileInformationByHandle: %w", err)
	}
	attr := info.FileAttributes
	if attr&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_ENCRYPTED|windows.FILE_ATTRIBUTE_OFFLINE|
		windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS|windows.FILE_ATTRIBUTE_RECALL_ON_OPEN|windows.FILE_ATTRIBUTE_SYSTEM) != 0 {
		return errors.New("refusing a reparse point, encrypted, cloud-only or system file")
	}
	if err := guard.OwnsHandle(h); err != nil {
		return fmt.Errorf("check source ownership: %w", err)
	}
	mode := uint32(syscall.S_IFREG | 0700)
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	var allocated int64
	if attr&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		mode = syscall.S_IFDIR | 0700
		size = 0
	} else {
		if size < 0 || size > MaxSize {
			return syscall.EFBIG
		}
		if attr&windows.FILE_ATTRIBUTE_READONLY != 0 {
			mode &^= 0200
		}
		var err error
		if allocated, err = allocation(h); err != nil {
			return err
		}
	}
	// FILE_BASIC_INFO.ChangeTime covers metadata edits across a resume.
	// NtQueryInformationFile expects naturally aligned output. A byte
	// array on a Go stack can be unaligned, even on 64-bit Windows.
	var basic [5]uint64
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return fmt.Errorf("FileBasicInfo: %w", err)
	}
	change := windows.Filetime{LowDateTime: uint32(basic[3] & 0xffffffff), HighDateTime: uint32(basic[3] >> 32)}
	*out = sourceInfo{Dev: uint64(info.VolumeSerialNumber), Ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		Nlink: uint64(info.NumberOfLinks), Uid: int64(os.Geteuid()), Mode: mode, Size: size, Blocks: allocated / 512,
		Atime: info.LastAccessTime.Nanoseconds(), Mtime: info.LastWriteTime.Nanoseconds(), Ctime: change.Nanoseconds()}
	return nil
}

// Reject alternate streams (including Zone.Identifier) instead of silently
// dropping security metadata when migrating files to the portable store.
func hostXattrs(f *os.File) (map[string][]byte, error) {
	// FILE_STREAM_INFO with space for the unnamed stream. A longer buffer
	// or multiple entries would imply at least one unsupported named stream.
	var storage [128]uint64
	const capacity = int(unsafe.Sizeof(storage))
	data := unsafe.Slice((*byte)(unsafe.Pointer(&storage)), capacity)
	err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStreamInfo, &data[0], uint32(capacity))
	if errors.Is(err, windows.ERROR_HANDLE_EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("enumerate NTFS streams: %w", err)
	}
	if binary.LittleEndian.Uint32(data[:]) != 0 {
		return nil, errors.New("unsupported NTFS alternate data streams")
	}
	n := binary.LittleEndian.Uint32(data[4:])
	if n == 0 {
		return nil, nil
	}
	if n > uint32(capacity)-24 || n%2 != 0 {
		return nil, errors.New("invalid NTFS stream name")
	}
	text := make([]uint16, n/2)
	for i := range text {
		text[i] = binary.LittleEndian.Uint16(data[24+i*2:])
	}
	if !strings.EqualFold(windows.UTF16ToString(text), "::$DATA") {
		return nil, errors.New("unsupported NTFS alternate data stream")
	}
	return nil, nil
}
