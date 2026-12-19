<p align="center">
  <img src="docs/assets/relay-logo.svg" alt="relay" width="520" />
</p>

**relay** is an embeddable, deterministic AI agent microkernel in pure Go with **zero third-party dependencies**. It models every session as a **Git-style multi-branch causal DAG** on disk—lossless `checkout` branching, content-addressed blobs, tear-safe recovery, and pure-function prompt projection backed by TLA+ model checking.

Ship it as a **1,209-line** Go/WASM library (`< 200 KB` added to a host) or a single **7.69 MiB** multi-command static binary (`relay` core + `relay-tool-{shell,fs,pty,subagent,web}` + `relay-compact` + `relay-mcp` + `relay-acp`).

## Benchmarks

<p align="center">
  <img src="docs/assets/bench-startup-footprint.svg" alt="CLI startup and total installed footprint" width="100%" />
</p>
<p align="center"><em>CLI <code>--version</code> p50 (<code>n=15</code>) and total installed closure including runtime. Lower is better.</em></p>

<p align="center">
  <img src="docs/assets/bench-scaling.svg" alt="Session open scaling from 10^2 to 10^6 events" width="100%" />
</p>
<p align="center"><em>Cold open latency after <code>posix_fadvise</code> page-cache eviction (log-log). <code>relay (tail=50)</code> stops at the latest compaction checkpoint; <code>relay (full)</code> replays the entire history with no checkpoint. <code>fx</code> measures CLI <code>fx sessions</code>.</em></p>

| Metric | `relay` `3.0.0-dev` | `fx` `0.0.21` | `dsh` `0.3.0-rc.4` | `pi` `0.73.1` |
| --- | ---: | ---: | ---: | ---: |
| Packaging & deps | Static ELF, `0` deps | Static ELF, `0` deps | Node + `737` pkgs | Node + `196` pkgs |
| Total size (w/ runtime) | **7.69 MiB** (`1` file) | 17.55 MiB (`1` file) | 826.56 MiB (`43,437` files) | 263.07 MiB (`19,659` files) |
| CLI `--version` p50 | 1.947 ms (`9.62 MiB`) | **0.344 ms** (`9.62 MiB`) | 104.523 ms (`62.07 MiB`) | 612.779 ms (`148.70 MiB`) |
| `N = 10⁶` cold disk read | **0.289 ms** (summary snapshot) | 0.525 ms (`fx sessions`) | 4,937.689 ms (`zstd` full) | timeout (`> 60 s`) |
| `N = 10⁶` branch / fork | **9.449 ms** / `335 B` | — | — | `N=10⁵`: 1,007.863 ms / `41.98 MiB` |
| `10k` crash-cut line repair | **auto-repaired** (`43.04 ms`) | — | auto-repaired (`58.74 ms`) | lost append (`43.80 ms`) |

*Measured on `Intel(R) Xeon(R) 6985P-C` (2 vCPU, `7.76 GiB` RAM, `Linux 6.12.117+ x86_64`, `xfs`, `go1.27.5`, `node v24.24.0`). `relay` and `dsh` issue `fdatasync` per append (`relay` `N=10⁶`: `1.995 ms` p50); `pi` uses buffered writes without `fsync`. Additional `relay` metrics at `N=10⁶`: `Project()` `0.010 ms`, 128 KiB large-output storage `4.956 ms` (`601 B` log delta). Full methodology and ablations: [`benchmarks/evidence/REPORT.md`](benchmarks/evidence/REPORT.md) · [`latest.json`](benchmarks/evidence/latest.json).*

## Four control verbs

<p align="center">
  <img src="docs/assets/primitives-dag.svg" alt="relay 4 core control verbs DAG" width="100%" />
</p>
<p align="center"><em>Every session mutation reduces to four verbs over an append-only causal DAG. Checking out an interior entry and appending forks a new branch without copying history.</em></p>

## Why relay

