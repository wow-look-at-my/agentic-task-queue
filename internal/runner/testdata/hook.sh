#!/bin/sh
# An on-finish command that writes what it knows about the task to a file.
echo "$ATQ_TASK_ID $ATQ_STATUS $ATQ_OUTCOME $ATQ_BRANCH $ATQ_COMMITS $ATQ_SOURCE $ATQ_EXTERNAL_ID [$ATQ_REPOS]" >> "$1"
