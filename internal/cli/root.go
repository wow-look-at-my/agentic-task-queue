// Package cli holds the command tree. Each command registers itself from its own file.
package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:           "agentic-task-queue",
	Short:         "Run queued tasks through sandboxed coding agents, one at a time",
	SilenceUsage:  true,
	SilenceErrors: true,
}

// Execute runs the command line. The context ends on an interrupt or a terminate signal, and each command then stops in an orderly way.
func Execute(version string) error {
	rootCmd.Version = version
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return rootCmd.ExecuteContext(ctx)
}
