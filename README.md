# relay (v3)

**relay** is a Kolmogorov-minimal, pure effect-yielding Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime and reusable Go libraries (**Layer 1**), plus decoupled outer-kit tool/protocol binaries (**Layer 2**), shipped with **zero third-party Go dependencies**.

## Layered Architecture

Each layer owns its own protocol framing and treats adjacent layers as opaque:

```
Layer 2 — External Application Harnesses & Outer Kit (`ext/relay-*` or custom hosts)
          IDE/editor bridges (`relay-acp`), MCP bridge (`relay-mcp`), compaction operator (`relay-compact`),
          external tool binaries (`relay-tool-{shell,fs,pty,subagent,web}`), or custom host apps
  │
  ▼  Go narrow waist (`pkg/relay` + `ext/driver`) or JSONL RPC (`relay rpc`)
Layer 1 — Composable User-Space Runtime & CLI (`ext/{provider,store,rpc,driver,runtime,chat,compiler,rpcclient,toolhost,toolschema}`)
          Turn loop (`ext/driver`: retry/Retry-After, compact_retry, reset fence, AbortPendingTools),
          tool dispatch (`ext/runtime`: `resident-jsonl` + LSP-style soft cancel, `ApprovalFunc`, `<runtime>` envelope),
          build-time profile compiler (`ext/compiler`), reference CLI (`relay chat`)
  │
  ▼  4 Control Verbs (`append` / `run` / `abort` / `checkout`)
Layer 0 — Pure Effect-Yielding Microkernel (`internal/{kernel,trace,profile}` + `pkg/relay`)
          Zero `os/exec`, zero `net/http`, zero callbacks, AHS v4 multi-branch trace (`manifest.json` + `records/<branch>.jsonl` + CAS `blobs/`),
          deterministic `Project()`, OS-agnostic `EffectiveProfile`, `StreamProvider` seam, `awaiting_tool` yield
```

### Core Components

