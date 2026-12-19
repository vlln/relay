# Relay v3 Kernel Model & Invariants

**Status**: Specification (v3)  
**Design Goal**: Kolmogorov-minimal, pure effect-yielding, deterministic, white-box attributable Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime and Go driver (**Layer 1**).

## 1. Layered Architecture, Core Axioms & Explicit Non-Goals

Relay v3 applies network-stack encapsulation to Agent systems. Each layer owns its own protocol framing and treats adjacent layers as opaque:

- **Layer 0 Core (`internal/{kernel,trace,profile,provider}` + `pkg/relay`)**: Pure event-sourced state machine with **zero `os/exec`** (`internal/kernel` imports zero `os`, `os/exec`, `syscall`, or `time`). Exposed over JSONL via `relay rpc` and in-process via `pkg/relay.Engine`. Treats `observation.content` and `tool_result.content` as opaque payloads.
- **Layer 1 User-Space Runtime & Libraries (`ext/{driver,runtime,chat,compiler,rpcclient,toolhost,toolschema}` + `cmd/relay`)**:
  - `ext/driver`: Reusable Go turn driver over `pkg/relay` handling bounded tool loops, `Retry-After` backoff, single-attempt `CompactFunc` overflow recovery, non-blocking `Reset()`, and fail-closed `AbortPendingTools()`.
  - `ext/runtime` & `ext/toolhost`: Composable tool registry dispatching to `resident-jsonl` tool processes (with LSP-style soft cancel), `ApprovalFunc` gating, ephemeral `progress` streaming, and canonical `<runtime event="...">` control-plane envelopes.
  - `ext/compiler` & `ext/chat`: Build-time `EffectiveProfile` compiler (`relay build`) and thin reference CLI (`relay chat`).
- **Layer 2 Application Harnesses & Outer Kit (`ext/relay-*` or external hosts)**: Decoupled tool binaries (`relay-tool-{shell,fs,pty,subagent,web}`), bridges (`relay-mcp`, `relay-acp`, `relay-compact`), and full interactive products built on top of `pkg/relay`, `ext/driver`, or `relay rpc`.

### Layer 0 Axioms

All complexity outside four Layer 0 axioms is pushed out of the kernel:

1. **Frozen OS-Agnostic Policy (`EffectiveProfile`, v3)**: A session is bound at creation to one immutable, compiled `EffectiveProfile` identified by `profile_fingerprint` (SHA-256). `manifest.json` contains **only** pure LLM-facing declarations (`provider`, `options`, `tools: []ToolDeclaration`) — zero local executable paths, args, or secrets. Profile changes use **Fork-on-Mutate** (`relay fork` / `relay.Fork`).
2. **Trace as Single Source of Truth (AHS v4 Layout)**: Session state lives solely in an OS-locked (`<session-dir>/.lock`) directory containing `manifest.json`, append-only branch logs (`records/<branch>.jsonl`), and content-addressed blobs (`blobs/sha256-<hex>`). The kernel holds zero durable state outside this directory and zero invisible context.
3. **Pure Deterministic Projection**: Every model inference request is a pure function of the frozen profile and the current active path:
   $$\text{ModelRequest} = \text{Project}(\text{EffectiveProfile},\ \text{ActivePath}(\text{session}))$$
