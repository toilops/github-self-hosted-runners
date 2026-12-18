// Command ghsr runs hardened, ephemeral GitHub Actions self-hosted runners
// in Docker: one fresh container per job.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/toilops/github-self-hosted-runners/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx)
	stop()
	os.Exit(code)
}