- **Layer 0 Core** (`internal/{kernel,trace,profile}` + `pkg/relay`, Pareto-ratcheted `L_sloc <= 1350`, `L_api_cross <= 122`, **zero `os` / `syscall` / `net/http` / `os/exec`, WASM-compilable**):
  - **AHS v4-Aligned Storage**: OS-locked (`<session-dir>/.lock`) multi-branch trace (`manifest.json` + tear-safe `records/<branch>.jsonl` + 64 KiB CAS `blobs/sha256-<hex>`), zero `manifest.json` rewrites on normal append hot paths.
  - **4 Control Verbs**: `append` (`observation` | `compaction`), `run`, `abort`, `checkout` over full-duplex JSONL RPC (`relay rpc`) or in-process Go API (`pkg/relay.Engine`).
  - **OS-Agnostic v3 `EffectiveProfile`**: SHA-256 fingerprinted `manifest.json` (provider, `modalities`, `options`, `ToolDeclaration` schemas — zero local paths or secrets) + `system.md`. Profile drift fails closed with `relay.ErrProfileMismatch` (resolved offline via `relay fork` / `relay.Fork`).
  - **Pure Effect-Yielding Loop**: On `tool_use`, Layer 0 commits the `action` and yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` without spawning OS processes.
  - **Pure Orthogonal Seams (`StreamProvider`, `Store`, Semantic Profile, `Opaque`)**: Single-method `StreamProvider` + `ProviderError`, causal `Store` (`*trace.Log` or zero-disk `NewMemStore`), transport-free semantic fingerprinting (`NewProfile`), and vendor-agnostic `Opaque` continuation metadata keep `net/http`, `crypto/tls`, and `os/exec` completely out of Layer 0 and `ext/driver`.
- **Layer 1 Reusable Libraries & CLI** (`ext/` + `cmd/relay`):
  - **`ext/provider`, `ext/store`, `ext/rpc`**: Symmetric Layer 1 I/O adapters — HTTP/SSE vendor protocols (`anthropic`, `openai_chat`, `openai_responses`, `WithTransport`), AHS v4 POSIX filesystem store (`OpenOrCreate`, `Fork`, `LoadProfile`), and NDJSON stdin/stdout RPC server (`rpc.Serve`).
  - **`ext/driver`**: Reusable Go turn driver over `pkg/relay` with bounded tool loops, `Retry-After` exponential backoff, single-attempt `CompactFunc` overflow recovery, non-blocking `Reset()` fence, and fail-closed `AbortPendingTools()` crash recovery.
  - **`ext/runtime` & `ext/toolhost`**: `resident-jsonl` process manager with LSP-style soft cancel (`{"type":"cancel","call_id":"..."}`) before process-group kill, `ApprovalFunc` hook, ephemeral `progress` streaming, and canonical `<runtime event="...">` control-plane envelopes.
  - **`ext/compiler`, `ext/chat`, `ext/rpcclient`, `ext/toolschema`**: Profile compilation (`relay build`), reference CLI (`relay chat`), JSONL RPC client, and unified tool schemas.
- **Layer 2 Outer Kit** (`make build-ext` → `bin/`):
  - Tool binaries: `relay-tool-shell`, `relay-tool-fs`, `relay-tool-pty`, `relay-tool-subagent`, `relay-tool-web`.
  - Protocol & lifecycle bridges: `relay-compact`, `relay-mcp` (MCP stdio ↔ `resident-jsonl`), `relay-acp` (ACP v1 ↔ `relay rpc`).

## Explicit Non-Goals

To preserve Kolmogorov minimality and zero third-party Go dependencies (`go.mod` has 0 `require` directives), `relay` excludes:

- **No TUI / readline framework**: `relay chat` is a minimal reference host / smoke CLI, not an interactive terminal UI product.
- **No built-in interactive permission UI or policy engine**: Layer 0 has no concept of permissions; Layer 1 exposes `ApprovalFunc` and `<runtime event="permission_denied">`; production approval UX belongs in Layer 2 hosts (e.g., `relay-acp` or external apps).
- **No opinionated host workflows in Layer 0**: Key pools, provider fallback routing, auto-compaction scheduling, memory/channel orchestration, and spend ceilings belong in Layer 1/Layer 2 hosts.

## Quick Start

```bash
# Build core binary and all 8 outer-kit binaries
make build build-ext

# 1. Compile a frozen OS-agnostic v3 EffectiveProfile
./relay build --src <profile-src-dir> --out <effective-profile-dir> --context ./AGENTS.md --skills ./skills

# 2. Run the minimal reference CLI (interactive REPL or single-shot -p mode)
./relay chat --profile <effective-profile-dir> --session <session-dir>
./relay chat --profile <effective-profile-dir> --session <session-dir> -p "Summarize README.md"

# 3. Run as a pure Layer 0 Core RPC microkernel (for IDEs or Layer 2 hosts)
./relay rpc --profile <effective-profile-dir> --session <session-dir>

# 4. Outer Kit bridges (MCP & ACP)
./bin/relay-mcp --list-tools -- <mcp-server> [args...]
./bin/relay-acp --relay ./relay --profile <effective-profile-dir>

# 5. Offline trace operations
./relay project --profile <effective-profile-dir> --session <session-dir> --mode request
./relay fork --from <src-session-dir> --profile <new-effective-profile-dir> --to <dst-session-dir>
./relay verify --session <session-dir> --profile <effective-profile-dir>
```

## Specifications & Verification

- [Kernel Model & Invariants](docs/spec/01-kernel-model.md)
- [Wire Protocols & Data Contracts](docs/spec/02-wire-and-trace.md)
- [Binary Layout, Runtime & Verification](docs/spec/03-binary-and-ecosystem.md)
- [Acceptance Criteria](docs/spec/04-acceptance-criteria.md)
- [Engineering & Verification Contract](AGENTS.md)
- [Formal TLA+ Kernel Model](docs/spec/kernel.tla)

Run the full quality gate (guards, vet, `-race` test suite, fuzzers, and 3-OS cross-compilation):

```bash
make guard vet test fuzz cross-check
```
