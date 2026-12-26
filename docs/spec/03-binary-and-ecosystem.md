# Relay v3 Binary Layout, Composable Runtime & Verification Strategy

**Status**: Specification (v3)  
**Scope**: Single-binary layered package DAG, `ext/` libraries and outer-kit binaries, Layer 2 boundaries, and automated verification gates.

## 1. Layered Package DAG

`relay` ships as a **single static, zero-dependency multicall binary** (`./relay`, embedding all built-in extensions by default; build with `-tags no_ext` for a core-only binary) plus 9 optional outer-kit applets (`make build-ext` → `./bin/relay-*`). Internally, packages enforce a strict one-way layered DAG with zero global mutable state:

```
cmd/relay (CLI dispatcher: chat | resume | acp | serve | rpc | build | fork | project | verify | help | version)
  ├── Layer 0 Core (PURE — zero os/exec, zero net/http, zero callbacks, Pareto-ratcheted)
  │     ├── pkg/relay           # Embeddable Go narrow waist (Engine, Open, Fork, StreamProvider, ProviderError, ErrBusy, ErrProfileMismatch)
  │     └── internal/kernel     # Effect-yielding state machine: Mailbox, 4 verbs, awaiting_tool yield, StreamProvider seam
  │           ├── internal/trace     # Pure AHS v4 types, MemStore, Project() (zero os/disk)
  │           └── internal/profile   # Read-only v3 EffectiveProfile loader + SHA-256 fingerprint verifier
  └── Layer 1 Reusable User-Space Libraries (`ext/`)
        ├── ext/store           # On-disk AHS v4 store (manifest.json, branches.jsonl, HEAD, records/, CAS blobs/, .lock, Fork)
        ├── ext/rpc             # Layer 1 JSONL RPC transport wrapping Layer 0 kernel + ext/store
        ├── ext/provider        # Direct HTTP/SSE adapters (anthropic, openai_chat, openai_responses) + Retry-After + WithTransport
        ├── ext/driver          # Embedded Go turn loop: retries/Retry-After, CompactFunc, Reset fence, AbortPendingTools
        ├── ext/runtime         # Tool registry: resident-jsonl + soft cancel, JSON mcpServers loader, ApprovalFunc, <runtime> envelope
        ├── ext/session         # Shared session control plane (modes, metadata, tree/compact helpers)
        ├── ext/toolhost        # Canonical resident-jsonl server loop (Serve, PrintTools, FormatControlEventAttrs, ApplyEdits)
        ├── ext/toolschema      # Unified tool JSON schemas (FS, Shell, PTY, Subagent, Web, Pi)
        ├── ext/compiler        # Build-time only: extends, SYSTEM.d, skills -> frozen v3 EffectiveProfile
        ├── ext/rpcclient       # Full-duplex JSONL RPC client for `relay rpc` / `relay serve`
        ├── ext/chat            # Minimal reference CLI (`relay chat`)
        ├── ext/daemon          # Optional multi-session Unix-socket daemon (`relay serve`)
        ├── ext/hooks           # Optional Layer 2 shell hooks (`pre_tool_use`, `post_tool_use`, `turn_end`)
        └── ext/procutil        # Cross-platform process-group & stdin-EOF lifecycle helpers
```

### Hard Boundary Rules
1. **Layer 0 & Driver Purity (WASM-Ready)**: `internal/{kernel,trace,profile}`, `pkg/relay`, and `ext/driver` contain **zero** `os`, `syscall`, `os/exec`, and `net/http` imports and compile natively to `GOOS=js GOARCH=wasm`. `internal/kernel` also imports zero `time` and depends only on `trace.Store` and `StreamProvider`. Layer 0 stays within the `Makefile` Pareto ratchets (`L0_MAX_SLOC ?= 1350`, `L0_MAX_API_CROSS ?= 122`).
2. **Compiler Isolation**: `internal/kernel` and `internal/profile` MUST NOT import `ext/compiler`.
3. **Three Integration Surfaces**:
   - **`pkg/relay` + `ext/driver` + `ext/provider`** (or custom `relay.StreamProvider`): In-process Go embedding for host applications (e.g., Joshbot or custom orchestrators).
   - **`relay rpc`**: Layer 0 Core + default `ext/provider` over JSONL stdin/stdout for language-agnostic Layer 2 hosts.
   - **`relay chat`**: Minimal reference host and smoke CLI composing Layer 0 + Layer 1.
4. **Provider Restraint**: `ext/provider` performs direct vendor HTTP/SSE translation only — no key pools, no hidden retries, fail-closed on malformed `tool_call` JSON (custom transport/auth hooks inject cleanly via `WithTransport` / `WithHTTPClient` or custom `relay.StreamProvider`).
5. **Zero-Dependency Rule**: `go.mod` MUST keep **zero** third-party `require` directives.

