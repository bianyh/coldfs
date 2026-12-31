package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/bianyh/coldfs/internal/guard"
	"golang.org/x/sys/unix"
)

func doctor(w io.Writer) error {
	fmt.Fprintf(w, "OS: macOS, UID: %d\n", os.Geteuid())
	if os.Geteuid() == 0 {
		return errors.New("use an unprivileged account")
	}
	const helper = "/Library/Filesystems/macfuse.fs/Contents/Resources/mount_macfuse"
	if err := unix.Access(helper, unix.X_OK); err != nil {
		return fmt.Errorf("macFUSE mount helper: %w (offline commands are available)", err)
	}
	fmt.Fprintln(w, "macFUSE helper found. Confirm the macOS extension is approved before mounting.")
	return nil
}
func unmount(_ context.Context, point string, _ io.Writer) error {
	p, err := guard.MountedView(point)
	if err != nil {
		return err
	}
	return unix.Unmount(p, 0)
}
