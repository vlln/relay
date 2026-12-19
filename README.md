```
               _
   _ __   ___ | | __ _ _   _
  | '__| / _ \| |/ _` | | | |     The SQLite of AI Agents.
  | |   |  __/| | (_| | |_| |     1,209-line, zero-dependency, TLA+-verified Go microkernel.
  |_|    \___||_|\__,_|\__, |
                       |___/      make build   # 7.69 MiB 9-in-1 static binary
```

# relay

**relay** is an embeddable, deterministic AI agent microkernel written in pure Go with **zero third-party dependencies**. Embed the 1,209-line Layer 0 core directly into your Go service or WebAssembly runtime, layer on the reusable `ext/driver` turn engine, or ship the single **7.69 MiB** static BusyBox binary containing the core, MCP/ACP bridges, and five built-in tools.

Unlike chat-array frameworks or monolithic CLI products, relay models every session as a **Git-style multi-branch causal DAG** on disk—lossless `checkout` branching, content-addressed blobs, tear-safe power-loss recovery, and pure-function prompt projection whose invariants are verified by TLA+ model checking and live Go trace replay.

## By the numbers

Every metric below comes from the checked-in suite (`make guard vet test fuzz tlc` and [`benchmarks/evidence/REPORT.md`](benchmarks/evidence/REPORT.md), raw JSON in [`benchmarks/evidence/latest.json`](benchmarks/evidence/latest.json)) measured on `Intel(R) Xeon(R) 6985P-C` (2 vCPU, `7.76 GiB` RAM, `Linux 6.12.117+ x86_64`, `xfs`, `go1.27.5`, `node v24.24.0`):

- **Layer 0 core**: **1,209 SLOC** (`4,616 bytes` LZMA-compressed AST, `41` narrow-waist symbols), CI-ratcheted at `<= 1,230 SLOC`. Zero `os`, `syscall`, `net/http`, `os/exec`, `time`, or `crypto/rand` imports—compiles natively to `GOOS=js GOARCH=wasm`.
- **Single static binary**: **7.69 MiB** (`8,061,088 bytes`, `CGO_ENABLED=0 -trimpath -ldflags="-s -w"`, 1 file, 0 deps) bundles all **9 binaries** into one BusyBox multicall executable: `relay` core + `relay-tool-{shell,fs,pty,subagent,web}` + `relay-compact` + `relay-mcp` + `relay-acp`. Embedding Layer 0 into an existing Go host adds `< 200 KB`.
- **Cross-harness startup & footprint** (`--version` p50, `n=15`, total installed closure incl. runtime):
  - `relay` (`3.0.0-dev`): **1.947 ms** (`9.62 MiB` peak RSS), **7.69 MiB** (`1` file).
  - `fx` (`0.0.21`, Zig static): **0.344 ms** (`9.62 MiB` peak RSS), **17.55 MiB** (`1` file).
  - `dsh` (`0.3.0-rc.4`, Node): **104.523 ms** (`62.07 MiB` peak RSS), **826.56 MiB** (`43,437` files incl. Node).
  - `pi` (`0.73.1`, Node): **612.779 ms** (`148.70 MiB` peak RSS), **263.07 MiB** (`19,659` files incl. Node).
- **$N = 10^6$ session scale** (`226.72 MiB` compacted log, active tail = `50`):
  - **Cold `Open()`**: **0.176 ms** warm cache / **0.289 ms** `posix_fadvise`-evicted—flat from $N = 100$ (`0.293 ms` evicted) to $N = 10^6$ (`0.289 ms`). For comparison on the same host, `dsh` (`zstd` full read) takes `4,937.689 ms` evicted at $N = 10^6$, and `pi` times out past `60 s` (uncompacted worst-case `relay` is `2,551.933 ms` evicted / `1,593.87 MiB` HeapAlloc).
  - **Compacted `Project()`**: **0.010 ms** (`49` projected messages).
  - **Durable `Append()`** (`fdatasync`): **1.995 ms** p50 (`0` `manifest.json` rewrites on the append hot path).
  - **Zero-copy branch (`Checkout` + `Append`)**: **7.666 ms** (`N = 100`) to **9.449 ms** (`N = 10^6`), constant **335 B** disk delta (vs. `pi` standalone `createBranchedSession` at $N = 10^5$: `1,007.863 ms` / `41.98 MiB`).
- **Large payloads & crash recovery**:
  - **128 KiB `BlockToolResult` CAS offload**: **4.956 ms**, **601 B** log delta (`131,673 B` total incl. blob).
  - **Torn-tail recovery ($N = 10,000$)**: `auto_repaired_and_appended` in **43.04 ms** (`10,001 / 10,001` entries intact); `dsh` also auto-repairs (`58.74 ms`, `10,017 / 10,017`), whereas `pi` `0.73.1` leaves the torn line un-truncated and loses the fused append (`10,000 / 10,001`).
- **Formal & fuzz verification**: **1,631,872 distinct states** exhaustively checked in `kernel.tla` (`0` errors) + **4 planted invariant-violating mutants** verified rejected by TLC + **14-step live Go execution trace** replayed against `kernel.tla` + **11 native Go fuzzers** (including `MemStore` vs. disk differential equivalence and torn-tail crash fuzzing) + `-race` across every package.

## Embed in 20 lines of Go

```go
drv, _, err := driver.Open(driver.OpenOptions{
	Profile:          prof,              // SHA-256 fingerprinted semantic profile
	Store:            diskLog,           // AHS v4 multi-branch store (or nil for in-memory)
	Provider:         prov,              // Anthropic, OpenAI Chat/Responses, or custom StreamProvider
	MaxParallelTools: 8,                 // bounded concurrency per ParallelSafe wave
	ToolPolicies: map[string]driver.ToolPolicy{
		"read_file":  {ParallelSafe: true, ReplaySafe: true},  // concurrent + auto-replay after crash
		"send_email": {ParallelSafe: false, ReplaySafe: false}, // serial barrier + outcome-unknown on crash
	},
	Tool: func(ctx context.Context, call relay.Block) relay.Block {
		return executeTool(ctx, call)
	},
})
// Run turn (auto-recovers dangling tool calls by ReplaySafe, isolates panics, honors Retry-After)
res, err := drv.RunTurn(ctx, driver.TurnOptions{MaxIterations: 16})

// Lossless Git-style branching at any historical entry ID (zero file copies)
_, _, _ = drv.Engine().Checkout(&earlierEntryID)
```

## What makes relay different

- **Multi-branch causal DAG, not a mutable message array**: Every session is controlled by four verbs—`append`, `run`, `abort`, `checkout`. Checking out an interior entry and appending automatically mints a child branch without copying history; `CompactionCausalInv` guarantees compaction anchors (`firstKept` / `foldBefore`) never dangle across sibling branches.
- **Pure deterministic projection**: Because Layer 0 bans `time`, `crypto/rand`, `os`, and `net/http` at the CI guard level, `Project()` is a pure function of `(EffectiveProfile, ActivePath)`. The same causal history projects to byte-identical model requests across Linux, macOS, Windows, and browser WASM.
- **Fail-closed crash recovery & torn-tail self-healing**: Content-addressed blobs (>64 KiB) are `fsync`ed before any record references them. On `Open()`, `ext/store` detects power-loss torn trailing JSON or missing trailing newlines and `Truncate` + `fdatasync`s the branch file in place before any subsequent `O_APPEND` can corrupt the log. On restart, `ext/driver` automatically replays `ReplaySafe` tools (in bounded parallel waves) and injects `"interrupted; outcome unknown"` for non-idempotent tools so the agent decides how to proceed.
- **Bounded wave-barrier tool execution**: Contiguous `ParallelSafe` tool calls run concurrently up to `MaxParallelTools` while preserving exact call order; any non-`ParallelSafe` tool acts as a strict serial barrier. Handler panics are isolated as error `tool_result`s, and context cancellation short-circuits queued calls immediately.
- **Real TLA+ closed loop, not documentation theater**: `make tlc` runs exhaustive state-space verification (`kernel.tla`), verifies 4 deliberately broken mutants fail (`KernelMutants.tla`), and replays a real Go `pkg/relay` + `ext/store` execution trace back through TLC (`KernelTrace.tla`) to prove the implementation has not drifted from the spec.

## Quick start

```bash
# Build the unified 7.69 MiB 9-in-1 static BusyBox binary (plus bin/ symlinks)
make build build-ext

# 1. Compile a frozen, OS-agnostic v3 EffectiveProfile
./relay build --src ./my-agent --out ./my-agent.profile --context ./AGENTS.md

# 2. Run the minimal reference CLI (interactive REPL or single-shot -p)
./relay chat --profile ./my-agent.profile --session ./sess
./relay chat --profile ./my-agent.profile --session ./sess -p "Summarize README.md"

# 3. Run as a pure Layer 0 JSONL RPC microkernel (for external hosts or IDEs)
./relay rpc --profile ./my-agent.profile --session ./sess

# 4. Bridge MCP servers or ACP v1 editors using the same binary
./bin/relay-mcp --list-tools -- npx -y @modelcontextprotocol/server-filesystem .
./bin/relay-acp --relay ./relay --profile ./my-agent.profile

# 5. Offline causal trace inspection, branching/migration, and integrity checks
./relay project --profile ./my-agent.profile --session ./sess --mode request
./relay fork --from ./sess --profile ./new.profile --to ./sess-v2
./relay verify --session ./sess --profile ./my-agent.profile
```

## Layered architecture

Each layer owns its own framing and treats adjacent layers as opaque:

```
Layer 2 — External Hosts & Outer Kit (dispatched from the single 7.69 MiB BusyBox binary)
          IDE/editor bridge (`relay-acp`), MCP bridge (`relay-mcp`), compactor (`relay-compact`),
          tool applets (`relay-tool-{shell,fs,pty,subagent,web}`), or your own host app
  │
  ▼  Go narrow waist (`pkg/relay` + `ext/driver`) or JSONL RPC (`relay rpc`)
Layer 1 — Composable User-Space Runtime (`ext/{provider,store,rpc,driver,runtime,chat,compiler,...}`)
          Turn engine (`ext/driver`: ToolPolicy wave concurrency, ReplaySafe recovery, Retry-After,
          compact_retry, non-blocking Reset fence, CoalescingSink),
          AHS v4 POSIX store (`ext/store`: flock, CAS blobs, O(k) compacted tail, torn-tail repair),
          vendor HTTP/SSE adapters (`ext/provider`: Anthropic, OpenAI Chat/Responses)
  │
  ▼  4 Control Verbs (`append` / `run` / `abort` / `checkout`)
Layer 0 — Pure Effect-Yielding Microkernel (`internal/{kernel,trace,profile}` + `pkg/relay`)
          1,209 SLOC, zero OS/HTTP/time/rand, causal DAG Store seam, deterministic Project(),
          SHA-256 EffectiveProfile, awaiting_tool effect yield, WASM-compilable
```

## Explicit non-goals

To keep Layer 0 Kolmogorov-minimal and `go.mod` at **0 third-party dependencies**, relay intentionally excludes:

- **No TUI / readline framework**: `relay chat` is a minimal reference host, not a terminal UI product.
- **No built-in permission UI or policy engine**: Layer 0 has no concept of permissions; Layer 1 exposes `ApprovalFunc` hooks; approval UX belongs in Layer 2 hosts.
- **No opinionated host orchestration in Layer 0**: Key pools, provider fallback routing, memory systems, and spend limits belong in Layer 1/2 hosts.

## Specifications, benchmarks & verification

- [Empirical Benchmark Report](benchmarks/evidence/REPORT.md) · [Raw Evidence JSON](benchmarks/evidence/latest.json) · [Harness README](benchmarks/README.md)
- [Kernel Model & Invariants](docs/spec/01-kernel-model.md)
- [Wire Protocols & Data Contracts](docs/spec/02-wire-and-trace.md)
- [Binary Layout, Runtime & Verification](docs/spec/03-binary-and-ecosystem.md)
- [Acceptance Criteria](docs/spec/04-acceptance-criteria.md)
- [Formal TLA+ Spec](docs/spec/kernel.tla) · [Mutant Suite](docs/spec/KernelMutants.tla) · [Trace Validator](docs/spec/KernelTrace.tla)

Run the full verification gate:

```bash
make guard vet test fuzz tlc cross-check
```
