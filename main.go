package main

import (
	"fmt"
	"os"

	"github.com/wow-look-at-my/agentic-task-queue/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "agentic-task-queue:", err)
		os.Exit(1)
	}
}
