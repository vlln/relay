# Relay v2 Kernel Model & Invariants

**Status**: Draft Specification (v2)  
**Design Goal**: Kolmogorov-minimal, deterministic, white-box attributable Agent execution microkernel.

---

## 1. Core Axioms

Relay v2 is a pure **event-sourced state machine** for a single Agent session. All complexity outside these four axioms is pushed out of the kernel:

1. **Frozen Policy (`EffectiveProfile`)**: A session is bound at creation to one immutable, compiled `EffectiveProfile` identified by a cryptographic `profile_fingerprint` (SHA-256). Model, decoding/reasoning options, system prompt, and tool declarations never mutate within a session. Dynamic changes are performed exclusively via **Fork-on-Mutate**.
2. **Trace as Single Source of Truth (`events.jsonl`)**: Session state lives solely in an append-only event tree (`events.jsonl`). The kernel holds zero durable state outside this file and zero invisible context (no in-memory `RunContext`).
3. **Pure Deterministic Projection**: Every model inference request is a pure function of the frozen profile and the current active path:
   $$\text{ModelRequest} = \text{Project}(\text{EffectiveProfile},\ \text{ActivePath}(\text{events.jsonl}))$$
4. **Mechanism Only (0 Hooks, External Policy)**: The kernel contains **zero** lifecycle hooks, **zero** built-in tools, **zero** MCP clients, and **zero** compaction policy/prompts. Compaction strategy, orchestration, UI, and tool middleware live outside the kernel.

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
| `run` | Idempotent; never returns `busy` | Requests the Worker loop to advance until a **fixed point** (model emits no `tool_use` AND Mailbox is empty). If `Idle`, starts immediately; if `Running`, sets `run_requested = true` so the loop will not go idle while pending work exists. |
| `abort` | Idempotent | Hard-cancels any in-flight LLM stream or executing tool process group, balances the trace (Section 6), and transitions to `Idle`. |
| `checkout` | Allowed only when `Idle` (else `busy`) | Appends a `leaf` entry pointing `active_leaf_id` to `target_id`. Replaces `navigate`, `rewind`, and `edit`. |

*Note*: `fork` is an offline/static trace operation (`relay fork`), not a stateful turn-loop verb.

---

## 4. State Machine, Mailbox & Step Atomicity

The kernel maintains a two-state Worker (`Idle` | `Running`) and an ordered in-memory **Mailbox**.

### 4.1 LLM Wire Atomicity Invariant
In all modern LLM APIs, an `action` containing `tool_use` blocks MUST be immediately followed by an `observation` containing matching `tool_result` blocks. External async events MUST NEVER be committed between `tool_use` and `tool_result`.

### 4.2 Commit & Execution Rules
1. **When `Idle`**:
   - `append` commits directly to `events.jsonl` (appending to `active_leaf_id`) and mirrors the committed entry to egress.
   - `run` transitions `Idle -> Running` and enters the Step loop.
   - `checkout` commits a `leaf` entry and mirrors it to egress.
2. **When `Running` (Step Loop)**:
   - Any incoming `append` is placed in the **Mailbox** (never rejected) and acknowledged with its request `id`.
   - **Step Start (Barrier 1)**: Drain Mailbox in FIFO order and commit all entries atomically to `events.jsonl` (mirrored to egress).
   - **Inference**: Compute `req = Project(EffectiveProfile, ActivePath)` and stream LLM response. Commit `action` to `events.jsonl` (mirrored to egress).
   - **Tool Execution** (if `action` has `tool_use` blocks): Execute tools via `resident-jsonl` processes. Commit `observation(source="tool")` with all `tool_result` blocks to `events.jsonl` (mirrored to egress). Loop back to **Step Start**.
   - **Fixed-Point Check (Barrier 2 — Zero-Drop Guarantee)**: When `action` has **no** `tool_use` blocks, acquire the state lock before transitioning to `Idle`:
     - If Mailbox contains entries AND `run_requested` is true (or any queued entry arrived before quiescence with a pending `run`): drain Mailbox, commit to `events.jsonl`, clear `run_requested`, and **continue the Step loop**.
     - If Mailbox contains entries with `run_requested == false` (passive observations only): drain and commit them after the final `action`, emit `turn_end`, and transition to `Idle`.
     - Otherwise: emit `turn_end` and transition to `Idle`.

