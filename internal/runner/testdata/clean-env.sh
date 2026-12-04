#!/bin/sh
# An agent that gives its tools an empty environment. The work then has only the prompt and the checkout to go on.
set -e
finish=$(grep -o '[^ ]*/bin/task-done' "$ATQ_PROMPT_FILE" | head -n 1)
# GO_TEST_UNIT is for the test binary that stands in for the declare command. It is no part of a real sandbox.
exec env -i ${GO_TEST_UNIT:+GO_TEST_UNIT="$GO_TEST_UNIT"} /bin/sh -c '
	set -e
	echo "fixed" > fix.txt
	git add -A
	git commit --quiet -m "fix the bug"
	echo "PUSH-URL: $(git remote get-url --push origin)"
	git push --quiet
	"$0" "fixed with an empty environment"
' "$finish"