4. **Pure Effect-Yielding Kernel (Zero `os/exec`, Zero Hooks)**: When an inference `action` contains `tool_use` blocks, Layer 0 **never executes tools itself**. It commits the `action` to the active branch log and yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` back to the host / Layer 1 driver.

### Explicit Non-Goals

To preserve zero external dependencies (`go.mod` = 0 third-party modules) and Layer 0 minimality:

- **Permission policies & approval UI**: Layer 0 has zero concept of permissions. Layer 1 exposes `ApprovalFunc` and `<runtime event="permission_denied">`, while interactive approval UX belongs in Layer 2 hosts (e.g., `relay-acp`).
- **Rich TUI / readline / multiline editors**: Terminal UX frameworks belong in Layer 2 hosts.
- **Host orchestration in Layer 0**: Key pools, multi-provider fallback routing, auto-compaction scheduling, spend ceilings, memory/channel routing, and subagent orchestration belong in Layer 1 / Layer 2 hosts.

## 2. AHS v4 Trace Model & Entry Types

A session directory consists of a root `manifest.json` (`type: "session"`, `version: 3`, `profile_fingerprint`, `branches`, `HEAD`), append-only branch files `records/<branch>.jsonl`, and optional CAS blobs `blobs/sha256-<hex>` (externalized when a payload exceeds `DefaultBlobThreshold = 64 KiB`):

| Record / Artifact | Role | Causal Semantics |
| :--- | :--- | :--- |
| `manifest.json` (`session`) | Root header & branch table | Declares immutable `profile_fingerprint`, `branches` (`parentBranch`, `parentRecordId`), `HEAD` (`branch`, `recordId`), and optional fork lineage (`parent_session`, `parent_profile_fingerprint`, `forked_from`, `fork_boundary`). Not rewritten on normal append hot paths. |
| `observation` | External input | Any fact entering the Agent's view: human input (`user`), tool results (`tool`), or custom sources. Carries `source`, `content` (`[]Block`), and 1-bit `ephemeral`. |
| `action` | Model output | One LLM inference response: `content` (`thinking`, `text`, `tool_use`), `stop_reason`, `usage`, `opaque`, `error`. |
| `compaction` | Projection cut | Declares `summary` and `first_kept_id`. Truncates projected history prior to `first_kept_id` without deleting historical entries. |

**Active Path & Branching**: `HEAD.branch` selects the active branch file; `HEAD.recordId == nil` means the tail of that branch. `checkout(target_id)` updates `HEAD` (and on subsequent append from a non-tail record, mints a new branch `records/b00N.jsonl` anchored at `parentBranch`/`parentRecordId`), preserving prior branches losslessly.

## 3. The 4 Irreducible Control Verbs

All runtime interaction over `relay rpc` and `pkg/relay.Engine` reduces to **4 orthogonal verbs**:

| Verb | Idempotency / Busy Rule | Semantics |
| :--- | :--- | :--- |
| `append` | Never returns `busy` | Enqueues an immutable `observation` (`source`, `content`, `ephemeral`) or `compaction` (`summary`, `first_kept_id`) into the kernel's ordered **Mailbox**. Always accepted immediately. |
| `run` | Idempotent; never returns `busy` | Advances the Worker by executing inference steps until either (a) the model emits `tool_use` blocks → yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])`, or (b) the model emits no `tool_use` AND Mailbox has no pending `run` → yields `turn_end(status="completed")`. |
| `abort` | Idempotent | Cancels any in-flight LLM stream, commits a partial `action(stop_reason="aborted")`, and transitions to `Idle`. |
| `checkout` | Allowed only when `Idle` (else `busy`) | Moves `HEAD` to an existing `target_id` (or `null` for root) to rewind or switch branches losslessly. |

*Note*: `fork` is an offline/static trace operation (`relay fork` / `relay.Fork`), not a stateful turn-loop verb.

## 4. State Machine, Mailbox & Effect-Yielding Loop

The kernel maintains a two-state Worker (`Idle` | `Running`) and an ordered in-memory **Mailbox** (formally verified in `docs/spec/kernel.tla`).

```mermaid
stateDiagram-v2
    [*] --> Idle

    state Idle {
        [*] --> Ready
        Ready --> AwaitingTool : "StepYieldToolUse (awaitingTool=true)"
        AwaitingTool --> Ready : "AppendToolResult (flush mailbox)"
        AwaitingTool --> Ready : "checkout (clear mailbox)"
        Ready --> Ready : "append (commit) / checkout"
        AwaitingTool --> AwaitingTool : "append (defer to mailbox)"
    }

    Ready --> Running : "run (runReq=false)"
    Running --> Running : "run (runReq=true) / append (queue mailbox)"
    Running --> Running : "StepCompleteText [runReq=true]"
    Running --> Ready : "StepCompleteText [runReq=false]"
    Running --> AwaitingTool : "StepYieldToolUse (yield pending_tool_uses)"
    Running --> Ready : "abort (StepAbort, flush mailbox)"
```

*This diagram summarizes the formal state machine verified in `docs/spec/kernel.tla` (`state ∈ {"Idle", "Running"}`, `awaitingTool`, `runReq`, and FIFO `mailbox`).*

### 4.1 LLM Wire Atomicity Invariant
In all modern LLM APIs, an `action` containing `tool_use` blocks MUST be immediately followed by an `observation(source="tool")` containing matching `tool_result` blocks.

### 4.2 Commit & Yield Rules
1. **When `Idle`**:
   - If unresolved `pending_tool_uses` exist on the active leaf, any non-tool `append` is deferred into the FIFO Mailbox until `observation(source="tool")` lands, preserving `tool_use` → `tool_result` adjacency and causal FIFO order.
   - Otherwise, `append` commits directly to `records/<branch>.jsonl` and mirrors the committed entry to egress.
   - `run` transitions `Idle -> Running` and enters the Step loop.
   - `checkout` clears any deferred Mailbox entries, updates `HEAD`, and returns the new active leaf/branch.
