<p align="center">
  <img src="docs/assets/relay-logo.svg" alt="relay" width="520" />
</p>

**relay** is an embeddable, deterministic AI agent microkernel in pure Go with **zero third-party dependencies**. It models every session as a **Git-style multi-branch causal DAG** on disk—lossless `checkout` branching, content-addressed blobs, tear-safe recovery, and pure-function prompt projection backed by TLA+ model checking.

Ship it as a **1,209-line** Go/WASM library (`< 200 KB` added to a host) or a single **7.69 MiB** static BusyBox executable (`relay` core + `relay-tool-{shell,fs,pty,subagent,web}` + `relay-compact` + `relay-mcp` + `relay-acp`).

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
| `N = 10⁶` cold open (evicted) | **0.289 ms** (checkpoint) | 0.525 ms (`fx sessions`) | 4,937.689 ms (`zstd` full) | timeout (`> 60 s`) |
| `N = 10⁶` branch / fork | **9.449 ms** / `335 B` | — | — | `N=10⁵`: 1,007.863 ms / `41.98 MiB` |
| `10k` torn-tail recovery | **auto-repaired** (`43.04 ms`) | — | auto-repaired (`58.74 ms`) | lost append (`43.80 ms`) |

*Measured on `Intel(R) Xeon(R) 6985P-C` (2 vCPU, `7.76 GiB` RAM, `Linux 6.12.117+ x86_64`, `xfs`, `go1.27.5`, `node v24.24.0`). `relay` and `dsh` issue `fdatasync` per append (`relay` `N=10⁶`: `1.995 ms` p50); `pi` uses buffered writes without `fsync`. Additional `relay` metrics at `N=10⁶`: `Project()` `0.010 ms`, 128 KiB CAS offload `4.956 ms` (`601 B` log delta). Full methodology and ablations: [`benchmarks/evidence/REPORT.md`](benchmarks/evidence/REPORT.md) · [`latest.json`](benchmarks/evidence/latest.json).*

## Four control verbs

<p align="center">
  <img src="docs/assets/primitives-dag.svg" alt="relay 4 core control verbs DAG" width="100%" />
</p>
<p align="center"><em>Every session mutation reduces to four verbs over an append-only causal DAG. Checking out an interior entry and appending forks a new branch without copying history.</em></p>

## Why relay

| Property | Design |
| --- | --- |
| **Causal DAG** | 4 control verbs (`append`, `run`, `abort`, `checkout`). Checking out any interior entry and appending mints a child branch with zero file copies. |
| **Compaction** | Appending a compaction record anchors a summary + `FirstKeptID`. `Project()` drops older tokens for the model; `Open()` scans backwards from EOF and stops at the anchor (`O(tail)`). Old JSONL lines are never rewritten. |
| **Determinism** | Layer 0 bans `os`, `syscall`, `net/http`, `os/exec`, `time`, and `crypto/rand`. Same `(EffectiveProfile, ActivePath)` produces byte-identical model requests on Linux, macOS, Windows, and WASM. |
| **Crash safety** | Blobs `> 64 KiB` are `fsync`ed before reference. `Open()` truncates and `fdatasync`s torn trailing JSON before any `O_APPEND`. `ext/driver` replays `ReplaySafe` tools and marks non-idempotent ones `"interrupted; outcome unknown"`. |
| **Composable & trimmable** | Strict L0 → L1 → L2 layering: embed the pure `1,209`-line kernel in Go/WASM (`< 200 KB`), or pick only the tool subsets you need without dragging in TUI or host bloat. |
| **Single static binary** | Zero third-party deps, 9-in-1 static BusyBox (`7.69 MiB`) across Linux, macOS, Windows, and WASM—or pass `-tags no_ext` for a core-only binary (zero Node/Python runtime closure). |
| **Declarative profiles** | Define identity, semantic model options, tool boundaries, `AGENTS.md`, and `skills/*/SKILL.md` as plain files compiled to a fingerprinted `EffectiveProfile` (not a workflow DSL). One binary runs any preset: [`coding`, `freehand`, `pty`, `readonly`](examples/profiles/README.md). |
| **Wave concurrency** | Contiguous `ParallelSafe` tool calls run concurrently up to `MaxParallelTools` in call order; non-`ParallelSafe` tools act as serial barriers with panic isolation. |
| **Verification** | Layer 0 `kernel.tla` (`1,631,872` distinct states, `0` errors), 4 rejected mutants, live Go trace replay, Layer 1 `driver_policy.tla` + `MemStore`↔disk differential test, **11 native Go fuzzers**, and `-race`. |

## Architecture

<p align="center">
  <img src="docs/assets/architecture.svg" alt="relay L2 L1 L0 architecture" width="100%" />
</p>
<p align="center"><em>Strict inward dependency flow: Layer 0 stays zero-dep and WASM-pure; Layer 1 owns disk, HTTP, and turn execution; Layer 2 dispatches from the single BusyBox binary.</em></p>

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
