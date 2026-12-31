package store

import (
	"math"
	"math/bits"
	"syscall"
)

// Inode metadata and operation flags have the same representation across
// hosts. Only the adapters translate kernel-specific flags and timestamps.
const (
	modeMask        = 0170000
	RenameNoReplace = 1
	RenameExchange  = 2
	SeekData        = 3
	SeekHole        = 4
	XattrCreate     = 1
	XattrReplace    = 2
)

type sourceInfo struct {
	Dev, Ino, Nlink     uint64
	Mode                uint32
	Uid                 int64
	Size, Blocks        int64
	Atime, Mtime, Ctime int64
}

// Statfs reports blocks on POSIX and bytes on Windows. Preserve integer
// precision near pressure thresholds, even on volumes larger than 2^64/100
// bytes. Free space saturates at the maximum representable byte count.
func volumeSpace(total, available uint64, unit int64) (storageInfo, error) {
	if total == 0 || available > total || unit < 1 {
		return storageInfo{}, syscall.EIO
	}
	hi, lo := bits.Mul64(total-available, 100)
	percent, _ := bits.Div64(hi, lo, total)
	if percent > 100 {
		return storageInfo{}, syscall.EIO
	}
	free := int64(math.MaxInt64)
	if available <= math.MaxInt64 && int64(available) <= math.MaxInt64/unit {
		free = int64(available) * unit
	}
	return storageInfo{free, int(percent)}, nil
}
