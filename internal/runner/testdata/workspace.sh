#!/bin/sh
# An agent that works in repositories. It pushes app, and leaves its work in lib uncommitted for the shim to save.
set -e
echo "SHALLOW: $(git rev-parse --is-shallow-repository)"
echo "VENDOR: $(cat vendor/lib/README.md)"
echo "TOOL: $(cat tools/tool/README.md)"
echo "DEEP: $(cat tools/tool/deep/README.md)"
echo "ORIGIN-IS-UPSTREAM: $(git config remote.origin.url | grep -c -v 127.0.0.1)"
echo "ORIGIN-LEADS-TO-GATEWAY: $(git remote get-url origin | grep -c 127.0.0.1)"
echo "SUBMODULE-LEADS-TO-GATEWAY: $(env -i PATH="$PATH" git -C tools/tool/deep remote get-url origin | grep -c 127.0.0.1)"
echo "app work" > app.txt
git add app.txt
git commit --quiet -m "app work"
git push --quiet
echo "lib work" > "$ATQ_WORKDIR/../lib/lib.txt"
echo "LIB-BRANCH: $(git -C "$ATQ_WORKDIR/../lib" rev-parse --abbrev-ref HEAD)"
task-done "changed app and lib"
