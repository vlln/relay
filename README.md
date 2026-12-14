# relay (v3)

**relay** is a Kolmogorov-minimal, pure effect-yielding Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime (**Layer 1 Runtime**), shipped as a single zero-dependency Go binary.

## Layered Protocol Stack

Relay follows strict layered encapsulation — each layer owns its own protocol framing and treats adjacent layers as opaque:

```
Layer 2 — External Application Harness (OUT OF SCOPE for relay)
          TUI/readline, interactive approval policies, Todo/planning, CLAUDE.md discovery,
          skills, auto-compaction scheduling, subagent orchestration (e.g. IDE / Pi / custom agent)
  │
  ▼  JSONL RPC (`relay rpc`) or Go library (`internal/runtime`)
Layer 1 — Composable User-Space Runtime (`internal/runtime`)
          Built-in local tools, external `resident-jsonl` tools + LSP soft cancel,
          `ApprovalFunc` hook, `<relay-runtime>` control-plane envelope, ephemeral progress
  │
  ▼  4 Control Verbs (`append` / `run` / `abort` / `checkout`)
Layer 0 — Pure Effect-Yielding Microkernel (`relay rpc`, zero `os/exec`)
          5 Trace Atoms (`events.jsonl`), deterministic `Project()`, OS-agnostic `EffectiveProfile`,
          3 direct SSE providers, `awaiting_tool` effect yield
```

```
relay rpc   → Pure Layer 0 Core (zero os/exec): Trace + Projection + Direct SSE Providers + awaiting_tool yield
relay chat  → Minimal Reference Host / Smoke CLI: Layer 0 Core + Layer 1 Runtime (unsandboxed, no TUI, no interactive approval)
```

### Core Components

- **Layer 0 Core** (`internal/{trace,profile,compiler,provider,kernel}`, ~2.2k LOC):
  - **5 Trace Atoms**: `session`, `observation`, `action`, `compaction`, `leaf` in a tear-safe, OS-locked `events.jsonl` tree.
  - **4 Control Verbs**: `append`, `run`, `abort`, `checkout` over full-duplex JSONL RPC.
  - **OS-Agnostic v3 `EffectiveProfile`**: SHA-256 fingerprinted `manifest.json` (model, options, `ToolDeclaration` schemas only — zero local paths or secrets) + `system.md`.
  - **Pure Effect-Yielding Loop**: When the model emits `tool_use`, Layer 0 commits the `action` and yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` instead of spawning OS processes.
  - **3 Direct Streaming Providers**: `anthropic`, `openai_chat`, and `openai_responses` with `tool_use` argument streaming deltas and fail-closed malformed JSON handling.
- **Layer 1 Runtime** (`internal/runtime`, ~480 LOC):
  - Built-in local tools (`bash`, `read_file`, `write_file`) with process-group isolation and live output streaming.
  - External `resident-jsonl` stateful tools (e.g., PTY, browser, LSP) with **LSP-style soft `{"type":"cancel","call_id":"..."}`** + grace period before process-group fallback.
  - Pre-execution `ApprovalFunc` hook, ephemeral `progress` streaming (zero `events.jsonl` pollution), and uniform `<relay-runtime>` control-plane envelopes separating runtime signals (`permission_denied`, `aborted`, `timeout`, `unknown_tool`, `runtime_error`) from raw tool output.

## Explicit Non-Goals (Layer 2 Responsibilities)

`relay` is **not** a full interactive coding-agent product (like Claude Code or Codex CLI). The following are **deliberately excluded** to preserve Kolmogorov minimality and zero external dependencies (`go.mod` has 0 third-party modules):

- **No TUI / readline / multiline editor**: `relay chat` is a minimal reference host and smoke CLI (stdin line loop + `-p` single-shot mode), not a terminal UI framework.
- **No built-in interactive approval UI or policy engine**: Layer 0 has zero concept of permissions; Layer 1 provides the `ApprovalFunc` hook and `<relay-runtime event="permission_denied">` envelope; `relay chat` intentionally passes `nil` (unsandboxed auto-run). Production permission UX belongs in Layer 2.
- **No opinionated agent workflows in core**: Todo trackers, directory-level `CLAUDE.md` discovery, automatic compaction daemons, runtime skill/MCP registries, lifecycle hooks, and subagent orchestration belong in Layer 2 hosts or external `ext/` utilities.

## Quick Start

```bash
go build -o relay ./cmd/relay

# 1. Compile a frozen OS-agnostic v3 EffectiveProfile (with optional AGENTS.md & skills/)
./relay build -src <profile-src-dir> -out <effective-profile-dir> -context ./AGENTS.md -skills ./skills

# 2. Run the minimal reference CLI (interactive REPL or single-shot `-p` mode; unsandboxed)
./relay chat -profile <effective-profile-dir> -session <session-dir>
./relay chat -profile <effective-profile-dir> -session <session-dir> -p "Summarize README.md"

# Optionally attach external resident-jsonl tools
./relay chat -profile <effective-profile-dir> -session <session-dir> -tools ./tools.json

# 3. Run as a pure Layer 0 Core RPC microkernel (for IDEs, Pi, or Layer 2 hosts)
./relay rpc -profile <effective-profile-dir> -session <session-dir>

# 4. Outer Kit bridges (MCP tools & ACP editor integration)
make build-ext
./bin/relay-mcp --list-tools --cmd <mcp-server> [-- <args>...]
./bin/relay-acp --relay ./relay --profile <effective-profile-dir>

# 5. Offline trace operations
./relay project -profile <effective-profile-dir> -session <session-dir>
./relay fork -from <src-session-dir> -profile <new-effective-profile-dir> -to <dst-session-dir>
```

## Specifications & Verification

- [Kernel Model & Invariants](docs/spec/01-kernel-model.md)
- [Wire Protocols & Data Contracts](docs/spec/02-wire-and-trace.md)
- [Binary Layout, Runtime & Verification](docs/spec/03-binary-and-ecosystem.md)
- [Formal TLA+ Kernel Model](docs/spec/kernel.tla)

Run the full black-box conformance and boundary/chaos/model-checking suite with race detection:

```bash
go test -count=1 -race ./tests/conformance/... ./tests/boundary/...
```
