# Changelog

All notable changes to **relay** are documented here.

## v3.2.0 — 2026-12-26

### Layer 2 Shared Session Runtime
- **Unified Session Host (`ext/session`)**: Extracted the shared Layer 2 turn/tool execution loop (`session.Host.RunTurn` with `TurnCallbacks` projection hooks, Layer 2 shell hooks, nested `AGENTS.md` injection, and optional `RetryPolicy`) and unified session tree/prefix helpers (`session.FormatTree`, `session.ResolveEntryID`); migrated both `ext/chat` (`-299` lines) and `ext/relay-acp` (`-178` lines) onto `ext/session` and `ext/compiler` runtime helpers while keeping `ext/rpc` strictly Layer 1.

### Provider Gateway & Protocol Hardening
- **Prompt Caching & Cache Accounting (`ext/provider`)**: Automatic Anthropic `cache_control: {"type": "ephemeral"}` breakpoints on `system`, last tool (gated by `compat.supports_cache_control_on_tools`), and last user message tail block; OpenAI `prompt_cache_key` session affinity (`WithPromptCacheKey` wired in `ext/daemon` + deterministic fallback on `api.openai.com`); full cache token accounting (`prompt_tokens_details.cached_tokens`, `input_tokens_details.cached_tokens`, `prompt_cache_hit_tokens`, `cache_write_tokens`, and Gemini `cachedContentTokenCount`).
- **Per-Provider Compatibility Layer & Gateway Routing (`ext/provider/compat.go`, `ext/compiler`)**: Declarative `provider.compat` knobs (`max_tokens_field`, `supports_developer_role`, `supports_usage_in_streaming`, `thinking_format` for `openai`/`deepseek`/`openrouter`/`qwen`, `requires_reasoning_content`, `supports_cache_control_on_tools`, `prompt_caching`, `prompt_cache_key`) with host/model auto-detection; named `providers.<name>` map in `~/.relay/config.json`, built-in `openrouter` and `gemini` presets, and non-destructive slash-delimited model ID routing on custom gateways.
- **Native Google Gemini Protocol (`ext/provider/gemini.go`)**: Direct `google_genai` SSE/JSON adapter (`streamGenerateContent?alt=sse`, `x-goog-api-key`) with `systemInstruction`, `thinkingConfig`, tool calls/results, and verbatim URL-safe base64 `thoughtSignature` preservation in `Block.Opaque["thought_signature"]`.
- **Stream Reliability & Retry Safety (`ext/provider`, `ext/daemon`, `ext/driver`, `ext/rpcclient`, `ext/session`)**: Per-chunk SSE idle timeout watchdog (`stream_idle_timeout_ms`, default 120s / 240s for reasoning) returning retryable `upstream_error`, `ResponseHeaderTimeout` on `ext/daemon` shared transport and `WithTransport` clones, non-streaming JSON fallback for Anthropic, deterministic cross-provider `tool_call_id` normalization and `[tool error]` prefixing, HTTP `413` context-overflow classification, and a `sawOutput` guard preventing auto-retry after partial output has already been streamed.

## v3.1.0 — 2026-12-25

### Coding Agent, Herdr & ACP Integration
- **Multi-Session Unix-Socket Daemon (`relay serve` / `--daemon`)**: Optional Layer 2 daemon (`ext/daemon`) sharing a pooled HTTP/2 client across concurrent sessions (~110 KiB marginal PSS/session), supporting exclusive `rw` writer / live `ro` observer attach and `--idle-ttl` hibernation with transparent cold reopen and `.lock` release.
- **First-Class ACP v1 & `pi` Parity (`relay acp`, `relay-tool-pi`)**: Built-in `relay acp` subcommand with zero-config auto-profile, repeatable `--tool-sets`, `promptCapabilities` (`embeddedContext`, `image`, `resource_link`), rich `tool_call`/`session/request_permission` metadata (`kind`, readable `title`, `locations`, native `diff` blocks), cumulative streaming `onProgress`, structured provider errors (`error.data` with `retryable`/`retryAfterMs`), `cwd` validation, `session/load` image replay and interrupted-tool normalization, plus full `relay chat` parity (Layer 2 hooks, nested `AGENTS.md`, `/skill:<name>` discovery/expansion, `/tree`, `/checkout`); bundled 4-tool `pi` preset (`read`, `bash`, `edit`, `write`) with streaming `bash`, binary image support, and SHA-256 stale-file guard.
- **Herdr Protocol & `/split` (`ext/chat`)**: Native OSC 7501 6-state status emission (UTF-8 rune-safe clipping), bounded drop-oldest Herdr Unix Socket worker with guaranteed `pane.release_agent` on exit, `pane.report_metadata`, error `notification.show`, full-flag `resume_argv`, cancellation-safe `Ctrl-C` approval handling, and `/split` session fork + right-pane spawn with orphan cleanup on failure.
- **Zero-Copy Skills, `--thinking`, Shell Hooks & Nested `AGENTS.md`**:
  - Zero-copy skill discovery from `~/.agents/skills/`, `.agents/skills/`, and `.relay/skills/` (project overrides global, symlink support, `<available_skills>` indexed by `location` + `sha256` without copying into cached profiles, explicit `/skill:<name>` invocation, zero disk writes on cache hit, and removal of `read_skill` auto-injection).
  - Reasoning control via `--thinking off|low|medium|high` (and `config.json` `thinking` default) wired to Anthropic `thinking.budget_tokens` and OpenAI `reasoning_effort`.
  - Lightweight Layer 2 shell hooks (`ext/hooks`: `pre_tool_use`, `post_tool_use`, `turn_end`) loaded from global and project `.relay/config.json`.
  - On-demand nested subdirectory `AGENTS.md` injection (`<nested-context>`) on first file access without mutating `profile_fingerprint`.

