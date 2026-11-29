#!/bin/sh
# An agent that does the task: one commit, one push, one declaration.
set -e
echo "agent: iteration $ATQ_ITERATION in $(pwd)"
grep -q -i "task $ATQ_TASK_ID" "$ATQ_PROMPT_FILE"
echo "fixed" > fix.txt
git add -A
git commit --quiet -m "fix the bug"
git push --quiet
task-done "fixed the bug in fix.txt"