| Property | Design | Enables |
| --- | --- | --- |
| **Causal DAG** | 4 control verbs (`append`, `run`, `abort`, `checkout`) over an append-only branch DAG; zero-copy forks from any interior entry. | Parallel search, rewind/retry, MCTS & RL branch sampling, full audit trails. |
| **Determinism** | Pure L0 bans `os`, `syscall`, `net/http`, `os/exec`, `time`, and `crypto/rand`; same compiled profile + branch history yields byte-identical requests. | Reproducible evals, offline `relay project --mode dataset` exports, white-box RL replay. |
| **Declarative profiles** | Plain files (`manifest.json`, `system.md`, `AGENTS.md`, `skills/*/SKILL.md`) compiled to a fingerprinted profile (`EffectiveProfile`, not a workflow DSL). | One binary running diverse harnesses ([`coding`, `freehand`, `pty`, `readonly`](examples/profiles/README.md)) for side-by-side evals & RL rollouts. |
| **Composable & trimmable** | Strict L0 → L1 → L2 layering: embed L0 (`1,209` lines, `< 200 KB`), or drop bundled tools with `-tags no_ext` (`6.61 MiB` core vs `7.19 MiB` full binary on `go1.26.1`). | Lightweight host embedding and low-overhead distributed rollout workers. |
| **Compaction** | Appending a summary snapshot marks a cut point; `Open()` reads backwards and stops at that snapshot without rewriting old history. | Sub-millisecond startup on million-event, long-running agents. |
| **Crash safety** | Outputs `> 64 KiB` are stored separately and `fsync`ed before reference; half-written trailing lines are repaired on open; idempotent tools (`ReplaySafe`) replay safely. | Safe unattended batch runs and reliable recovery after `SIGKILL`/power loss. |
| **Batched parallel tools** | Contiguous read-only (`ParallelSafe`) calls run concurrently up to `MaxParallelTools`; mutating calls act as serial barriers with panic isolation. | Faster I/O-bound tool turns without racing mutating actions. |
| **Verification** | `kernel.tla` (`1,631,872` distinct states), `driver_policy.tla` (`222` states), 4+1 rejected mutants, `MemStore`↔disk diff test, **11 Go fuzzers**, `-race`. | High-confidence invariants across kernel state, wave barriers, and storage parity. |

## Architecture

<p align="center">
  <img src="docs/assets/architecture.svg" alt="relay L2 L1 L0 architecture" width="100%" />
</p>
<p align="center"><em>Strict inward dependency flow: Layer 0 stays zero-dep and WASM-pure; Layer 1 owns disk, HTTP, and turn execution; Layer 2 dispatches all commands from one binary.</em></p>

## Embed in Go

```go
drv, _, err := driver.Open(driver.OpenOptions{
	Profile:          prof,
	Store:            diskLog, // AHS v4 multi-branch store (nil for in-memory)
	Provider:         prov,    // Anthropic, OpenAI Chat/Responses, or custom StreamProvider
	MaxParallelTools: 8,
	ToolPolicies: map[string]driver.ToolPolicy{
		"read_file":  {ParallelSafe: true, ReplaySafe: true},
		"send_email": {ParallelSafe: false, ReplaySafe: false},
	},
	Tool: func(ctx context.Context, call relay.Block) relay.Block {
		return executeTool(ctx, call)
	},
})
res, err := drv.RunTurn(ctx, driver.TurnOptions{MaxIterations: 16})
_, _, _ = drv.Engine().Checkout(&earlierEntryID)
```

## Quick start

```bash
make build build-ext

./relay build --src examples/profiles/coding --out ./my-agent.profile --context ./AGENTS.md # or freehand, pty, readonly
./relay chat --profile ./my-agent.profile --session ./sess -p "Summarize README.md"
./relay rpc --profile ./my-agent.profile --session ./sess
./bin/relay-mcp --list-tools -- npx -y @modelcontextprotocol/server-filesystem .
./bin/relay-acp --relay ./relay --profile ./my-agent.profile
./relay verify --session ./sess --profile ./my-agent.profile
```

## Non-goals

- No TUI / readline framework (`relay chat` is a minimal reference host).
- No built-in permission UI or policy engine (Layer 1 exposes `ApprovalFunc`; UX belongs in Layer 2).
- No host orchestration in Layer 0 (key pools, fallback routing, memory, and budgets belong in Layer 1/2).

## Specs & verification

- Specs: [Kernel Model](docs/spec/01-kernel-model.md) · [Wire & Trace](docs/spec/02-wire-and-trace.md) · [Binary Layout](docs/spec/03-binary-and-ecosystem.md) · [Acceptance](docs/spec/04-acceptance-criteria.md)
- Formal: [`kernel.tla`](docs/spec/kernel.tla) · [`KernelMutants.tla`](docs/spec/KernelMutants.tla) · [`KernelTrace.tla`](docs/spec/KernelTrace.tla) · [`driver_policy.tla`](docs/spec/driver_policy.tla) · [`store_diff_test.go`](tests/verification/store_diff_test.go)
- Gate: `make guard vet test fuzz tlc cross-check`
