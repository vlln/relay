# Relay v3 Kernel Model & Invariants

**Status**: Specification (v3)  
**Design Goal**: Kolmogorov-minimal, pure effect-yielding, deterministic, white-box attributable Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime (**Layer 1 Runtime**).

---

## 1. Layered Architecture, Core Axioms & Explicit Non-Goals

Relay v3 applies network-stack encapsulation to Agent systems. Each layer owns its own protocol framing and treats adjacent layers as opaque:

- **Layer 0 Core** (`internal/{trace,profile,compiler,provider,kernel}`): Pure event-sourced state machine with **zero `os/exec`** (`internal/kernel` imports zero `os`, `os/exec`, `syscall`, or `time`). Exposed directly via `relay rpc`. Treats `observation.content` and `tool_result.content` as opaque payloads.
- **Layer 1 Runtime** (`internal/runtime`): Composable user-space tool registry supporting built-in local tools (`bash`, `read_file`, `write_file`), external `resident-jsonl` stateful tool processes (with LSP-style soft cancel), approval gating (`ApprovalFunc`), live `progress` streaming, and `<relay-runtime>` control-plane envelopes.
- **Minimal Reference Host** (`relay chat` / `internal/cli`): Thin, unsandboxed smoke CLI composing Layer 0 + Layer 1 + native terminal multiplexer lifecycle sync (e.g. Herdr) in a single binary. Intentionally omits TUI/readline and interactive permission prompts.
- **Layer 2 Application Harness (Out of Scope for `relay`)**: Full interactive coding-agent products, IDEs, or orchestrators built *on top of* `relay rpc` or `internal/runtime`.

### Layer 0 Axioms

All complexity outside four Layer 0 axioms is pushed out of the kernel:

1. **Frozen OS-Agnostic Policy (`EffectiveProfile`, v3)**: A session is bound at creation to one immutable, compiled `EffectiveProfile` identified by `profile_fingerprint` (SHA-256). `manifest.json` contains **only** pure LLM-facing declarations (`provider`, `options`, `tools: []ToolDeclaration`) — zero local executable paths, args, or env bindings. Dynamic changes use **Fork-on-Mutate**.
2. **Trace as Single Source of Truth (`events.jsonl`)**: Session state lives solely in an append-only event tree (`events.jsonl`) guarded by an OS-level `.lock`. The kernel holds zero durable state outside this file and zero invisible context.
3. **Pure Deterministic Projection**: Every model inference request is a pure function of the frozen profile and the current active path:
   $$\text{ModelRequest} = \text{Project}(\text{EffectiveProfile},\ \text{ActivePath}(\text{events.jsonl}))$$