## 2. Outer Kit Binaries (`ext/relay-*`, built via `make build-ext`)

All companion binaries under `ext/relay-*` interact solely via public contracts (`resident-jsonl`, `relay rpc`, or `pkg/relay`) and never import `internal/kernel`:

| Binary (`bin/`) | Contract Surface | Purpose |
| :--- | :--- | :--- |
| `relay-tool-shell` | `resident-jsonl` | Shell execution tool with live `progress` streaming, soft cancel, and `stdin` EOF cleanup. |
| `relay-tool-fs` | `resident-jsonl` | Workspace filesystem tools (read, write, edit, glob, grep, list). |
| `relay-tool-pty` | `resident-jsonl` | Stateful pseudo-terminal tool with ring-buffered output and LSP-style soft cancel preserving PTY state. |
| `relay-tool-subagent` | `resident-jsonl` ↔ `relay rpc` | Isolated child-agent delegation tool. |
| `relay-tool-web` | `resident-jsonl` | Web fetch/search tool process. |
| `relay-tool-pi` | `resident-jsonl` | 4-tool `pi` parity preset (`read`, `bash`, `edit`, `write`) with streaming `bash`, binary image support, and SHA-256 stale-file guard. |
| `relay-compact` | RPC JSONL / trace | External compaction operator watching usage and appending `compaction` entries. |
| `relay-mcp` | MCP stdio / Streamable HTTP ↔ `resident-jsonl` | Bridge exposing stdio and Streamable HTTP MCP servers (configured via `.mcp.json`, `config.json`, or ACP `mcpServers`) as stateful `resident-jsonl` tools (with `notifications/cancelled` soft cancel and `--list-tools`). |
| `relay-acp` | ACP v1 JSON-RPC 2.0 ↔ `relay rpc` / `relay serve` | Editor adapter (Zed, JetBrains, toad) with streaming updates, `session/load` CAS blob hydration, interactive `session/request_permission`, and two-tier idle hibernation (`--idle-ttl`). |

## 3. Automated Verification & Quality Gates

Relay forbids internal mock unit tests (`cmd/`, `ext/`, `internal/`, `pkg/` contain **0** `*_test.go` files). All verification lives under `tests/{unit,integration,conformance,verification,bench}` and runs under `Makefile` gates:

- **Global Guards (`make guard vet`)**: Enforces zero `require`, test directory layout, zero `os/exec` and zero `net/http` in Layer 0, single-source protocol invariants (`<runtime event=...>`, `ext/toolhost.Serve`, `trace.Project`), unidirectional `layer-deps` enforcement, CLI/doc parity, SVG XML/freshness checks, and Layer 0 Pareto ratchets (`L0_MAX_SLOC`, `L0_MAX_API_CROSS`).
- **Race Test Suite (`make test`)**: Runs `go test -count=1 -race ./tests/...` (unit, integration, black-box conformance, verification/soak/chaos) plus `tests/integration/external_pkg` verifying external Go module embedding.
- **Go Native Fuzzing (`make fuzz`)**: Runs all 11 fuzz targets covering trace tear-safety, RPC framing, manifest strict loading, SSE/Retry-After parsing, backoff arithmetic, event coalescing, and arbitrary session fork recovery:
  - `FuzzTraceOpenAndProject`, `FuzzMemStoreEquivalence` (`tests/unit/trace`)
  - `FuzzTraceOpenTearSafe`, `FuzzRPCFrameHandling` (`tests/verification`)
  - `FuzzProviderSSEAndToolJSON`, `FuzzManifestLoadStrict` (`tests/unit/kernel`)
  - `FuzzProviderAllProtocolsSSE`, `FuzzProviderRetryAfterHeader` (`tests/unit/provider`)
  - `FuzzDriverRetryDelay`, `FuzzDriverEventQueueCoalescing` (`tests/unit/driver`)
  - `FuzzRelayForkOnArbitrarySessionJSONL` (`tests/unit/pkg_relay`)
- **Cross-Platform Compilation (`make cross-check`)**: Verifies `CGO_ENABLED=0` builds for all 10 binaries across `linux/amd64`, `darwin/arm64`, and `windows/amd64` (30 binaries total) plus `js/wasm` and `wasip1/wasm` L0/driver builds.
- **Formal Model Checking (`make tlc`)**: Checks `docs/spec/kernel.tla` + `docs/spec/kernel.cfg` with TLC (0 invariant violations).
- **Multi-Scale Pareto Benchmarks (`make pareto` / `make bench`)**: Measures `L` (`tools/pareto-l`), `T` (`ns/op`), and `S` (`B/op`, disk I/O) at $N = 10^2, 10^4, 10^6$ under immutable test lock (`make test-lock`).
- **Downstream Host Gate (`make downstream-check`)**: Runs downstream host adapter & real-binary black-box `-race` regression tests against the live local `relay` tree.
