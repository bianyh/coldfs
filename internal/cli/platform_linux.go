package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/bianyh/coldfs/internal/guard"
	"golang.org/x/sys/unix"
)

func doctor(w io.Writer) error {
	fmt.Fprintf(w, "OS: Linux, UID: %d\n", os.Geteuid())
	var issues []error
	if os.Geteuid() == 0 {
		issues = append(issues, errors.New("run as the store owner without sudo"))
	}
	if err := unix.Access("/dev/fuse", unix.R_OK|unix.W_OK); err != nil {
		issues = append(issues, fmt.Errorf("/dev/fuse: %w", err))
	}
	if p, err := exec.LookPath("fusermount3"); err != nil {
		issues = append(issues, err)
	} else {
		fmt.Fprintln(w, "FUSE helper:", filepath.Clean(p))
	}
	if n, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0); err == nil && n != 0 {
		issues = append(issues, errors.New("NoNewPrivs=1 prevents the setuid mount helper from gaining mount privileges"))
	}
	if len(issues) > 0 {
		return errors.Join(issues...)
	}
	fmt.Fprintln(w, "Prerequisites found. Run the mount integration test to verify kernel policy.")
	return nil
}

func unmount(ctx context.Context, point string, stderr io.Writer) error {
	mp, e := guard.MountedView(point)
	if e != nil {
		return e
	}
	helper := exec.CommandContext(ctx, "fusermount3", "-u", mp)
	helper.Stderr = stderr
	return helper.Run()
}
