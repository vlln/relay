# Changelog

All notable changes to **relay** are documented here.

## v3 (Active — `v3` branch)

### Architecture & Layer 0 Microkernel
- **Pure Effect-Yielding Microkernel (`internal/{kernel,trace,profile,provider}`)**: Zero third-party dependencies (`go.mod` stdlib-only), zero `os/exec` in Layer 0, 4 orthogonal control verbs (`append`, `run`, `abort`, `checkout`), ordered Mailbox with zero-drop fixed-point barrier, and formal TLA+ specification (`docs/spec/kernel.tla`).
- **AHS v4-Aligned Multi-Branch Storage**: Replaced single-file traces with `<session-dir>/{manifest.json, records/<branch>.jsonl, blobs/sha256-<hex>, .lock}`, supporting 64 KiB CAS blob externalization (`BlobRef`), zero `manifest.json` rewrites on normal append hot paths, and `FirstKeptID`-aware deterministic `Project()`.
- **OS-Agnostic `EffectiveProfile` (v3)**: SHA-256 fingerprinted `manifest.json` + `system.md` with `modalities` / `max_media_bytes` declarations, fail-closed `ErrProfileMismatch` verification, and cross-profile `relay fork` / `relay.Fork`.
- **Direct Streaming Providers**: `anthropic`, `openai_chat`, and `openai_responses` with `text`/`thinking`/`tool_use` deltas, fail-closed malformed tool-call JSON handling, and RFC `Retry-After` parsing with overflow guards.
- **Embeddable Go Narrow Waist (`pkg/relay`)**: Public in-process API (`Open`, `Engine`, `Fork`, `ErrBusy`, `ErrProfileMismatch`, read-only `Header`/`ActivePath`/`ReadBlob`/`PendingToolUses`).

### Layer 1 Libraries & Layer 2 Outer Kit (`ext/`)
- **Reusable Turn Driver (`ext/driver`)**: Bounded tool execution loop over `pkg/relay`, `Retry-After` exponential backoff, single-attempt `CompactFunc` context-overflow recovery, non-blocking `Reset()` fence, and fail-closed `AbortPendingTools()` crash recovery.
- **Unified Tool Host & Runtime (`ext/runtime`, `ext/toolhost`, `ext/toolschema`, `ext/rpcclient`, `ext/compiler`, `ext/chat`)**: `resident-jsonl` framing, LSP-style soft cancel with process-group fallback, `ApprovalFunc` hook, and canonical `<runtime event="...">` control-plane envelopes.
- **Outer Kit Binaries (`make build-ext`)**: `relay-tool-shell`, `relay-tool-fs`, `relay-tool-pty`, `relay-tool-subagent`, `relay-tool-web`, `relay-compact`, `relay-mcp`, and `relay-acp`.

### Verification & Engineering Gates
- **Automated Guards & Pareto Ratchet (`Makefile`)**: Enforces zero `require`, zero `os/exec` in L0, test layout under `tests/`, single-source protocol invariants, and L0 complexity ratchets (`L0_MAX_SLOC`, `L0_MAX_API_CROSS`).
- **Multi-Tier Verification**: Race-enabled `tests/{unit,integration,conformance,verification,bench}` + `external_pkg`, 10 Go native fuzzers (`make fuzz`), 27-binary 3-OS cross-compilation (`make cross-check`), multi-scale `10^2`–`10^6` Pareto benchmarks (`make pareto`), and downstream host regression gate (`make downstream-check`).

## v0.1.0-beta — 2026-06-18

Initial beta release establishing the single-agent file-defined profile prototype (superseded by the v3 layered microkernel architecture above).
