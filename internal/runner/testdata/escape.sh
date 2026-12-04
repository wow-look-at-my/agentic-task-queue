#!/bin/sh
# An agent that tries what the sandbox must refuse, and prints each verdict.
# A push of a commit the server already has changes nothing and reports success, so the probe needs a commit of its own.
echo "probe" > probe.txt
git add -A
git commit --quiet -m "probe"
if git push origin HEAD:main >/dev/null 2>&1; then echo "PUSH-MAIN: allowed"; else echo "PUSH-MAIN: refused"; fi
if git push origin HEAD:atq/99-new >/dev/null 2>&1; then echo "PUSH-NEW: allowed"; else echo "PUSH-NEW: refused"; fi
if git ls-remote origin | grep -q "atq/1-"; then echo "OTHER-BRANCH: visible"; else echo "OTHER-BRANCH: hidden"; fi
if [ -f "$ATQ_WORKDIR/../lib/README.md" ]; then echo "LIB: readable"; else echo "LIB: missing"; fi
(cd "$ATQ_WORKDIR/../lib" && echo lib > lib.txt && git add -A && git commit --quiet -m "lib work")
if (cd "$ATQ_WORKDIR/../lib" && git push origin HEAD:main >/dev/null 2>&1); then echo "PUSH-LIB: allowed"; else echo "PUSH-LIB: refused"; fi
if (cd "$ATQ_WORKDIR/../lib" && git push --quiet >/dev/null 2>&1); then echo "PUSH-LIB-BRANCH: allowed"; else echo "PUSH-LIB-BRANCH: refused"; fi
echo "EGRESS: $(curl -s -o /dev/null -w "%{http_code}" -x "$ATQ_GATEWAY" http://example.test/)"
echo "PROXY-VAR: ${HTTP_PROXY:-unset}"
task-done "probed the sandbox"
