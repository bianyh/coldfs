//go:build linux

package main

import (
	"context"
	"fmt"
	"github.com/bianyh/coldfs/internal/cli"
	"os"
	"os/signal"
	"syscall"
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
