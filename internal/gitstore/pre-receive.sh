#!/bin/sh
# Accepts an update of the ref in ATQ_PUSH_REF, and refuses every other change.
status=0
while read -r old new ref; do
	if [ -z "$ATQ_PUSH_REF" ] || [ "$ref" != "$ATQ_PUSH_REF" ]; then
		echo "atq: push to $ref is refused; this task can push only to ${ATQ_PUSH_REF:-no ref}" >&2
		status=1
		continue
	fi
	case "$new" in
		*[!0]*) ;;
		*)
			echo "atq: deleting $ref is refused" >&2
			status=1
			;;
	esac
done
exit $status
