# relay (v3)

**relay** is a Kolmogorov-minimal, pure effect-yielding Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime (**Layer 1 Runtime**), shipped as a single zero-dependency Go binary.

## Architecture at a Glance

```
relay rpc   → Pure Layer 0 Core (zero os/exec): Trace + Projection + Direct SSE Providers + awaiting_tool yield
relay chat  → Ready-to-run CLI Agent: Layer 0 Core + Layer 1 Runtime (built-ins + resident-jsonl tools)
```

- **Layer 0 Core** (`internal/{trace,profile,compiler,provider,kernel}`, ~2.2k LOC):
  - **5 Trace Atoms**: `session`, `observation`, `action`, `compaction`, `leaf` in a tear-safe, OS-locked `events.jsonl` tree.
  - **4 Control Verbs**: `append`, `run`, `abort`, `checkout` over full-duplex JSONL RPC.
  - **OS-Agnostic v3 `EffectiveProfile`**: SHA-256 fingerprinted `manifest.json` (model, options, `ToolDeclaration` schemas only — zero local paths or secrets) + `system.md`.
  - **Pure Effect-Yielding Loop**: When the model emits `tool_use`, Layer 0 commits the `action` and yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` instead of spawning OS processes.
  - **3 Direct Streaming Providers**: `anthropic`, `openai_chat`, and `openai_responses` with `tool_use` argument streaming deltas and fail-closed malformed JSON handling.
- **Layer 1 Runtime** (`internal/runtime`, ~455 LOC):
  - Built-in local tools (`bash`, `read_file`, `write_file`) with process-group isolation and live output streaming.
  - External `resident-jsonl` stateful tools (e.g., PTY, browser, LSP) with **LSP-style soft `{"type":"cancel","call_id":"..."}`** + grace period before process-group fallback.
  - Pre-execution `ApprovalFunc` hook for side-effecting tools and ephemeral `progress` streaming (zero `events.jsonl` pollution).

## Quick Start

```bash
go build -o relay ./cmd/relay

# 1. Compile a frozen OS-agnostic v3 EffectiveProfile
./relay build -src <profile-src-dir> -out <effective-profile-dir>

# 2. Run as a ready-to-use interactive CLI Agent (Layer 0 + Layer 1 + built-in tools)
./relay chat -profile <effective-profile-dir> -session <session-dir>

# Optionally attach external resident-jsonl tools
./relay chat -profile <effective-profile-dir> -session <session-dir> -tools ./tools.json

# 3. Run as a pure Layer 0 Core RPC microkernel (for IDEs, Pi, or custom hosts)
./relay rpc -profile <effective-profile-dir> -session <session-dir>

# 4. Offline trace operations
./relay project -profile <effective-profile-dir> -session <session-dir>
./relay fork -from <src-session-dir> -profile <new-effective-profile-dir> -to <dst-session-dir>
```

## Specifications & Verification

- [Kernel Model & Invariants](docs/spec/01-kernel-model.md)
- [Wire Protocols & Data Contracts](docs/spec/02-wire-and-trace.md)
- [Binary Layout, Runtime & Verification](docs/spec/03-binary-and-ecosystem.md)

Run the full black-box conformance and boundary/chaos suite with race detection:

```bash
go test -count=1 -race ./tests/conformance/... ./tests/boundary/...
```
