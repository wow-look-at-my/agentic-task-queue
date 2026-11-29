#!/bin/sh
# An agent that calls the model until the budget refuses it, then waits to be stopped.
while :; do
	code=$(curl -s -o /dev/null -w "%{http_code}" -X POST "$ATQ_GATEWAY/llm/fake/v1/chat/completions" --data-binary "@$ATQ_QUESTION")
	echo "agent: model answered $code"
	[ "$code" = 200 ] || break
done
exec sleep 600
