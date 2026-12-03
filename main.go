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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
