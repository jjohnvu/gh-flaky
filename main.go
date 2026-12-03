// Command gh-flaky is a GitHub CLI extension that finds flaky GitHub Actions
// jobs and the CI time they waste.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/jjohnvu/gh-flaky/internal/cli"
)

func main() {
	// The first Ctrl-C cancels ctx so work can stop cleanly and keep what it
	// has cached. Restoring default signal handling as soon as that happens
	// lets a second Ctrl-C end the process immediately.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	context.AfterFunc(ctx, stop)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
