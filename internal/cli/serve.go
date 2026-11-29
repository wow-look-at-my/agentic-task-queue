package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/daemon"
)

var configPath string

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Run the daemon: take tasks off the queue and give each one a sandbox",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load(configPath)
		if err != nil {
			return err
		}
		return daemon.Run(cmd.Context(), daemon.Options{Config: cfg})
	},
}

var checkCmd = &cobra.Command{
	Use:   "check-config",
	Short: "Read the configuration and report the first problem",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load(configPath)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s is valid: %d repos, %d agents, %d providers, %d sources, %d hosts reachable from a sandbox; state in %s\n",
			configPath, len(cfg.Repos), len(cfg.Agents), len(cfg.Providers), len(cfg.Sources), len(cfg.Egress), cfg.StateDir)
		return nil
	},
}

func init() {
	rootCmd.PersistentFlags().StringVar(&configPath, "config", config.DefaultPath(), "the configuration document")
	rootCmd.AddCommand(serveCmd, checkCmd)
}
