---
name: architecture
description: How agentic-task-queue is built - the packages, the path of one task, the rules the sandbox and the git store keep, and where each test lives. Read before changing anything under internal/.
---

# Architecture

## The parts

```text
main.go              Version, then internal/cli
internal/cli         cobra commands: serve, check-config, install-cli, and the hidden shim commands
internal/config      the XML config: strict parser, defaults, validation
internal/queue       tasks in one JSON file; the order is priority, then sequence
internal/runner      the loop: take a task, make the branch, run the sandbox, record the result, run on-finish commands
internal/sandbox     the docker driver: create with no network, copy the shim in, attach stdio, remove
internal/tunnel      HTTP/2 over stdin and stdout; each CONNECT stream is one TCP connection
internal/shim        runs in the container: listens on loopback, clones, runs the agent, saves leftover work, reports
internal/gateway     all that one task can reach: git, model proxy, egress proxy, task, outcome, report, note, stop
internal/gitstore    bare repositories, the sync from upstream, smart HTTP with the access rules of a task
internal/llmproxy    model API proxy: swaps credentials, counts the budget, writes the conversation to the transcript
internal/egress      forward proxy with a host allowlist
internal/transcript  one JSONL log for each task, with live follow
internal/source      runs a source command and makes tasks from its records
internal/api         HTTP API, the web page, the read-only git view for the user
internal/daemon      wires the parts and owns shutdown
images/agent-slh     the default agent image
```

State on disk, under the state directory:

```text
queue.json                       every task and its result
git/<repo>.git                   bare repository: upstream branches, and one atq/<id>-<slug> branch for each task that has it in its workspace
git/sub-<url>-<hash>.git         mirror of a submodule that no <repo> has as its upstream
tasks/<id>/transcript.jsonl      the transcript of the task
```

## The path of one task

1. `runner` takes the next queued task, syncs each repository of its workspace from its upstream, and makes the task branch. That branch is in each one from its base. The base of the task applies to the first repository. Each other repository starts from its own base. Then it walks the `.gitmodules` of each task branch, and of each submodule in turn. A submodule URL that is the upstream of a `<repo>` is served from that repository. Any other URL gets a mirror in the store.
2. `sandbox` creates the container with `--network none`, copies the daemon binary to `/atq-shim`, and starts it attached.
3. The shim listens on `127.0.0.1:4170` in the container. Each connection there becomes a stream of the tunnel, and the daemon serves the gateway of this task on it.
4. The shim reads the task from the gateway, clones each repository of the workspace, writes the prompt and the files of the agent. It runs the agent command in the first checkout. Each clone reads the gateway path. Then its origin becomes the upstream URL, and an `insteadOf` rule leads that URL back to the gateway. The rule is in the sandbox git config and in the config of each checkout and submodule. So a relative submodule URL resolves as it does outside. The shim sets the URL of each submodule to its gateway path, updates it. And sets its origin back, one level of submodules at a time.
5. The agent runs `task-done` or `task-giveup`. Each posts the outcome to the gateway.
6. With no outcome, the shim runs the agent again with the continue prompt, up to the iteration limit.
7. The shim commits and pushes work the agent left in each checkout, as a fast-forward only, then posts its report.
8. `runner` removes the container and its volumes, records. The head and the commit count of the task branch in each repository, and runs the on-finish commands.

Container stderr carries the raw output of the agent. It goes to the transcript as `agent` events.

## Rules the code keeps

- **A sandbox has no network.** The driver always passes `--network none`, and the parser refuses a `<docker-arg>` that names a network. The only way out is the stdio of the container, and the daemon decides what is served there.
- **A credential stays on the host.** The model proxy drops the credential headers of the sandbox and adds the headers of the provider. The agent config parser refuses `${env:...}`.
- **One branch accepts a push.** The task branch accepts it in each repository of the workspace, and nowhere else. A pre-receive hook refuses every other ref. A submodule that is not in the workspace is read only. The dumb HTTP protocol is refused.
- **A shallow clone stops at the first checkout.** `depth` applies to the clone of a workspace repository. A submodule keeps its whole history, because a shallow fetch of a submodule asks for a commit by id, and the store refuses that.
- **A task does not see other task branches.** `transfer.hideRefs` hides them, and git protocol v2 is off for a sandbox, because v2 serves a hidden commit to a client that asks by id. A task whose base is a task branch sees that one branch.
- **Upstream is read, not written.** The sync fetches branches and tags. It does not touch `atq/*` branches.
- **A sandbox depends on nothing in the tool environment of the agent.** Some agents run each tool with an empty environment. The checkout holds the git identity and the rewrite rules, the task commands carry the gateway address, and the prompt names them by full path.
- **A failure that is not the fault of the task keeps the task queued.** Docker down or upstream unreachable blocks the loop. The loop tries again on a fixed interval, with no limit and no backoff, and the status shows the reason.
- **A task that cannot run is rejected.** An unknown repository, agent or base ends the task as failed. The loop goes on.
- **A run always ends.** The wall clock, the request budget, the token budget and the iteration limit each end it. The shim saves the work first.
- **The transcript does not depend on the agent program.** The model proxy decodes OpenAI chat and Anthropic messages calls, streamed or not, into events.
- **Shutdown saves work.** On a stop signal the gateway tells the shim to stop. The shim pushes what there is. The task goes back to the queue.

The token budget counts what the provider reports. An OpenAI stream that reports no usage adds nothing to it. The request budget is exact.

## Tests

Each package has its tests beside it. These need more than the Go toolchain:

```text
internal/sandbox   docker
internal/gitstore  git
internal/runner    git; the real shim runs in the test process, with pipes for the container stdio
internal/cli       docker, git and api-cli; one task runs in a real container through the serve command
```

`TestSLHProfileRunsATask` runs the agent profile of `config.example.xml` in the image of `images/agent-slh`. It runs only when `ATQ_TEST_SLH_IMAGE` names that image, because the image holds a private package. CI does not build the image, so CI does not run this test.

`TestExampleConfig` loads `config.example.xml`. The example cannot drift from the parser.

## Build

Run `go-toolchain` with no arguments in the repository root. It formats, vets, tests with coverage, and builds `build/agentic-task-queue`. The binary is one file for Linux, macOS and Windows. The release covers `linux/amd64`. An agent image is a `linux/amd64` image, also on an ARM host.
