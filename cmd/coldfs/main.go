//go:build linux || darwin || windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/bianyh/coldfs/internal/cli"
)

var version = "dev"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, version)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "coldfs:", err)
		os.Exit(1)
	}
}
