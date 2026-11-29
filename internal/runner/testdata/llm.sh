#!/bin/sh
# An agent that asks the model one question through the gateway.
set -e
curl -sS -X POST "$ATQ_GATEWAY/llm/fake/v1/chat/completions" \
	-H "Authorization: Bearer placeholder" \
	--data-binary "@$ATQ_QUESTION"
echo
task-done "asked the model"
