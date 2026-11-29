# agentic-task-queue

A Go daemon that runs queued tasks through coding agents, one at a time, each in a docker container with no network.

## Build and test

- Run `go-toolchain` with no arguments in the repository root. Never run a bare `go` command.
- The tests run real programs. A test fails when its program is missing. `skills/architecture/SKILL.md` lists them.
- Run `slopfix check .` before each push. CI runs the same check.

## Rules every change keeps

- A sandbox gets `--network none`. Everything it reaches goes through `internal/gateway`.
- A credential never enters a sandbox. Only the places `skills/configuration/SKILL.md` lists read `${env:NAME}`.
- A task pushes to its own branch and sees no branch of another task.
- A failure that is not the fault of the task keeps the task queued. The loop retries on a fixed interval, with no backoff.
- A test loads `config.example.xml`. Change it together with the parser.
- One cobra command for each file in `internal/cli`. A command registers itself in `init()`.

## Where the depth is

- `skills/architecture/SKILL.md` -- packages, the path of one task, the rules and why, test layout.
- `skills/configuration/SKILL.md` -- each config element, placeholders, the agent profile, sources, on-finish commands.
- `README.md` -- what it is and the quick start, for a person.
