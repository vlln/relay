# Relay v2 Acceptance Criteria (Definition of Done)

**Status**: Approved (v2.0)  
**Scope**: Machine-verifiable gates required before Relay v2.0 is considered complete.

---

## Gate 1: Architectural Boundaries & Code Budget (Static)

1. **One-way dependency DAG** (verified via `go list -f '{{.ImportPath}}: {{.Imports}}' ./...`):
   - `internal/kernel`, `internal/profile`, `internal/trace` MUST NOT import `internal/compiler`.
   - `ext/...` and `internal/cli` MUST NOT import `internal/kernel`.
   - Zero hook slots, zero MCP client code, zero built-in compaction prompt templates in `internal/...`.
2. **Code budget** (non-test `.go` files):
   - `internal/kernel` ≤ 600 LOC.
   - Total runtime core (`internal/trace` + `internal/profile` + `internal/tool` + `internal/provider` + `internal/kernel`) ≤ 2,000 LOC.
3. **Single static binary**:
   - `CGO_ENABLED=0 go build -o relay ./cmd/relay` succeeds and produces a statically linked binary.

---

## Gate 2: Black-Box Spec Conformance (`go test ./tests/conformance/...`)

Executed against the real compiled `relay` binary wired to a local HTTP stub server and a real child-process dummy tool:

1. **Fingerprint enforcement**: Mutating any 1 byte in `manifest.json` or `system.md` before resuming an existing session causes non-zero exit with a fingerprint mismatch error.
2. **4-verb protocol**: `append` always returns `ack` (never `busy`) in both `Idle` and `Running`; `run` converges idempotently to `turn_end`; `checkout` switches `active_leaf_id` when `Idle` and returns `error(code="busy")` when `Running`.
3. **Pure projection & `ephemeral`**: Verified on outbound HTTP stub request bodies — `ephemeral: true` observation appears in Step $k$, vanishes in Step $k+1$, and reappears after `checkout` before Step $k$'s `action`.
4. **External `compaction`**: After `append(kind="compaction")`, the next HTTP request truncates messages prior to `first_kept_id` and injects `summary`, while on-disk `events.jsonl` retains all prior entries untouched.
5. **Cross-profile `fork`**: `relay fork` creates a new session with the new `profile_fingerprint`, `parent_session`, `forked_from`, and `fork_boundary`; parent `events.jsonl` SHA-256 is unchanged.
6. **Direct vendor protocols**: HTTP stub verifies streaming `delta` + `tool_use` → `tool_result` loop for all three protocols (`anthropic`, `openai_chat`, `openai_responses`).

---

## Gate 3: White-Box Boundary & Chaos Probes (`go test -race ./tests/boundary/...`)

All probes pass under `-race` with zero data races and zero deadlocks:

1. **Turn-end Mailbox race**: 100+ iterations of concurrent `append` + `run` fired at the turn-completion boundary → 0 dropped messages.
2. **Mid-tool injection ordering**: Async `append` during slow tool execution → `events.jsonl` strictly preserves `action(tool_use)` → `observation(tool_result)` → `observation(async)`.
3. **`abort` process-group cleanup & orphan balancing**: Tool spawns a sleeping grandchild; `abort` kills the entire process group (grandchild PID gone), commits synthetic `tool_result(is_error=true, content="aborted")`, and a subsequent `run` succeeds.
4. **Tear-safe crash recovery**: Truncating the final line of `events.jsonl` mid-JSON still loads cleanly to the last valid entry.
5. **Mid-stream TCP disconnect**: HTTP stub drops connection mid-SSE → explicit error emitted, Worker returns cleanly to `Idle`, `events.jsonl` remains valid.

---

## Gate 4: Minimal Usable Outer Kit (E2E)

1. `relay build` compiles a source directory with `SYSTEM.d/` into a frozen `EffectiveProfile` with 100% deterministic `profile_fingerprint`.
2. `ext/relay-tool-shell` executes real shell commands over `resident-jsonl` driven by the kernel.
3. `ext/relay-compact` watches egress and sends `append(kind="compaction")` upon threshold.
4. `relay chat` drives the kernel purely over RPC JSONL, supporting multi-turn chat, `/checkout`, and `/fork`.

*(Note: `ext/relay-mcp-bridge` is scoped to v2.1.)*

---

## Gate 5: Zero-Mock Testing Discipline

- No mock-based unit tests mirroring `internal/*` private methods or structs. All verification lives in `tests/conformance/` and `tests/boundary/`.