2. **When `Running` (Single-Step Effect Loop)**:
   - Incoming `append`s are placed in the **Mailbox** (never rejected) and acknowledged immediately.
   - **Step Start (Barrier 1)**: Drain Mailbox in FIFO order and commit all entries atomically to `records/<branch>.jsonl` (mirrored to egress).
   - **Inference**: Compute `req = Project(EffectiveProfile, ActivePath)` and stream LLM response (including `delta` for `text`, `thinking`, and `tool_use` arguments). Commit `action` to disk (mirrored to egress).
   - **Effect Yield (if `action` has `tool_use` blocks)**: Hold queued Mailbox entries until `observation(source="tool")` lands. Emit `turn_end(status="awaiting_tool", pending_tool_uses=[...])` and transition to `Idle`.
   - **Host / Layer 1 Execution**: The host or `ext/driver` + `ext/runtime` optionally runs approval checks, executes tools (streaming ephemeral `progress` without touching trace records), appends `observation(source="tool", content=[tool_result...])`, and calls `run` to resume.
   - **Fixed-Point Check (Barrier 2 — Zero-Drop Guarantee)**: When `action` has **no** `tool_use` blocks, acquire the state lock before transitioning to `Idle`:
     - If Mailbox contains entries AND `run_requested` is true: drain Mailbox, commit, clear `run_requested`, and continue the loop.
     - If Mailbox contains passive entries (`run_requested == false`): drain and commit them after the final `action`, emit `turn_end(status="completed")`, and transition to `Idle`.
     - Otherwise: emit `turn_end(status="completed")` and transition to `Idle`.

### 4.3 Crash Recovery (`ready.pending_tool_uses`)
If a host crashes after Layer 0 committed `action(tool_use)` but before `observation(source="tool")` was appended, reopening the session emits `ready` with `pending_tool_uses` populated. Hosts should prefer fail-closed recovery (`ext/driver.AbortPendingTools`) to pair dangling calls with synthetic interrupted `tool_result(is_error=true)` entries without replaying side-effecting or poison-pill tools (or `RecoverPendingTools` only for idempotent executors). If `run` is called directly without resolving them, `Project()` self-heals by synthesizing `tool_result(is_error=true, content="interrupted")` in projection without mutating the trace.

## 5. Pure-Function Projection & `ephemeral` Rule

`Project(EffectiveProfile, ActivePath)` walks `ActivePath` from root to active leaf:

1. **Compaction Cut**: Locate the **last** `compaction` entry on `ActivePath` (if any), emit its `summary` as the initial context handoff message, and continue strictly from `first_kept_id` onward.
2. **Ephemeral Visibility Rule**: An `observation` with `ephemeral: true` is projected **if and only if no `action` entry appears after it on `ActivePath`**.
3. **Media & CAS Projection**: Unsupported media modalities degrade deterministically according to `EffectiveProfile.Provider.Modalities` without disk reads; externalized `BlobRef` payloads hydrate lazily when needed.
4. **Source Framing**: `user` projects as a standard user turn; `tool` projects `tool_result` blocks directly; any other `source` wraps in `<event source="{source}" ts="{ts}">\n{content}\n</event>`.
5. **Fail-Closed Malformed Tool Arguments**: All 3 provider adapters fail closed if a streamed `tool_use` contains malformed or truncated JSON arguments, surfacing `provider_error` without committing a corrupted `action`.

## 6. Hard Interrupt (`abort`) & Layer 1 LSP-Style Soft Cancel

- **Layer 0 `abort` (During LLM Streaming)**: Cancels the HTTP context, commits `action(stop_reason="aborted")` with any partial blocks streamed so far, emits `turn_end(status="aborted")`, and returns to `Idle`.
- **Layer 1 Cancellation (During Tool Execution)**:
  - For external stateful `resident-jsonl` tools (e.g., PTY, browser, MCP), `ext/runtime` first sends `{"type":"cancel","call_id":"..."}` and waits `cancel_grace_ms` (default 200ms). If the tool acknowledges and cancels the single call, **the resident process and its state remain alive** for subsequent calls.
  - Only if the tool ignores soft cancel past the grace period does `ext/runtime` fall back to process-group termination (`Setpgid` / Job Object).
  - Uncompleted `tool_use` blocks receive synthetic `tool_result(is_error=true)` wrapped in the canonical `<runtime event="aborted" tool="...">` control-plane envelope (see `02-wire-and-trace.md` §4.4).

## 7. Attributability & LLM Training Alignment

Combining OS-agnostic immutable `EffectiveProfile` + `Fork-on-Mutate` + pure projection yields native SFT/RL readiness:
- **Cross-Machine Policy Equivalence**: Because `manifest.json` v3 contains no local binary paths or secrets, `profile_fingerprint` is identical across Linux, macOS, Windows, and cloud clusters.
- **Exact Loss-Mask Boundary**: Entries `<= fork_boundary` are off-policy (`loss_mask = 0`); `action` entries `> fork_boundary` are on-policy (`loss_mask = 1`).
- **Exact Context Reconstruction**: For any `action` entry $a_k$, `Project(profile, PathToRoot(a_k))` reconstructs the exact prompt that produced $a_k$.