4. **Pure Effect-Yielding Kernel (Zero `os/exec`, Zero Hooks)**: When an inference `action` contains `tool_use` blocks, Layer 0 **never executes tools itself**. It commits the `action` to `events.jsonl` and yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` back to the host/Layer 1 runtime.

### Explicit Non-Goals (Layer 2 Boundaries)

To prevent scope creep and preserve zero external dependencies (`go.mod` = 0 third-party modules), the following capabilities are **intentionally excluded** from `relay`:

- **Permission policies & approval UI**: Layer 0 has zero concept of permissions. Layer 1 exposes `ApprovalFunc` and emits `<relay-runtime event="permission_denied">`, while `relay chat` intentionally runs unsandboxed without interactive prompts.
- **Rich TUI / readline / multiline editors**: Terminal UX frameworks belong in Layer 2 hosts.
- **Application workflows**: Todo/planning state, directory-level `CLAUDE.md` discovery, automatic compaction daemons, runtime skill/MCP registries, lifecycle hooks, and subagent orchestration belong in Layer 2 or external `ext/` utilities.

---

## 2. The 5 Irreducible Trace Atoms

`events.jsonl` consists of a single root line (`session`) followed by append-only tree entries (`id`, `parent_id`, `ts`). Every entry is one of exactly **5 types**:

| Type | Role | Causal Semantics |
| :--- | :--- | :--- |
| `session` | Root header | Declares immutable `profile_fingerprint` and optional fork lineage (`parent_session`, `parent_profile_fingerprint`, `forked_from`, `fork_boundary`). |
| `observation` | External input | Any fact entering the Agent's view: human input, tool results, async worker callbacks, cron triggers, branch summaries. Carries `source`, `content`, and 1-bit `ephemeral`. |
| `action` | Model output | One LLM inference response: `content` (`text`, `thinking`, `tool_use`), `stop_reason`, `usage`, `response_id`, `error`. |
| `compaction` | Projection cut | Declares `summary` and `first_kept_id`. Truncates projected history prior to `first_kept_id` without deleting historical entries. |
| `leaf` | Timeline cursor | Moves `active_leaf_id` to an existing `target_id` (or `null` for root) to switch branches losslessly. |

**Active Path**: Starting from `active_leaf_id` (updated automatically on append, or explicitly by `leaf`), walking `parent_id` back to the `session` root yields the unique causal timeline `ActivePath`.

---

## 3. The 4 Irreducible Control Verbs

All runtime interaction over the full-duplex RPC channel reduces to **4 orthogonal verbs**:

| Verb | Idempotency / Busy Rule | Semantics |
| :--- | :--- | :--- |
| `append` | Never returns `busy` | Enqueues an immutable `observation` (`source`, `content`, `ephemeral`) or `compaction` (`summary`, `first_kept_id`) into the kernel's ordered **Mailbox**. Always accepted immediately. |
| `run` | Idempotent; never returns `busy` | Advances the Worker by executing inference steps until either (a) the model emits `tool_use` blocks → yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])`, or (b) the model emits no `tool_use` AND Mailbox has no pending `run` → yields `turn_end(status="completed")`. |
| `abort` | Idempotent | Cancels any in-flight LLM stream, commits a partial `action(stop_reason="aborted")`, and transitions to `Idle`. |
| `checkout` | Allowed only when `Idle` (else `busy`) | Appends a `leaf` entry pointing `active_leaf_id` to `target_id`. Replaces `navigate`, `rewind`, and `edit`. |

*Note*: `fork` is an offline/static trace operation (`relay fork`), not a stateful turn-loop verb.

---

## 4. State Machine, Mailbox & Effect-Yielding Loop

The kernel maintains a two-state Worker (`Idle` | `Running`) and an ordered in-memory **Mailbox**.

### 4.1 LLM Wire Atomicity Invariant
In all modern LLM APIs, an `action` containing `tool_use` blocks MUST be immediately followed by an `observation(source="tool")` containing matching `tool_result` blocks.

### 4.2 Commit & Yield Rules
1. **When `Idle`**:
   - If unresolved `pending_tool_uses` exist on the active leaf, any non-tool `append` is deferred into the FIFO Mailbox until `observation(source="tool")` lands, preserving `tool_use` → `tool_result` adjacency and causal FIFO order.
   - Otherwise, `append` commits directly to `events.jsonl` (appending to `active_leaf_id`) and mirrors the committed entry to egress.
   - `run` transitions `Idle -> Running` and enters the Step loop.
   - `checkout` clears any deferred Mailbox entries, commits a `leaf` entry, and mirrors it to egress.
2. **When `Running` (Single-Step Effect Loop)**:
   - Incoming `append`s are placed in the **Mailbox** (never rejected) and acknowledged immediately.
   - **Step Start (Barrier 1)**: Drain Mailbox in FIFO order and commit all entries atomically to `events.jsonl` (mirrored to egress).
   - **Inference**: Compute `req = Project(EffectiveProfile, ActivePath)` and stream LLM response (including `delta` for `text`, `thinking`, and `tool_use` arguments). Commit `action` to `events.jsonl` (mirrored to egress).
   - **Effect Yield (if `action` has `tool_use` blocks)**: Hold any queued Mailbox entries until `observation(source="tool")` lands so `tool_use` → `tool_result` adjacency is preserved. Emit `turn_end(status="awaiting_tool", pending_tool_uses=[...])` and transition to `Idle`.
   - **Host / Layer 1 Execution**: The host (or `internal/runtime.Registry`) optionally runs approval checks, executes tools (streaming ephemeral `progress` to stderr/UI without touching `events.jsonl`), sends `append(source="tool", content=[tool_result...])`, and calls `run` to resume.
   - **Fixed-Point Check (Barrier 2 — Zero-Drop Guarantee)**: When `action` has **no** `tool_use` blocks, acquire the state lock before transitioning to `Idle`:
     - If Mailbox contains entries AND `run_requested` is true: drain Mailbox, commit, clear `run_requested`, and continue the loop.
     - If Mailbox contains passive entries (`run_requested == false`): drain and commit them after the final `action`, emit `turn_end(status="completed")`, and transition to `Idle`.
     - Otherwise: emit `turn_end(status="completed")` and transition to `Idle`.

