# agentic-task-queue

A daemon that gives queued tasks to coding agents, one task at a time. Each task runs in a docker container that has no network. It is made for cheap models that work through simple bugs while you sleep.

## How one task runs

```text
queue ──► daemon ──► container with no network: shim + agent
            │             │
            │◄────────────┘  stdin and stdout carry every connection
            ├─ git remote    only the branch of this task accepts a push
            ├─ model proxy   puts the real API key on each request
            └─ transcript    each model call, as it happens
```

1. The daemon takes the top task of the queue.
2. It makes a branch for the task and starts a container from the agent image.
3. The agent does the work, pushes the branch, and runs `task-done` or `task-giveup`.
4. The daemon removes the container and its volumes. The branch and the transcript stay.
5. The daemon takes the next task.

Nobody answers the agent. When it stops with no declaration, the daemon starts it again with a reminder. A time limit and a model budget end a task that does not finish.

## What the sandbox can reach

The container has the loopback interface and nothing else. Everything else goes through the container's stdin and stdout, and the daemon decides what it serves there:

- a git remote, where the task reads its repositories and pushes one branch.
- the model APIs you configure, where the daemon adds the credential.
- an HTTP proxy for the hosts you allow. The list is empty by default.

An API key never enters the container. A task does not see the branch of another task.

## Quick start

The daemon needs `docker` and `git`. The `atq` command needs [api-cli](https://github.com/wow-look-at-my/api-cli).

```bash
curl -fsSL https://apt.pazer.build/agentic-task-queue/install.sh | sudo sh
sudo apt-get install agentic-task-queue
```

Build the default agent image. It holds [slh](https://github.com/wow-look-at-my/simple-llm-harness), which is a private package. The build takes a buildhost read token. `env=` names the variable of your shell that holds it:

```bash
docker build --secret id=buildhost_token,env=BUILDHOST_TOKEN -t atq-agent-slh images/agent-slh
```

Write a config from the example:

```bash
mkdir -p ~/.config/agentic-task-queue
cp config.example.xml ~/.config/agentic-task-queue/config.xml
agentic-task-queue check-config
agentic-task-queue install-cli
```

The package installs a systemd user service that runs `agentic-task-queue serve` and starts it at each graphical login. The service gets its secrets from `~/.config/environment.d`, and your user must be able to run `docker`:

```bash
mkdir -p ~/.config/environment.d
echo 'DEEPSEEK_API_KEY=your-key' > ~/.config/environment.d/agentic-task-queue.conf
systemctl --user daemon-reload
systemctl --user restart agentic-task-queue
journalctl --user -u agentic-task-queue -f
```

A key that is already in a file needs no second copy. Write `${file:~/path/to/key}` in the config in place of `${env:NAME}`.

On macOS, `brew services start pazer/build/agentic-task-queue` does the same. You can also run `agentic-task-queue serve` yourself.

Give it work and watch:

```bash
atq add "Fix the typo in the usage text" --repo api-cli --body "The word 'recieve' is wrong."
atq list
atq follow 1
atq review 1
```

A task can work in several repositories: `atq add ... --repo app --with lib --with docs`. Each gets the task branch. The agent starts in `app`. The web page has a checkbox for each repository. Submodules are checked out too. A submodule that no `<repo>` names gets a mirror in the store.

For a large repository, `<repo depth="1">` makes the clone in the sandbox shallow.

`atq tui` opens the queue as a terminal browser. Its first screen is the board, which draws again every few seconds. Enter on a task opens it, and `a` lists what you can do with it.

The same queue is on a web page at `http://127.0.0.1:7070`. `atq review` prints the `git fetch` command that gets the branch of a task.

## Watch another list

A `<source>` runs a command on an interval. The command prints tasks as JSON, and each new record becomes a task. `install-cli` writes api-cli configs for GitHub issues and for Jira:

```xml
<source name="github" interval="5m" repo="api-cli">
	<argv>api-cli</argv>
	<argv>--quiet</argv>
	<argv>--config</argv>
	<argv>/home/me/.config/agentic-task-queue/github-issues.xml</argv>
	<argv>issues</argv>
	<argv>wow-look-at-my/api-cli</argv>
	<argv>--label</argv>
	<argv>agent</argv>
</source>
```

An `<on-finish>` command runs after each task. The `report` command of the same config posts the result as a comment on the issue.

## More

- [config.example.xml](config.example.xml) shows each part of the config.
- [skills/configuration/SKILL.md](skills/configuration/SKILL.md) is the config reference.
- [skills/architecture/SKILL.md](skills/architecture/SKILL.md) describes the parts and the rules they keep.

## License

MIT. See [LICENSE](LICENSE).