**Guarantee**: No `append` is ever silently dropped at a turn boundary, and no external event can ever split a `tool_use` / `tool_result` pair.

---

## 5. Pure-Function Projection & `ephemeral` Rule

`Project(EffectiveProfile, ActivePath)` walks `ActivePath` from root to `active_leaf_id`:

1. **Compaction Cut**: Locate the **last** `compaction` entry on `ActivePath` (if any).
   - Emit its `summary` as the initial context handoff message.
   - Continue walking strictly from `first_kept_id` onward.
2. **Ephemeral Visibility Rule (Zero Hidden State)**:
   - An `observation` with `ephemeral: true` is projected **if and only if no `action` entry appears after it on `ActivePath`**.
   - Once the model produces an `action` after seeing it, all subsequent projections automatically omit it — while it remains permanently in `events.jsonl` for offline audit, replay, and lossless `checkout` rewind.
3. **Source Framing**:
   - `source == "user"` projects directly as a standard user turn.
   - `source == "tool"` projects its `tool_result` blocks directly as tool results.
   - Any other `source` (e.g., `worker:42`, `cron:daily`, `system:branch_summary`) projects wrapped in a deterministic boundary tag:
     `<event source="{source}" ts="{ts}">\n{content}\n</event>`
4. **Provider Conformance & Crash Self-Healing**: Adjacent user-role messages (e.g., multiple batched `append`s or `tool_result` followed by an async `observation`) are coalesced deterministically at the provider wire boundary without altering `events.jsonl`. If an `action` containing `tool_use` blocks is not immediately followed by matching `tool_result` blocks (e.g., after a hard `SIGKILL` crash), `Project()` synthesizes `tool_result(is_error=true, content="interrupted")` purely in projection so subsequent inference remains wire-valid without mutating `events.jsonl`.

---

## 6. Hard Interrupt (`abort`) & Trace Self-Consistency

When `abort` cancels a running Step:
1. **During LLM Streaming**: Cancel the HTTP context and commit an explicit `action(stop_reason="aborted")` containing any partial `text`/`thinking` blocks streamed before cancellation (or empty `content` if aborted before the first token), emit its `trace` frame, then emit `turn_end(status="aborted")` and return to `Idle`.
2. **During Tool Execution**: Terminate the tool's process group (Unix `Setpgid` / Windows Job Object). Because the preceding `action` with `tool_use` is already committed in `events.jsonl`, the kernel **MUST commit a synthetic `observation(source="tool")` containing `tool_result(is_error=true, content="aborted")` for every uncompleted `tool_use_id`** before transitioning to `Idle`.

3. **Provider Errors (e.g., HTTP 429/500, TCP Drop)**: Surface an `error(code="provider_error")` frame and `turn_end(status="error")` **without** committing a failed `action` to `events.jsonl`. `active_leaf_id` remains at the prior `observation`, allowing user space to retry explicitly via `run` without needing `checkout`.

**Invariant**: After any `abort`, provider error, or hard `SIGKILL` crash, `ActivePath` is guaranteed to remain wire-valid for immediate subsequent `run` calls.

---

## 7. Attributability & LLM Training Alignment

Combining immutable `EffectiveProfile` + `Fork-on-Mutate` + pure projection yields native SFT/RL readiness:

- **Policy Homogeneity**: Every `action` generated after `fork_boundary` in a session is guaranteed to come from the exact same `profile_fingerprint` (model, parameters, system prompt, tool schema).
- **Exact Loss-Mask Boundary**:
  - Entries at or before `fork_boundary` (copied from `parent_session`) = **Off-policy context (`loss_mask = 0`)**.
  - `action` entries strictly after `fork_boundary` = **On-policy rollout (`loss_mask = 1`)**.
- **Zero Silent Rewrites**: Cross-provider history sanitization (e.g., stripping incompatible encrypted `thinking` blocks) happens explicitly once at `relay fork` time and is written into the forked prefix — never hidden inside runtime projection.
- **Exact Context Reconstruction**: For any `action` entry $a_k$ in `events.jsonl`, running `Project(profile, PathToRoot(a_k.parent_id))` reconstructs the **exact** prompt that produced $a_k$, including any `ephemeral` observations visible at step $k$.
