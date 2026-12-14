# Relay v3 Binary Layout, Composable Runtime & Verification Strategy

**Status**: Specification (v3)  
**Scope**: Single-binary layered package DAG, outer kit, and two-tier verification architecture.

---

## 1. Single-Binary Layered Package DAG

`relay` ships as a **single static, zero-dependency binary** suitable for read-only container drop-in (`-v ./relay:/usr/local/bin/relay:ro`). Internally, packages enforce a strict one-way layered DAG with zero global mutable state:

```
cmd/relay (CLI dispatcher: build | fork | project | rpc | chat)
  ├── Layer 0 Core (PURE — zero os/exec in kernel; OS-agnostic profiles)
  │     ├── internal/compiler   # Build-time only: extends, SYSTEM.d, skills -> frozen v3 EffectiveProfile
  │     └── internal/kernel     # Effect-yielding state machine: Mailbox, 4 verbs, awaiting_tool yield
  │           ├── internal/trace     # events.jsonl tear-safe I/O, .lock, tree index, Project(), Fork()
  │           ├── internal/profile   # Read-only v3 EffectiveProfile loader + SHA-256 fingerprint verifier
  │           └── internal/provider  # Thin direct SSE adapters (Anthropic, OpenAI Chat/Responses)
  ├── Layer 1 Runtime (USER-SPACE — composable tool execution)
  │     └── internal/runtime    # Registry: built-ins (bash/read_file/write_file), resident-jsonl + soft cancel, ApprovalFunc
  └── Ready-to-Run CLI
        └── internal/cli        # Composes Layer 0 + Layer 1 + Herdr socket lifecycle sync (`relay chat`)
```

### Hard Boundary Rules
1. **Layer 0 Purity**: `internal/kernel` imports **zero** `os`, `os/exec`, `syscall`, or `time`. Layer 0 Core (`trace` + `profile` + `compiler` + `provider` + `kernel`) stays compact (~2,200 LOC).
2. **Compiler Isolation**: `internal/kernel` and `internal/profile` MUST NOT import `internal/compiler`.
3. **Two Integration Surfaces in One Binary**:
   - `relay rpc`: Exposes pure Layer 0 Core over JSONL stdin/stdout for thick hosts (IDEs, Pi, custom orchestrators, cloud sandboxes).
   - `relay chat [--tools <tools.json>]`: Ready-to-run local CLI Agent composing Layer 0 + Layer 1 + built-in local tools.
4. **Provider Restraint**: Direct vendor HTTP/SSE translation only — no key pools, no hidden retries, fail-closed on malformed `tool_call` JSON.

---

## 2. Outer Kit (`ext/`)

Companion utilities under `ext/` never import `internal/kernel` and interact solely via public contracts:

| Component | Contract Surface | Purpose |
| :--- | :--- | :--- |
| `ext/relay-tool-shell` | `resident-jsonl` | Reference external shell/file tool process with live `progress` streaming and `stdin` EOF cleanup. |
| `ext/relay-compact` | RPC JSONL + `events.jsonl` | Reference external Compaction Operator watching token usage and appending `compaction` entries. |

---

## 3. Two-Tier Verification Strategy

Relay forbids internal mock unit tests (`internal/*_test.go` count = **0**) and enforces a two-tier suite always run under `go test -race`:

### Tier 1: Black-Box Spec Conformance Suite (`tests/conformance/`)
- Spawns the compiled `relay` binary against local HTTP/SSE stubs and real on-disk `EffectiveProfile` / `events.jsonl` files.
- Verifies v3 `profile_fingerprint` enforcement, all 4 verbs, `awaiting_tool` effect-yielding loop across all 3 direct protocols, `ephemeral` projection & `checkout` rewind, external compaction, cross-profile `relay fork`, and `relay project`.

### Tier 2: White-Box Boundary & Chaos Probes (`tests/boundary/`)
- Targets physical, concurrency, crash, and protocol edge cases:
  - Turn-end Mailbox race (zero dropped messages across randomized bursts).
  - Mid-tool async injection ordering (`tool_use` → `tool_result` → async event).
  - Process-group `abort` + orphan grandchild kill + trace balancing.
  - Tear-safe crash recovery, `SIGKILL` `.lock` release, `ready.pending_tool_uses` recovery, and `stdin` EOF child cleanup.
  - Mid-stream TCP drop and fail-closed malformed/truncated `tool_call` JSON across all 3 protocols.
  - 300-turn long-horizon soak test (0 goroutine leak, 0 FD leak).
  - UX streaming (`delta(block_type="tool_use")` + ephemeral `progress` with zero `events.jsonl` pollution), Layer 1 **LSP-style soft cancel** preserving resident process PID and state, and **ApprovalFunc** denial blocking execution.
