#!/bin/sh
# Sends the declaration of the agent to the task queue. It takes nothing from the environment, because an agent can clear it.
ATQ_GATEWAY='@GATEWAY@' exec '@SELF@' shim declare '@STATUS@' "$@"
