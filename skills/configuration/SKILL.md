---
name: configuration
description: The config file of agentic-task-queue - each element, its defaults, the placeholders, the agent profile, sources and on-finish commands. Read before changing internal/config or writing a config.
---

# Configuration

The daemon reads one XML file. `agentic-task-queue check-config` reads it and reports the first problem. The parser is strict: an element or an attribute it does not know is an error. `internal/config` holds the parser, and `config.example.xml` is a config that a test loads on each build.

## Every element

The values in this block are the defaults, where an element has one.

```xml
<atq>
	<!-- Queue file, git stores and transcripts. Default: $XDG_STATE_HOME/agentic-task-queue, else ~/.local/state/agentic-task-queue. -->
	<state dir="/var/lib/atq"/>

	<!-- The web page, the API and the read-only git view. A listener that is not loopback needs a token. -->
	<api listen="127.0.0.1:7070" token="${env:ATQ_TOKEN}"/>

	<!-- docker: the program to run. shim-binary: the file copied into each container; default is the daemon's own binary. -->
	<sandbox docker="docker" shim-binary="">
		<docker-arg>--memory=4g</docker-arg>
	</sandbox>

	<!-- wall: time for one run. iterations: starts of the agent in one run. llm-requests and tokens: 0 means no limit. -->
	<limits wall="1h" iterations="5" llm-requests="400" tokens="0"/>

	<!-- The sandbox calls ${ATQ_GATEWAY}/llm/NAME/... and the daemon sends it to upstream with these headers. -->
	<provider name="deepseek" upstream="https://api.deepseek.com">
		<header name="Authorization">Bearer ${env:DEEPSEEK_API_KEY}</header>
	</provider>

	<!-- upstream is fetched before each run and never pushed to. No upstream: the repository lives only in the store. -->
	<!-- base: the branch a task starts from. Default: the HEAD of upstream. -->
	<!-- depth: a shallow clone in the sandbox, with this many commits. Default 0: the whole history. Submodules keep their whole history. -->
	<!-- A name that starts with sub- is kept for the mirrors of submodules. -->
	<repo name="app" upstream="https://github.com/me/app.git" base="main" depth="1"/>

	<!-- One agent is the default. With several agents, exactly one says default="true". -->
	<agent name="slh" image="atq-agent-slh:latest" default="true" platform="" workdir="/work">
		<env name="NAME">value</env>
		<file path="${ATQ_HOME}/agent.conf">content</file>
		<run>agent --prompt "$(cat "$ATQ_PROMPT_FILE")"</run>
		<continue>agent --resume --prompt "$(cat "$ATQ_PROMPT_FILE")"</continue>
	</agent>

	<!-- Hosts the sandbox reaches through the daemon. Ports 80 and 443. A host is exact, or *.suffix. Default: none. -->
	<egress>
		<allow host="proxy.golang.org"/>
	</egress>

	<!-- A command that prints tasks. interval is at least 10s. repo, agent and priority are defaults for its records. -->
	<source name="tracker" interval="5m" repo="app" agent="slh" priority="0">
		<argv>program</argv>
		<argv>argument</argv>
		<on-finish><argv>program</argv></on-finish>
	</source>

	<!-- Runs after each task ends, whatever its source. -->
	<on-finish><argv>notify-send</argv><argv>task ended</argv></on-finish>
</atq>
```

## Placeholders

`${env:NAME}` reads the environment of the daemon. A variable that is not set is an error.

`${file:PATH}` reads a file on the host, without the white space around its content. The path is absolute, or starts with `~/`. A file that is missing or empty is an error. A service then needs no second copy of a key in `~/.config/environment.d`.

The parser fills both only in these places:

```text
<state dir>   <api token>   <sandbox shim-binary>   <provider><header>
```

Everything in `<agent>` goes into the sandbox, so `${env:...}` and `${file:...}` there are errors, and a host secret cannot leak that way.

A `<docker-arg>` that is `--network` or `--net` is an error. The sandbox always has no network.

```text
${ATQ_GATEWAY}      base URL of the daemon, as the sandbox sees it
${ATQ_HOME}         a directory for the files of the shim: prompt.md, continue.md, gitconfig, bin/
${ATQ_TASK_ID}      the task number
${ATQ_REPO}         the first repository of the workspace; the agent starts in its checkout
${ATQ_BRANCH}       the branch that accepts a push, in each repository of the workspace
${ATQ_BASE}         the branch the task started from
${ATQ_WORKDIR}      the directory that holds the checkouts
${ATQ_PROMPT_FILE}  the prompt for this start of the agent
${ATQ_ITERATION}    which start of the agent this is
${HOME}             the home directory of the user in the image
```

The same names, without `${}`, are environment variables of the agent process.

## The agent profile

`<run>` and `<continue>` are shell text for `/bin/sh -c`, started in the checkout of the task. The shim runs `<run>` first. When the agent exits with no declaration, the shim runs `<continue>` with a reminder prompt, or `<run>` again when there is no `<continue>`. The loop ends at `task-done`, `task-giveup`, or the iteration limit.

Point the agent at the model through the gateway, and give it any text as its API key. The daemon drops the credential headers of the sandbox and adds the ones of the `<provider>`.

Some agents run each tool with an empty environment. The git identity and the task commands still work there, because the checkout and the prompt carry them. The proxy variables of `<egress>` do not reach such a tool.

A `<file>` path is absolute, or starts with `${ATQ_HOME}/` or `${HOME}/`. The content loses its common indentation, so the first byte of a CDATA block can be `<?xml`.

## Sources

The command of a `<source>` prints a JSON array. Each record has these fields:

```json
[{"id": "ABC-12", "title": "Fix the crash", "body": "Steps...", "url": "https://tracker/ABC-12", "repo": "app", "agent": "slh", "priority": 2}]
```

`id` and `title` are required. One task is made for each `id` of a source, and a record seen before changes nothing. A failed command is shown in the status of the source, and the next interval tries again.

`install-cli` writes `github-issues.xml` and `jira.xml`. Each is an api-cli config with an `issues` command for a `<source>` and a `report` command for an `<on-finish>`.

## On-finish commands

A command gets the result in its environment:

```text
ATQ_TASK_ID  ATQ_TITLE  ATQ_STATUS  ATQ_OUTCOME  ATQ_SUMMARY  ATQ_DETAIL
ATQ_REPO  ATQ_REPOS  ATQ_BRANCH  ATQ_HEAD  ATQ_COMMITS
ATQ_SOURCE  ATQ_EXTERNAL_ID  ATQ_URL
ATQ_STORE  ATQ_TRANSCRIPT
```

`ATQ_REPOS` names every repository of the workspace, separated by spaces, `ATQ_REPO` first. `ATQ_HEAD` and `ATQ_STORE` are about `ATQ_REPO`. `ATQ_COMMITS` counts the commits of all the repositories.

A task from a source runs the commands of that source, then the commands at the root. A command that fails is written to the daemon log and does not change the task.
