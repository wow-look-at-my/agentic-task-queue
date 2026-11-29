#!/bin/sh
# Stands in for the daemon binary in a sandbox of the slh test.
GO_TEST_UNIT=github.com/wow-look-at-my/agentic-task-queue/internal/cli exec /atq-test "$@"
