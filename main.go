// main.go holds Version.

package main

import (
	"fmt"
	"os"

	"github.com/wow-look-at-my/agentic-task-queue/internal/cli"
)

// Version is filled by a release build.
var Version = "dev"

func main() {
	if err := cli.Execute(Version); err != nil {
		fmt.Fprintln(os.Stderr, "agentic-task-queue:", err)
		os.Exit(1)
	}
}
