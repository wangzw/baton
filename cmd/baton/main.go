// Command baton keeps the quota of several Claude Code accounts up to date and
// prints it.
package main

import (
	"context"
	"os"
	"syscall"

	"github.com/vislake/speed/pkg/hostrun"

	"github.com/wangzw/baton/internal/cli"
)

func main() {
	ctx, stop := hostrun.SignalContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := cli.Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}
