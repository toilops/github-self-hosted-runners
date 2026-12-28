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
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGUSR1)
	os.Exit(cli.Execute(context.Background(), sigs))
}
