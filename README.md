# relay-go

relay-go is a minimal agent kernel for running agents defined by files.

An agent is a directory that declares its model, system prompt, tools, hooks, MCP
servers, skills, and runtime components. relay-go materializes that directory
into an effective profile, drives the provider/tool loop, and records the
session as an append-only trace.

Relay is intentionally small. It does not load plugin code into the kernel and
does not try to be a general agent framework. Providers, tools, and lifecycle
hooks are external programs. The kernel is the stable loop between them.

## Status

relay-go is experimental, but usable for local agent development and kernel
experiments. The current implementation includes the CLI caller, the single
agent kernel, file-based agent profiles, an external provider gateway, external
tool runtimes, hooks, skills, MCP wiring, session traces, branch/navigation
events, and container images.

The project is still moving quickly. The design intent is more stable than the
surface syntax, so agent profile details should be checked against
[docs/design](docs/design/README.md) when building anything long-lived.

## Why Relay

Most agent tools start from a different product shape. Claude Code is first a
terminal product for humans. LangChain is a broad framework that tries to cover
many agent application patterns. Relay focuses on one narrower thing: run a
single file-defined agent loop well.

That choice keeps the kernel closer to an operating-system kernel than an
application framework. The kernel knows how to load a contract, call a model,
run tools, apply hooks, compact context, and persist the trace. It does not need
to know whether a tool is written in Go, Python, Bash, or Node, and it does not
own provider credentials or provider-native API shapes.

This makes Relay useful when you want a small, inspectable runtime where agent
capabilities are data and process contracts, not embedded framework code.

## Quick Start

Build everything and run a local smoke test:

```bash
git clone https://github.com/<owner>/relay-go.git
cd relay-go
make quickstart
```

`make quickstart` uses a temporary `RELAY_HOME` and the built-in fake provider,
installs the profiles from `./agents`, and runs the `base` agent. It does not
require an API key. You should see `You said: hello relay`.

For a real model, configure the provider gateway, then run an agent from your
`$RELAY_HOME/agents` directory. Provider setup is documented in
[provider-gateway/README.md](provider-gateway/README.md).

## Running Agents

Relay looks for agents under `$RELAY_HOME/agents` and project-local
`.relay/agents` directories. This repository ships built-in profiles in
`./agents`; install them into your own Relay home before running them:

```bash
mkdir -p "${RELAY_HOME:-$HOME/.relay}/agents"
cp -R agents/* "${RELAY_HOME:-$HOME/.relay}/agents/"
```

A typical agent contains an `agent.json`, `model.json`, ordered
`SYSTEM.d/*.md` prompt fragments, and optional components for tools, hooks, MCP
servers, and skills.

Local development profiles commonly use these agents:

| Agent | Purpose |
|---|---|
| `base` | Coding agent with pi-aligned tools: `read`, `write`, `edit`, and `bash`. |
| `pty` | PTY-oriented agent with `pty_exec`, `pty_wait`, `pty_fork`, and `pty_list`. |

The common CLI shapes are:

| Command | Use |
|---|---|
| `./relay --kernel ./relay-kernel --agent base -p "..."` | Run one prompt and print the final answer. |
| `./relay --kernel ./relay-kernel --agent base` | Start an interactive session. |
| `./relay --kernel ./relay-kernel --continue -p "..."` | Continue the most recent session. |
| `./relay --kernel ./relay-kernel --mode stream-json --agent base "..."` | Emit structured JSON events for another UI or process. |

The full CLI contract is in [CLI](docs/design/14-cli.md).

## Creating An Agent

The easiest starting point is to copy one of the built-in profiles from
`./agents` into your Relay home and edit it there. Use `base` for a simple
coding agent with file and shell tools, or `pty` when you specifically want the
PTY tool contract.

Tools, hooks, MCP servers, and skills are added by declaring components in the
profile. Relay materializes those files into an effective profile before the
session starts. The original profile remains the source contract; the effective
profile is the runnable, fingerprinted result.

For the full contract, read [Agent Profile](docs/design/02-agent-profile.md).
For the materialization rules, read
[Loading and Materialization](docs/design/03-loading-and-materialization.md).
This repository also contains a project skill,
[`create-relay-agent`](skills/create-relay-agent/SKILL.md), that teaches an
agent how to create or update Relay agent profiles.

## How It Works

The runtime has four main boundaries.

The CLI (`relay`) is a caller. It starts `relay-kernel`, sends ingress events,
and renders egress as text or JSON.

The kernel runs one agent. It loads the profile, owns the session trace, projects
context, invokes the provider, executes tools, applies hooks, and decides when
to continue or stop a turn.

The provider gateway is a separate process. It maps model aliases to real
provider channels, credentials, drivers, endpoints, retries, and normalized
streaming events. The kernel only asks for a model alias.

Tool and hook runtimes are external processes. They communicate with the kernel
through JSONL contracts and keep implementation details outside the kernel.

## Documentation

The design documents are the source of truth for behavior and contracts:

| Topic | Document |
|---|---|
| Core model | [What is Relay](docs/design/01-what-is-relay.md) |
| Agent profiles | [Agent Profile](docs/design/02-agent-profile.md) |
| Profile loading | [Loading and Materialization](docs/design/03-loading-and-materialization.md) |
| Sessions | [Session and Trace](docs/design/04-session-and-trace.md) |
| Core loop | [Execution Loop](docs/design/05-execution-loop.md) |
| Providers | [Provider](docs/design/06-provider.md) |
| Tools | [Tool](docs/design/07-tool.md) |
| Hooks | [Hook](docs/design/08-hook.md) |
| Skills | [Skill](docs/design/09-skill.md) |
| IPC | [IPC](docs/design/10-ipc.md) |
| CLI | [CLI](docs/design/14-cli.md) |

The provider gateway has its own module and documentation in
[provider-gateway/](provider-gateway/README.md).

## Development

Common checks are available through the Makefile:

```bash
make test
make vet
make build
make verify-container-build
```

The root module contains the CLI and kernel. `provider-gateway/` is a separate
Go module so it can be tested, built, containerized, and released independently.

CI runs tests, vet, builds, provider gateway validation, and container smoke
tests on pull requests and pushes to `main`. Tag pushes matching `v*` publish
container images to GHCR and build release archives for Linux, macOS, and
Windows.

## Project Boundary

Relay keeps orchestration outside the kernel. Multi-agent workflows, hosted
services, TUIs, and product-specific policies should drive the kernel as
callers, not become kernel responsibilities.

The kernel boundary is deliberately narrow: file-defined agent in, session trace
out, provider/tool loop in the middle. That constraint is what keeps the project
small enough to understand and strict enough to evolve.
