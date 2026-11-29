#!/bin/sh
# An agent that leaves work uncommitted and then never returns.
echo "half done" > wip.txt
echo "agent: sleeping"
exec sleep 600
