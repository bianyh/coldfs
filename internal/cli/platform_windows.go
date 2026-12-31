package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/bianyh/coldfs/internal/mount"
)

func doctor(w io.Writer) error {
	path, err := mount.WinFsp()
	if err != nil {
		return fmt.Errorf("WinFsp: %w (offline commands are available)", err)
	}
	fmt.Fprintf(w, "Windows: WinFsp loaded from %q. Use an unused drive letter in this session.\n", path)
	return nil
}
func unmount(ctx context.Context, point string, _ io.Writer) error { return mount.Unmount(ctx, point) }