### 4.3 Crash Recovery (`ready.pending_tool_uses`)
If a host crashes after Layer 0 committed `action(tool_use)` but before `observation(source="tool")` was appended, reopening the session emits `ready` with `pending_tool_uses` populated. The host can immediately resume tool execution or append synthetic `interrupted` results; if `run` is called directly without resolving them, `Project()` self-heals by synthesizing `tool_result(is_error=true, content="interrupted")` in projection without mutating `events.jsonl`.

---

## 5. Pure-Function Projection & `ephemeral` Rule

`Project(EffectiveProfile, ActivePath)` walks `ActivePath` from root to `active_leaf_id`:

1. **Compaction Cut**: Locate the **last** `compaction` entry on `ActivePath` (if any), emit its `summary` as the initial context handoff message, and continue strictly from `first_kept_id` onward.
2. **Ephemeral Visibility Rule**: An `observation` with `ephemeral: true` is projected **if and only if no `action` entry appears after it on `ActivePath`**.
3. **Source Framing**: `user` projects as a standard user turn; `tool` projects `tool_result` blocks directly; any other `source` wraps in `<event source="{source}" ts="{ts}">\n{content}\n</event>`.
4. **Fail-Closed Malformed Tool Arguments**: All 3 provider adapters fail closed if a streamed `tool_use` contains malformed or truncated JSON arguments (e.g., `max_tokens` cut mid-JSON), surfacing `provider_error` without committing a corrupted `action`.

---

## 6. Hard Interrupt (`abort`) & Layer 1 LSP-Style Soft Cancel

- **Layer 0 `abort` (During LLM Streaming)**: Cancels the HTTP context, commits `action(stop_reason="aborted")` with any partial blocks streamed so far, emits `turn_end(status="aborted")`, and returns to `Idle`.
- **Layer 1 Cancellation (During Tool Execution)**:
  - For external stateful `resident-jsonl` tools (e.g., PTY, browser, LSP), Layer 1 first sends `{"type":"cancel","call_id":"..."}` and waits `cancel_grace_ms` (default 200ms). If the tool acknowledges and cancels the single call, **the resident process and its state remain alive** for subsequent calls.
  - Only if the tool ignores soft cancel past the grace period does Layer 1 fall back to `killProcGroup` (`Setpgid` / Job Object).
  - Uncompleted `tool_use` blocks receive synthetic `tool_result(is_error=true)` wrapped in the Layer 1 `<relay-runtime event="aborted" tool="...">` control-plane envelope (see `02-wire-and-trace.md` §4.4) before returning control to the host.

---

## 7. Attributability & LLM Training Alignment

Combining OS-agnostic immutable `EffectiveProfile` + `Fork-on-Mutate` + pure projection yields native SFT/RL readiness:
- **Cross-Machine Policy Equivalence**: Because `manifest.json` v3 contains no local binary paths or env bindings, the same `profile_fingerprint` is identical across Linux, macOS, Windows, and cloud clusters.
- **Exact Loss-Mask Boundary**: Entries `<= fork_boundary` are off-policy (`loss_mask = 0`); `action` entries `> fork_boundary` are on-policy (`loss_mask = 1`).
- **Exact Context Reconstruction**: For any `action` entry $a_k$, `Project(profile, PathToRoot(a_k.parent_id))` reconstructs the exact prompt that produced $a_k$.