## v3.0.1 — 2026-12-20

### Packaging & Archival
- **Zenodo archive metadata (`.zenodo.json`)**: Software deposit title, author (ORCID), MIT license, keywords, and repository relation used by Zenodo when it archives a GitHub release.

## v3.0.0 — 2026-12-20

### Architecture & Layer 0 Microkernel
- **Pure Effect-Yielding Microkernel (`internal/{kernel,trace,profile}`)**: Zero third-party dependencies (`go.mod` stdlib-only), zero `os`/`syscall`/`net/http`/`os/exec`/`time`/`crypto/rand` in Layer 0 (WASM-pure), 4 orthogonal control verbs (`append`, `run`, `abort`, `checkout`), ordered Mailbox with zero-drop fixed-point barrier, and formal TLA+ specification (`docs/spec/kernel.tla`).
- **AHS v4-Aligned Multi-Branch Storage**: Replaced single-file traces with `<session-dir>/{manifest.json, records/<branch>.jsonl, blobs/sha256-<hex>, .lock}`, supporting 64 KiB CAS blob externalization (`BlobRef`), zero `manifest.json` rewrites on normal append hot paths, $O(1)$ lazy `Checkout()` when the target resides in the compacted tail, torn-tail truncation + `fdatasync` self-healing on `Open()`, and `FirstKeptID`-aware deterministic `Project()`.
- **OS-Agnostic `EffectiveProfile` (v3)**: SHA-256 fingerprinted `manifest.json` + `system.md` with `modalities` / `max_media_bytes` declarations, fail-closed `ErrProfileMismatch` verification, and cross-profile `relay fork` / `relay.Fork`.
- **Direct Streaming Providers (`ext/provider`)**: `anthropic`, `openai_chat`, and `openai_responses` with `text`/`thinking`/`tool_use` deltas, fail-closed malformed tool-call JSON handling, and RFC `Retry-After` parsing with overflow guards.
- **Embeddable Go Narrow Waist (`pkg/relay`)**: Public in-process API (`Open`, `Engine`, `Fork`, `ErrBusy`, `ErrProfileMismatch`, read-only `Header`/`ActivePath`/`ReadBlob`/`PendingToolUses`).

### Layer 1 Libraries & Layer 2 Outer Kit (`ext/`)
- **Reusable Turn Driver (`ext/driver`)**: Bounded tool execution loop over `pkg/relay`, `ToolPolicy` (`ParallelSafe` wave barriers, `ReplaySafe` auto-recovery, `MaxParallelTools`, panic isolation), `CoalescingSink`, `Retry-After` exponential backoff, single-attempt `CompactFunc` context-overflow recovery, non-blocking `Reset()` fence, and fail-closed `AbortPendingTools()` crash recovery.
- **Unified Tool Host & Runtime (`ext/runtime`, `ext/toolhost`, `ext/toolschema`, `ext/rpcclient`, `ext/compiler`, `ext/chat`)**: `resident-jsonl` framing, LSP-style soft cancel with process-group fallback, `ApprovalFunc` hook, and canonical `<runtime event="...">` control-plane envelopes.
- **Unified 9-in-1 Static Binary (`make build build-ext`)**: Bundles `relay` core plus `relay-tool-{shell,fs,pty,subagent,web}`, `relay-compact`, `relay-mcp`, and `relay-acp` into a single `CGO_ENABLED=0` static BusyBox executable (`7.69 MiB`) with `bin/` symlinks.

### Verification & Engineering Gates
- **Automated Guards & Pareto Ratchet (`Makefile`)**: Enforces zero `require`, zero `os/exec` in L0, test layout under `tests/`, single-source protocol invariants, and L0 complexity ratchets (`L0_MAX_SLOC`, `L0_MAX_API_CROSS`).
- **Multi-Tier Verification**: Race-enabled `tests/{unit,integration,conformance,verification,bench}` + `external_pkg`, 11 Go native fuzzers (`make fuzz`), TLA+ exhaustive check + 4 planted mutants + live Go trace validation (`make tlc`), 27-binary 3-OS cross-compilation (`make cross-check`), multi-scale `10^2`–`10^6` Pareto benchmarks (`make pareto`), reproducible 4-way empirical benchmark harness (`benchmarks/` comparing `relay`, `fx`, `pi`, and `dsh`, archived in `benchmarks/evidence/{latest.json,REPORT.md}` with Redstone-themed SVG charts generated by `benchmarks/plot_svg.py`), and downstream host regression gate (`make downstream-check`).

## v0.1.0-beta — 2026-06-18

Initial beta release establishing the single-agent file-defined profile prototype (superseded by the v3 layered microkernel architecture above).
