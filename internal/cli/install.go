// install.go holds assets.

package cli

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// assets holds the api-cli configs the daemon ships: the client of its own API, and the samples that make GitHub and Jira task lists.
//
//go:embed assets
var assets embed.FS

var (
	installDir   string
	installBin   string
	installForce bool
)

var installCmd = &cobra.Command{
	Use:   "install-cli",
	Short: "Write the api-cli configs and the atq command",
	Long: "Write the api-cli configs and the atq command.\n\n" +
		"The client of the daemon is an api-cli config. This command writes that config and a wrapper script named atq,\n" +
		"so `atq add \"Fix the bug\"` works from a shell. It also writes the sample configs that make GitHub issues and\n" +
		"Jira issues task lists. api-cli itself comes from its own package: https://github.com/wow-look-at-my/api-cli",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		home, err := os.UserHomeDir()
		if err != nil && (installDir == "" || installBin == "") {
			return fmt.Errorf("cannot find the home directory; pass --dir and --bin: %w", err)
		}
		dir, bin := installDir, installBin
		if dir == "" {
			dir = filepath.Join(home, ".config", "agentic-task-queue")
		}
		if bin == "" {
			bin = filepath.Join(home, ".local", "bin")
		}
		return installCLI(dir, bin, installForce, cmd.OutOrStdout())
	},
}

// installCLI writes the configs into dir and the atq command into bin. It replaces nothing unless force is set.
func installCLI(dir, bin string, force bool, out io.Writer) error {
	files := map[string][]byte{}
	for _, name := range []string{"atq.xml", "github-issues.xml", "jira.xml"} {
		data, err := assets.ReadFile("assets/" + name)
		if err != nil {
			return err
		}
		files[filepath.Join(dir, name)] = data
	}
	wrapper, err := assets.ReadFile("assets/atq.sh")
	if err != nil {
		return err
	}
	scriptPath := filepath.Join(bin, "atq")
	files[scriptPath] = []byte(strings.ReplaceAll(string(wrapper), "@CONFIG@", filepath.Join(dir, "atq.xml")))

	if !force {
		for path := range files {
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%s is already there; pass --force to replace it", path)
			}
		}
	}
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if path == scriptPath {
			mode = 0o755
		}
		if err := os.WriteFile(path, data, mode); err != nil {
			return err
		}
		fmt.Fprintln(out, "wrote", path)
	}
	return nil
}

func init() {
	installCmd.Flags().StringVar(&installDir, "dir", "", "the directory for the configs (default ~/.config/agentic-task-queue)")
	installCmd.Flags().StringVar(&installBin, "bin", "", "the directory for the atq command (default ~/.local/bin)")
	installCmd.Flags().BoolVar(&installForce, "force", false, "replace files that are already there")
	rootCmd.AddCommand(installCmd)
}
