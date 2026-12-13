# Relay v2 Binary Layout, Outer Ecosystem & Verification Strategy

**Status**: Draft Specification (v2)  
**Scope**: Single-binary package boundaries, minimal usable outer kit, and Agent-era two-tier verification architecture.

---

## 1. Single-Binary Package DAG

`relay` ships as a **single static, zero-dependency binary** suitable for read-only container drop-in (`-v ./relay:/usr/local/bin/relay:ro`). Internally, packages enforce a strict one-way dependency DAG — **no package may import upward, and no global mutable state is permitted**:

```
cmd/relay (CLI dispatcher: build | fork | project | rpc | chat)
  ├── internal/compiler   # Build-time only: extends, SYSTEM.d, skills -> frozen EffectiveProfile
  ├── internal/kernel     # Runtime core: Mailbox, 4-verb event loop, Step atomicity, abort balancing
  │     ├── internal/trace     # events.jsonl tear-safe I/O, tree index, pure Project(), static Fork()
  │     ├── internal/profile   # Read-only frozen EffectiveProfile loader + SHA-256 fingerprint verifier
  │     ├── internal/tool      # resident-jsonl process manager + OS process-group isolation
  │     └── internal/provider  # Thin direct provider adapters (Anthropic, OpenAI Chat/Responses)
  └── internal/cli        # Thin interactive shell client (talks ONLY via RPC JSONL contract)
```

### Hard Boundary Rules
1. **`internal/kernel` target budget**: ≤ 600 LOC; runtime core (`trace` + `profile` + `tool` + `provider` + `kernel`) kept compact (~2,000 LOC soft guideline, prioritizing clarity and idiomatic `gofmt` over artificial line compression).
2. **Compiler isolation**: `internal/kernel` and `internal/profile` MUST NOT import `internal/compiler`. The runtime never sees raw profile source trees.
3. **Provider restraint**: `internal/provider` translates `ModelRequest` ↔ direct vendor HTTP/SSE streams (Anthropic Messages, OpenAI Chat, OpenAI Responses). It contains **no** multi-vendor routing pools, **no** alias registries, and **no** hidden retry heuristics — transport errors surface explicitly to the trace and egress.
4. **Zero Hooks**: No hook slots, no script discovery, no `RunContext` side-channels.

---

## 2. Minimal Usable Outer Kit (`ext/`)

A microkernel without companion utilities is unusable in daily practice. Relay v2 includes a small, curated set of reference outer programs under `ext/` (each compilable as an independent binary). **Strict rule: no program in `ext/` may import `internal/kernel` — they interact exclusively through the public contracts in `02-wire-and-trace.md`.**

| Component | Contract Surface | Purpose |
| :--- | :--- | :--- |
| `ext/relay-tool-shell` | `resident-jsonl` | Minimal reference tool process exposing `bash` and file read/write; makes `relay` immediately useful out-of-the-box. |
| `ext/relay-compact` | RPC JSONL + `events.jsonl` | Reference external Compaction Operator: watches `usage.total_tokens` (or overflow errors) on egress, summarizes older turns, and sends `append(kind="compaction")`. |
| `ext/relay-mcp-bridge` | `resident-jsonl` ↔ MCP | Thin bridge translating any MCP server (stdio/HTTP/SSE) into `resident-jsonl`, keeping MCP completely out of the kernel. |
| `relay chat` (`internal/cli`) | RPC JSONL + `relay fork` | Thin human-facing terminal shell translating input → `append` + `run`, rendering `delta`/`trace`, and supporting `/fork <profile>` (Fork-on-Mutate) and `/checkout <id>`. |

---

## 3. Agent-Era Two-Tier Verification Strategy

In an Agent-assisted codebase where internal implementations can be rewritten cheaply, **mock-heavy unit tests have negative value**: they mirror private code structure, break on harmless refactors, and fail to catch real protocol or concurrency bugs.

Relay v2 forbids internal mock unit tests and enforces a **two-tier verification suite**:

### Tier 1: Black-Box Spec Conformance Suite (`tests/conformance/`)
- **Execution model**: Compiles and spawns the **real `relay` binary** as an external subprocess, wired to:
  - A real local HTTP stub server (records exact outbound vendor HTTP bodies, streams scripted SSE responses);
  - A real child-process dummy tool speaking `resident-jsonl`;
  - Real on-disk `EffectiveProfile` and `events.jsonl` files.
- **What it locks down (100% derived from `01-kernel-model.md` & `02-wire-and-trace.md`)**:
  1. `profile_fingerprint` determinism and startup rejection on tampered manifest/system prompt.
  2. All 4 verbs (`append`, `run`, `abort`, `checkout`) and egress framing (`ready`, `ack`, `trace`, `delta`, `turn_end`, `error`).
  3. Pure projection verified directly on the HTTP stub's captured request bodies:
     - `ephemeral: true` observation appears in Step $k$ and vanishes in Step $k+1$;
     - `checkout` back before Step $k$'s `action` causes the `ephemeral` observation to reappear;
     - `compaction` truncates messages prior to `first_kept_id` and injects `summary`.
  4. `relay fork` creates an isolated session with valid `parent_session`, `forked_from`, `fork_boundary`, and new `profile_fingerprint` without mutating the parent trace.
- **Property**: Internal Go packages can be completely rewritten (or ported to another language) without modifying a single line of conformance tests.

### Tier 2: White-Box Boundary & Chaos Probes (`tests/boundary/`)
- **Execution model**: Targeted stress and fault-injection probes always executed under `go test -race`. Focused exclusively on physical, timing, and crash boundaries — never happy-path mirroring.
- **Required probes**:
  1. **Turn-end Mailbox race**: Fire concurrent `append` + `run` in the microsecond window as an inference returns final text → assert zero dropped messages and zero deadlocks across 100+ randomized iterations.
  2. **Mid-tool injection ordering**: Fire `append` while a slow tool is executing → assert `events.jsonl` strictly maintains `action(tool_use)` → `observation(tool_result)` → `observation(async_event)`.
  3. **Process-group `abort` & orphan balancing**: Spawn a tool that forks a sleeping grandchild process; trigger `abort` mid-execution → assert grandchild is killed (no orphan/zombie), trace contains synthetic `tool_result(is_error=true, content="aborted")`, and a subsequent `run` succeeds cleanly.
  4. **Crash / tear-safe recovery**: Truncate the final line of `events.jsonl` mid-JSON → assert kernel recovers cleanly to the last valid entry without losing prior history.
  5. **Mid-stream provider disconnect**: Drop TCP connection mid-SSE → assert explicit error surfacing and clean return to `Idle` without corrupting `events.jsonl`.
