// shim.go holds shimCmd.

package cli

import (
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/wow-look-at-my/agentic-task-queue/internal/shim"
)

var shimSelf string

// shimCmd groups the commands that run inside a task sandbox. The daemon starts them; a person does not.
var shimCmd = &cobra.Command{
	Use:    "shim",
	Short:  "Commands that run inside a task sandbox",
	Hidden: true,
}

var shimRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Join the sandbox to the daemon over stdio and run the agent",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return shim.Run(cmd.Context(), shim.Options{
			In:    os.Stdin,
			Out:   os.Stdout,
			Log:   os.Stderr,
			Self:  shimSelf,
			Pause: 2 * time.Second,
		})
	},
}

var shimDeclareCmd = &cobra.Command{
	Use:   "declare <done|gave_up> [summary...]",
	Short: "Tell the daemon how the task ended",
	// The summary is free text, and a word in it can start with a dash.
	DisableFlagParsing: true,
	Args:               cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return shim.Declare(cmd.Context(), os.Getenv("ATQ_GATEWAY"), args[0], strings.Join(args[1:], " "))
	},
}

func init() {
	shimRunCmd.Flags().StringVar(&shimSelf, "self", "", "the path of this program inside the sandbox")
	_ = shimRunCmd.MarkFlagRequired("self")
	shimCmd.AddCommand(shimRunCmd, shimDeclareCmd)
	rootCmd.AddCommand(shimCmd)
}
