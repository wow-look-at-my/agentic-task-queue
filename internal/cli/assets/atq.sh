#!/bin/sh
# The command line client of agentic-task-queue. It is api-cli with the config that install-cli wrote.
exec api-cli --config '@CONFIG@' "$@"
