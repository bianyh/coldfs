package store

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
	Mode, Uid           uint32
	Size, Blocks        int64
	Atime, Mtime, Ctime int64
}
