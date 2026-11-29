// Package cli holds the command tree. Each command registers itself from its own file.
package cli

import "github.com/spf13/cobra"

var rootCmd = &cobra.Command{
	Use:           "agentic-task-queue",
	Short:         "Run queued tasks through sandboxed coding agents, one at a time",
	SilenceUsage:  true,
	SilenceErrors: true,
}

// Execute runs the command line.
func Execute() error {
	return rootCmd.Execute()
}
