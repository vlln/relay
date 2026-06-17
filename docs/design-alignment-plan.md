---
doc_type: plan
title: "Design Alignment Plan"
---

# Design Alignment Plan

This file is the persistent working state for aligning the implementation with
`docs/design/*`. Keep it updated before and after each alignment slice so work
can resume after context compaction without relying on chat history.

## Current Branch

- Branch: `align-design-docs`
- Created from: `main`
- Started after the design documents were consolidated from exploratory code.
- Historical `docs/protocol.md` was removed after the mandatory alignment audit;
  `docs/design/*` is now the design source of truth.

## Operating Rules

- Do not attempt to align the whole design in one context window.
- Work in small, reviewable slices, preferably one design boundary at a time.
- For unsettled design details:
  - if a choice conflicts with relay's philosophy, design it directly for relay;
  - if the choice is conventional or arbitrary, prefer mature conventions from
    `../claude-wiki` (Claude Code) and `../pi-mono` (pi-agent), to reduce user
    cognitive load instead of inventing new shapes.
- Before each slice:
  - read the relevant design document(s);
  - inspect the existing code and tests for that boundary;
  - record the intended change in this file.
- After each slice:
  - update this file with completed work, remaining gaps, and test results;
  - keep unrelated user/local changes untouched;
  - prefer focused commits once the slice is coherent.
- Prefer existing command-line tools: `rg`, `sed`, `go test`, `gofmt`,
  `git diff`, and `apply_patch`.
- Do not create one-off editing scripts repeatedly. If a repeated mechanical
  rewrite is genuinely needed, create one reusable script under `scripts/` with
  a narrow purpose and document its use here.

## Current Worktree State

As of the final verification update:

- Modified:
  - `Dockerfile`
  - `Makefile`
  - `cmd/relay-kernel/main.go`
  - `cmd/relay-kernel/main_test.go`
  - `internal/contracts/contracts_test.go`
  - `internal/contracts/types.go`
  - `internal/profile/loader.go`
  - `internal/profile/loader_test.go`
  - `internal/provider/adapter.go`
  - `internal/provider/adapter_test.go`
  - `internal/session/compaction.go`
  - `internal/session/engine.go`
  - `internal/session/tools.go`
  - `internal/session/workspace.go`
  - `internal/session/engine_test.go`
  - `internal/session/hooks.go`
  - `internal/session/jsonutil.go`
  - `internal/session/fork.go`
  - `internal/session/schema_test.go`
  - `internal/storage/eventlog.go`
  - `internal/storage/eventlog_test.go`
  - `README.md`
  - `docs/design-alignment-plan.md`
  - `internal/ipc/channel.go`
  - `internal/ipc/resident.go`
- Deleted:
  - `docs/protocol.md`
  - `internal/session/orchestrator.go`
- Untracked:
  - `.codex/`
  - `cmd/relay/`
  - `internal/cli/`
  - `internal/ipc/channel_test.go`
  - `internal/ipc/resident_stdio.go`
  - `internal/session/mcp.go`
  - `internal/session/runner.go`
  - `internal/session/workspace_test.go`

Slice 1 profile loading/materialization, the main session/trace layout slice,
resident provider IPC, and several hook-boundary slices have been completed and
tested. Continue from the remaining gaps below rather than restarting from the
top of the plan.

## Alignment Order

1. Profile loading and materialization
   - Design docs:
     - `docs/design/02-agent-profile.md`
     - `docs/design/03-loading-and-materialization.md`
     - `docs/design/09-skill.md`
   - Code areas:
     - `internal/profile`
     - `cmd/relay-kernel`
   - Main goals:
     - resolve profiles through project/user/system search paths;
     - support directory and single-file authoring forms;
     - make metadata parsing tolerant of unknown fields but strict for known
       fields with invalid types;
     - materialize a deterministic effective profile;
     - validate required model configuration;
     - clarify and then implement the new skill-reference model instead of the
       old in-profile `skills/` directory model;
     - compile component declarations by runtime kind rather than copying
       component directories unchanged, if this is still the intended runtime
       shape.

2. Session and trace
   - Design docs:
     - `docs/design/04-session-and-trace.md`
     - `docs/design/13-compaction.md`
   - Code areas:
     - `internal/session`
     - `internal/storage`
     - `internal/compaction`
   - Main goals:
     - verify event log as the source of truth;
     - align branch/fork/rewind semantics;
     - align compaction events and prompt-file handling.
   - Progress:
     - Introduced new-session physical layout pieces from
       `04-session-and-trace.md`: root `session.json`, root `events.jsonl`,
       `private/`, and `shared/`.
     - Kept compatibility with legacy `kernel/session-layout.json` and
       `kernel/events.jsonl` sessions.
     - Updated session creation/resume checks and fork tests for root
       `events.jsonl`.
     - Added workspace tests for new layout creation and legacy layout resume.
     - Routed tool runtime kernel/runtime/artifact storage through
       `private/<component>/tools/<runtime>/...` using materialized component
       provenance, with runtime-name fallback for legacy profiles.
     - Added `RELAY_TOOL_COMPONENT_NAME` for tool runtime processes.
     - Added metadata-first profile binding for resumed v2 sessions:
       `NewWorkspace("", sessionDir)` now reads `session.json.effectiveProfile`,
       points runtime profile paths at that effective profile, and can resume
       without a `session/profile` symlink.
     - Kept legacy `kernel/session-layout.json` + `session/profile` resume
       compatibility, including legacy `kernel/events.jsonl`.
     - Moved provider IPC diagnostics out of a session-root `provider/`
       runtime directory. Provider remains deployment infrastructure, not an
       agent component; its raw stream/retry diagnostics now live under the
       kernel diagnostic area as `kernel/provider-stream.jsonl`, and stderr
       trace output uses `kernel/provider.err.log`.
     - Moved `kernel.log` to the session root to match the documented physical
       layout, while retaining the internal `kernel/` directory only for
       compatibility and discardable kernel diagnostics.
     - Added a resident stdio IPC supervisor and changed `GatewayProvider` to
       start the provider gateway once during engine initialization, then reuse
       the same JSONL channel for `generate` and `model_metadata` calls.
     - Added provider lifecycle cleanup through `KernelEngine.Close()`.
     - Provider context cancellation now stops the resident provider gateway so
       an in-flight read is interrupted and the JSONL channel is not reused in
       an ambiguous state.
   - Mandatory gaps:
     - None currently known. New sessions write only `effectiveProfileHash` in
       `session.json`; `effectiveProfile` path is read only as an older-
       metadata compatibility fallback. Provider calls are serialized on one
       resident channel as required by the resident IPC contract.

3. Execution loop
   - Design docs:
     - `docs/design/05-execution-loop.md`
     - `docs/design/11-kernel-io.md`
   - Code areas:
     - `internal/session/engine.go`
     - `internal/runtime`
     - `cmd/relay-kernel`
   - Main goals:
     - separate caller ingress/egress concerns from kernel loop concerns;
     - verify worker/operator behavior against the documented loop.
   - Progress:
     - Added `UserPromptSubmit` hook invocation before user prompts are appended
       to the event log and before provider context projection.
     - Supported hook prompt rewrite via `updatedPrompt`, prompt blocking via
       `decision: "block"`, and additional context injection via
       `hookSpecificOutput.additionalContext`.
     - Added hook slot alias lookup so compiled/runtime hooks can use the
       documented `UserPromptSubmit` slot while older snake_case slots continue
       to work.
     - Tightened `abort` ingress behavior in the full-duplex worker loop:
       abort frames with request ids now get correlated `abort` and `ready`
       egress, and an abort arriving immediately after a prompt waits briefly
       for the turn runner to enter its cancellable state before reporting
       whether it cancelled the active turn. Active abort persists the
       assistant `aborted` failure message through the normal turn path.
     - Completed the remaining abort/steer/teardown audit against
       `05-execution-loop.md`, `11-kernel-io.md`, and `14-cli.md`: explicit
       `abort` is the cancellation ingress and records the interrupted turn;
       active-turn `steer` appends a first-class user message and cancels only
       the current provider/tool step so the same turn continues; in-flight
       `history` can respond before turn `result`; stdin EOF waits for an
       active turn result, which is required by single-turn `print`/
       `stream-json` caller semantics and is not an implicit abort.
   - Mandatory gaps:
     - Hook naming, input envelope, output schema, order layering, matcher
       validation, and failure semantics have been covered by the dedicated
       hook boundary slices recorded under section 5. Keep future execution-loop
       work focused on loop timing/cancellation semantics rather than
       re-opening already aligned hook schema items.
     - No immediate execution-loop cancellation or teardown gap is known after
       the completion audit.

4. Provider boundary
   - Design doc:
     - `docs/design/06-provider.md`
   - Code areas:
     - `internal/provider`
     - `internal/contracts`
   - Main goals:
     - keep provider wire formats outside the kernel;
     - ensure model aliases/options remain agent-facing contracts.
   - Progress:
     - Provider gateway is now a resident deployment-level IPC process rather
       than an agent-declared component, with diagnostics under kernel-owned
       diagnostic files rather than component runtime storage.
     - Provider requests are built from the neutral contract: system prompt,
       projected trajectory messages, neutral tool definitions, model alias,
       and behavior options.
     - Runtime model/configuration changes are projected from trajectory events
       before building provider requests, preserving model alias/options as
       agent-facing data.
     - Tool definitions crossing the provider boundary are normalized to the
       neutral `parameters` JSON Schema field. Legacy `input_schema` remains
       accepted as an authoring/runtime compatibility input, but it is not
       emitted in provider requests.
     - Removed `sessionId` from agent-facing `ModelOptions` and README examples
       so provider requests do not carry session identifiers. Legacy JSON
       containing `sessionId` is ignored by unmarshalling rather than crossing
       the provider boundary.
     - Removed `providerOptions` from agent-facing `ModelOptions` and
       compaction model options. Provider endpoint/credential/wire escape
       hatches now stay out of `model.json`, trajectory option events, and
       neutral provider requests; legacy JSON containing `providerOptions` is
       ignored by unmarshalling.
     - Clarified provider stream constants and request/message comments as
       relay's neutral content-block stream grammar. The current wire strings
       remain stable for provider compatibility, but the contract wording no
       longer attributes the grammar to a vendor API.
     - Completed a provider-boundary audit against `06-provider.md`: gateway
       launch config is deployment-level `providerGateway`; provider requests
       contain only system prompt, projected context, neutral tools, model
       alias, and documented behavior options; tools are emitted as
       `parameters` only; session ids and provider-specific option channels do
       not cross the kernel/provider boundary; metadata and generate share the
       resident provider channel; provider cancellation stops the resident
       channel before reuse.
   - Mandatory gaps:
     - No immediate provider-boundary gap is known after the completion audit.
       The provider gateway's own alias/config and stream implementation should
       be audited separately if/when that code lives in this repository.

5. Tool, hook, and IPC boundaries
   - Design docs:
     - `docs/design/07-tool.md`
     - `docs/design/08-hook.md`
     - `docs/design/10-ipc.md`
   - Code areas:
     - `internal/session/tools.go`
     - `internal/session/hooks.go`
     - `internal/ipc`
     - `internal/contracts`
   - Main goals:
     - align tool runtime declarations and invocation lifecycle;
     - align hook slots, ordering, and mutation/error semantics;
     - keep JSONL IPC contracts stable and minimal.
   - Progress:
     - IPC JSONL channel now raises the scanner frame limit above Go's 64 KiB
       default, so larger provider/tool/hook frames remain valid one-line JSONL
       frames instead of failing at the transport substrate.
     - Added IPC channel tests for large JSONL frame receipt and malformed
       frame rejection.
     - Tool runtime declarations now normalize legacy `input_schema` into the
       neutral `parameters` field at load time. The compatibility spelling is
       still accepted for old profiles, but the kernel/provider-facing tool
       capability surface uses the documented `parameters` shape.
     - Fixed resident tool runtime fd handoff: `RELAY_TOOL_RUNTIME_FD` now
       points to the child's actual `ExtraFiles` descriptor (`3`) rather than
       the parent's socket fd number.
     - Tool runtime protocol failures now record an error observation in the
       tool history store and stop the resident runtime when the single JSONL
       channel may be out of sync, preventing late frames from a failed call
       contaminating later calls.
     - Added a resident-runtime regression test proving a protocol violation
       (`delta` before `start`) returns an error, records it, and tears down the
       runtime channel.
     - Tool call timeouts and detected post-start runtime crashes now follow
       the same failure-containment rule: the failure is recorded as an error
       observation, the resident runtime is stopped, and the stale JSONL channel
       is cleared so later calls cannot reuse a dead or ambiguous connection.
     - Hook matcher validation now follows the MCP distinction from
       `07-tool.md`/`03-loading-and-materialization.md`: native tool matchers
       must reference compiled native tools, while `mcp__<server>__<tool>`
       matchers validate only the declared MCP server name because concrete MCP
       tools are discovered at runtime.
     - Added hook `order` parsing and deterministic runtime ordering by
       `(order, name)`.
     - Added `matcher` parsing for `PreToolUse`/`PostToolUse` and runtime
       filtering by tool name, while rejecting matcher on other slots.
     - Added documented `hookSpecificOutput` handling for `PreToolUse`
       (`permissionDecision`, `permissionDecisionReason`, `updatedInput`) and
       `PostToolUse` (`updatedToolResponse`, `isError`), with existing legacy
       fields still accepted.
     - Added documented flat hook input fields for `PreToolUse` and
       `PostToolUse` while retaining existing compatibility fields.
     - Added profile-materialization validation for `PreToolUse`/`PostToolUse`
       `matcher` declarations against compiled tool names, so references to
       unknown tools fail before runtime.
     - Added `PreCompact` hook discovery and invocation before automatic
       compaction. The hook receives `messages_to_summarize`, `first_kept_id`,
       `tokens_before`, `previous_summary`, and can adjust `reserveTokens`,
       `keepRecentTokens`, override `summaryPrompt`, or provide a complete
       `summary` that bypasses provider summarization.
     - Added `SessionStart` and `SessionEnd` hook discovery/invocation.
       `SessionStart` can inject `hookSpecificOutput.additionalContext` into
       the current run's provider context without appending it to the event log;
       `SessionEnd` runs during engine close and ignores output.
     - Switched internal hook slot constants to documented-style names
       (`PreToolUse`, `PostToolUse`, `Stop`, etc.) while retaining legacy
       snake_case aliases when reading existing `hooks.json` files.
     - Removed the non-documented `PreProvider` runtime hook surface and added
       profile-materialization validation that rejects unsupported hook slots
       such as legacy `pre_provider`.
     - Implemented same-order hook layering: hooks with the same `order` now
       receive the same layer input, their outputs are merged as one layer, and
       data rewrite conflicts in the same layer fail explicitly instead of being
       resolved by incidental name order.
     - Added same-order hook merge tests for merging distinct
       `hookSpecificOutput` fields, rejecting same-layer rewrite conflicts, and
       allowing later `order` layers to override earlier rewrites.
     - Implemented same-order decision/context merge semantics from
       `08-hook.md`: `permissionDecision` is reduced by strictness
       (`deny > ask > allow`), `continue:false` wins within a layer, and
       same-order `additionalContext` is concatenated by hook name.
     - Aligned the `Stop` hook input envelope with documented fields
       (`hook_event_name`, `cwd`, `stop_hook_active`,
       `last_assistant_text`) while preserving legacy fields, and wired
       `decision:"block"` to force the loop to continue.
     - Removed the historical kernel-owned tool approval surface to align with
       `07-tool.md`: `approval` is no longer part of `ToolDefinition` or
       `tools.json`, the kernel no longer emits/consumes `tool_approval`
       ingress/egress frames, and approval events are no longer a runtime event
       log primitive.
     - Added end-to-end tests that `PreToolUse`
       `permissionDecision:"deny"` prevents execution and that tools execute
       directly when no hook blocks them.
     - Changed same-order hook layers from serial invocation to concurrent
       invocation, while preserving deterministic merge order by hook name.
     - Added a concurrency regression test for same-order hook layers.
     - Implemented `PreCompact` `handoffTemplate` without transient-only
       restore risk: hook output is persisted on the compaction event details,
       and context projection prefers the persisted template over the default
       handoff template.
     - Added tests proving persisted compaction handoff templates affect
       `MessagesForContext()` after restore/projection and that
       `PreCompact` hook output records the template.
     - Fixed hook failure recording for `onFail:"ignore"`: advisory hook
       failures now return an aggregated error, calling sites record it to the
       kernel log/trace, and successful hook outputs from the same layer still
       apply.
     - Added tests proving ignored hook failures are surfaced while successful
       same-layer outputs are preserved.
     - Tool call context cancellation now stops the resident tool runtime and
       clears its channel instead of leaving a blocked read goroutine attached
       to a reusable JSONL channel.
     - Added a minimal stdio MCP adapter for `mcps.json`: the session tool
       registry now starts declared stdio MCP servers, performs the MCP
       `initialize`/`notifications/initialized` handshake, discovers tools via
       `tools/list`, exposes them as `mcp__<server>__<tool>`, and dispatches
       calls through `tools/call` into the same `SessionToolResult` contract as
       native tools.
     - MCP stream/history/runtime diagnostics now live under
       `private/<component>/mcps/<server>/...`, preserving component-private
       storage provenance for MCP components.
     - Added a fake stdio MCP server regression test covering handshake,
       discovery, call dispatch, parameter normalization from `inputSchema`,
       and history recording.
     - Split MCP declaration normalization from generic process normalization:
       `mcps.json` now preserves the documented Claude Code-style `http` and
       `sse` declaration shapes with `url`/`headers` instead of incorrectly
       requiring a local `command` at materialization time. `stdio` declarations
       still use the shared command/cwd/env normalization path.
     - Added basic network MCP runtime support for `http`/`sse` declarations.
       The adapter uses MCP Streamable HTTP-style POST requests with
       `Accept: application/json, text/event-stream`, handles the
       `initialize`/`notifications/initialized` lifecycle, preserves
       configured headers, tracks `Mcp-Session-Id`, accepts JSON responses and
       request-scoped SSE responses, discovers tools via `tools/list`, and
       dispatches `tools/call` through the same `SessionToolResult` contract as
       stdio MCP tools.
     - Added Streamable HTTP MCP session shutdown: when a network MCP server
       provides `Mcp-Session-Id`, registry close now sends `DELETE` with the
       configured headers and session id, and close errors are surfaced from
       `SessionToolRegistry.Close()` instead of being silently discarded.
     - Refined `SessionStart` injected run context so it remains transient but
       no longer masquerades as a plain user message. It is now prepended to
       provider requests as a user-role structured content block:
       `{type:"run_context", source:"SessionStart", content:"..."}`. This
       keeps the provider transcript shape compatible while making the injected
       context distinguishable from persisted user-authored messages.
     - Made `permissionDecision:"ask"` explicit as a non-blocking advisory
       hook result inside the kernel. Same-order hook merge still ranks
       `ask` above `allow` as documented, but only `deny` blocks tool
       execution; any human approval flow must be implemented by a
       `PreToolUse` hook and caller-facing contract rather than resurrecting
       kernel-owned tool approval state.
   - Mandatory gaps:
     - None currently known.
   - Non-blocking follow-up:
     - MCP network transport support is intentionally minimal: it covers
       request/response Streamable HTTP, request-scoped SSE responses, and
       DELETE session shutdown, but does not yet implement optional long-lived
       GET listening, resumability, or compatibility fallback for older pre-
       Streamable HTTP server variants.

6. CLI as thin caller
   - Design doc:
     - `docs/design/14-cli.md`
   - Code areas:
     - `cmd/relay`
     - `cmd/relay-kernel`
     - `internal/cli`
   - Main goals:
     - keep CLI responsible for flags, mode selection, and session lifecycle;
     - avoid embedding agent identity or orchestration logic in the CLI.
   - Progress:
     - Added documented `--session` as an alias for the existing
       `--session-id`.
     - Added documented session selector prefix matching for `--session` and
       `--fork`: exact IDs still win, a unique existing prefix resolves to the
       full session ID, ambiguous prefixes fail clearly, and missing selectors
       remain available for `--agent --session <new-id>` creation.
     - Added documented `--mode` mapping for `interactive`, `print`,
       `stream-json`, and `rpc` on top of the existing worker/print execution
       paths.
     - Added `--continue` / `-c` latest-session selection using session
       metadata/event-log mtimes under the sessions root.
     - Added `--name` support by appending a `session_info` event during
       startup.
     - Switched CLI flag parsing to a per-run `FlagSet`, making `run()`
       reentrant in tests and keeping flag parsing as caller-side state.
     - Added tests for `--session` alias session creation and latest-session
       discovery.
     - Exported the session fork operation and wired CLI `--fork <session>` to
       create a fork from the source session's active leaf before continuing on
       the new forked session.
     - Added a CLI `--fork` test that proves fork creation happens before
       provider initialization.
     - Added `--no-session` temporary session support using a temp session
       directory removed on exit, with validation that it cannot be combined
       with resume/continue/fork session selection.
     - Added `--resume` / `-r` as latest-session aliases. In the current
       non-interactive kernel entrypoint, this behaves like `--continue` by
       selecting the most recent session directly.
     - Confirmed the documented `--resume` lifecycle branch is covered by the
       direct-latest behavior allowed in `14-cli.md` ("list for selection, or
       directly resume the latest"). CLI parsing supports `-r` and `-c`, and
       kernel-side `--resume`/`--continue` both resolve the latest session.
     - Updated `README.md` to remove stale exploratory implementation shapes:
       old component-local runtime examples, `pre_provider`, tool `approval`,
       `TurnOrchestrator`, old `session/profile` layout, and outdated CLI
       examples. The README now explicitly marks the current binary as a
       temporary combined CLI/kernel entrypoint pending the process-boundary
       split from `14-cli.md`.
     - Introduced `cmd/relay` as the thin caller entrypoint. It parses CLI
       flags, launches `relay-kernel --mode rpc` as a subprocess, sends prompt
       ingress as JSONL, and renders egress for `interactive`, `print`,
       `stream-json`, and `rpc` modes.
     - Added reusable `internal/cli` implementation and tests for flag parsing,
       kernel argument construction, print/interactive rendering, prompt ingress
       serialization, and an end-to-end fake-kernel subprocess path.
     - Updated `Makefile`, `Dockerfile`, and `README.md` so the public runtime
       entrypoint is `relay` while `relay-kernel` remains the kernel subprocess.
     - Slimmed `cmd/relay-kernel` into a JSONL kernel process entrypoint:
       public CLI modes (`interactive`, `print`, `stream-json`) and positional
       prompts now belong to `cmd/relay`; `relay-kernel` accepts only
       `--mode rpc`, session/profile selection flags, and JSONL ingress on
       stdin, emitting JSONL egress on stdout.
     - Began aligning the JSONL frame vocabulary with `11-kernel-io.md`:
       `prompt` is now the documented drive frame used by `cmd/relay`, `history`
       is accepted as the documented query frame, and legacy `ingress`/`replay`
       remain compatibility aliases.
     - Added `id` to `IngressEvent` and request-id echoing on prompt `result`,
       query/control `ready`, `history_batch`, `history_batch_end`, `tree`,
       `fork`, and error responses so caller-side correlation can start relying
       on the documented `id` field.
     - Added the documented `configure` ingress frame. It reduces to the
       existing definition-change event primitives by appending
       `model_change` when `model` is present and `model_options_change` when
       `options` is present, with request-id echoing on emitted events and
       `ready`. Legacy `model_change` and `model_options_change` ingress frames
       remain compatibility aliases.
     - Added the documented `steer` frame to the wire vocabulary and introduced
       `busy` egress events. Prompts received while a turn is already marked
       running are rejected with `busy`; `steer` against an idle kernel is
       rejected with `busy` instead of falling through as an unknown frame.
     - Refactored `RunStdinWorkerLoopJSON` into a full-duplex worker loop:
       stdin JSONL ingress is read on a dedicated goroutine, prompt turns run on
       a separate goroutine, and egress emission is serialized through a locked
       sink so query/control responses can interleave with turn output without
       corrupting JSONL writes.
     - Added event-log locking around append and projection paths so in-flight
       queries such as `history` and `tree` can safely read while a turn is
       appending events.
     - Added a regression test proving `history` can respond while the provider
       is blocked in an active turn, before that turn's `result` is emitted.
     - Implemented true active-turn `steer`: the kernel appends the steer
       content as a first-class user message event on the active path, mirrors
       that trajectory event to egress, cancels the currently blocked provider
       or tool step, and keeps the same turn running so the next provider
       request is rebuilt from the updated trajectory.
     - Added a regression test proving `steer` emits its user message before
       the prompt turn result and that the retried provider request observes the
       injected user message.
     - Tightened request-id correlation for trajectory mirror events emitted by
       control frames: `session_info`, `model_change`, `model_options_change`,
       `rewind`, `edit`, and `steer` now attach the caller request id only to
       the egress clone, not to the persisted event-log entry.
     - Added regression tests proving request-id echoing on persisted trajectory
       mirrors does not leak wire correlation ids into the trajectory source of
       truth.
     - Added the documented `navigate` ingress frame. It directly moves the
       active leaf to `targetId`/`entryId`, mirrors the resulting leaf event and
       updated tree with request-id correlation, and keeps `rewind`'s distinct
       "return to before a user message" semantics intact.
     - Added a minimal interactive CLI steer affordance: in `relay --mode
       interactive`, input lines beginning with `/steer ` are serialized as
       documented `steer` ingress frames, while ordinary lines remain `prompt`
       frames. This gives the thin CLI a caller-side path to the kernel's
       active-turn steer contract without adding agent logic to the CLI.
   - Mandatory gaps:
     - None currently known.
   - Non-blocking follow-up:
     - `cmd/relay` drives the kernel over the existing JSONL rpc mode, but its
       interactive mode is still stdin-line driven and does not yet implement a
       richer terminal REPL/TUI around mid-turn steer.
     - Kernel I/O busy/error shapes may still be refined later, but the
       documented frame vocabulary and primary full-duplex semantics are now
       represented.
     - `--resume` currently uses the documented direct-latest behavior rather
       than an interactive selection UI; a richer selector remains a CLI UX
       enhancement, not a blocking design-alignment gap.

7. Orchestration boundary
   - Design doc:
     - `docs/design/12-orchestration-boundary.md`
   - Main goal:
     - remove or rename implementation concepts that imply multi-agent
       orchestration inside the kernel, unless they are only caller-facing
       helpers.
   - Progress:
     - Renamed the internal single-turn execution object from
       `TurnOrchestrator`/`Orchestrator` to `TurnRunner`/`Runner` and moved the
       file from `internal/session/orchestrator.go` to
       `internal/session/runner.go`.
     - Updated comments to describe turn execution rather than orchestration.
     - Completed an orchestration-boundary audit against
       `12-orchestration-boundary.md`: code and public docs no longer expose
       kernel-level multi-agent, sub-agent, delegate, or task orchestration
       concepts. Remaining `Runner` names refer either to the single-turn
       session runner or the thin CLI process runner, not multi-agent
       orchestration.
   - Mandatory gaps:
     - No immediate orchestration-boundary gap is known after the completion
       audit.

## Slice 1: Profile Loading and Materialization

Status: completed.

Observed gaps:

- Existing loader originally resolved only one `agentsRoot`.
- Existing loader discovered skills from an in-profile `skills/` directory,
  while the new design says profiles declare skill references and skill bodies
  live in a centralized store.
- Existing loader copied `components/<name>/` directories into the effective
  profile rather than compiling declarations by kind.
- Existing metadata parsing rejected unknown fields, while the new design says
  unknown fields should be ignored.

Completed in this slice:

- Added `profile.SearchPath`.
- Added `profile.MaterializeEffectiveProfileFromSearchPath`.
- Added `profile.DefaultSearchPath(cwd, relayHome)`.
- Wired `cmd/relay-kernel` to use the default search path.
- Changed `agent.json` and single-file frontmatter parsing to ignore unknown
  metadata fields.
- Changed project profile search to use only the nearest `.relay/agents/`
  scope, then user scope, then system scope.
- Added tests for nearest project scope, search-path precedence, cross-layer
  `extends`, metadata tolerance, and strict validation for known metadata fields.
- Added `profile.ScopeSearchPath` so agent roots and skill-store roots can be
  resolved independently.
- Wired `cmd/relay-kernel` to materialize from scope-aware search paths.
- Replaced profile-local skill discovery with declared `skills` references in
  `agent.json` and single-file frontmatter.
- Resolved skill references from project/user/system skill stores, with explicit
  `path` bypass support.
- Implemented skill inheritance override by reference name.
- Implemented `preload: true` by injecting the referenced `SKILL.md` content
  into the compiled system prompt.
- Added single-file frontmatter `model` normalization to temporary `model.json`;
  directory profiles still require a real `model.json`.
- Added tests for centralized skill store resolution, store precedence,
  explicit path, inheritance override, preload, single-file skill references,
  and the distinction between directory `agent.json` and single-file
  frontmatter `model`.
- Replaced effective-profile component directory copying with root-level
  compiled `tools.json`, `hooks.json`, and `mcps.json`.
- Added `components.json` to record participating component names and source
  paths for later component-private runtime storage.
- Normalized explicit relative `command` and `cwd` paths against their source
  component directory during materialization.
- Added compile-time duplicate detection for tool runtime names, hook names
  within a slot, and MCP server names.
- Updated session runtime discovery to prefer root-level compiled `tools.json`
  and `hooks.json`, with legacy component-directory fallback for old profiles.
- Added tests for component compilation, provenance recording, path
  normalization, duplicate declaration rejection, and root-level session
  consumption.

Test results:

- `go test ./internal/profile` passed.
- `go test ./cmd/relay-kernel` passed.
- `go test ./internal/profile ./cmd/relay-kernel ./internal/provider ./internal/session` passed.
- `go test ./cmd/relay-kernel ./internal/profile ./internal/session ./internal/provider ./internal/contracts` passed.
- `go test ./...` passed.

Slice 2 test results:

- `go test ./internal/session ./cmd/relay-kernel` passed.
- `go test ./...` passed.
- After component-private tool storage: `go test ./internal/session` passed.
- After component-private tool storage: `go test ./...` passed.
- After metadata-first profile binding: `go test ./internal/session ./cmd/relay-kernel` passed.
- After metadata-first profile binding: `go test ./...` passed.
- After provider diagnostics relocation: `go test ./internal/session ./internal/provider ./cmd/relay-kernel` passed.
- After provider diagnostics relocation: `go test ./...` passed.
- After resident provider gateway: `go test ./internal/provider` passed.
- After resident provider gateway: `go test ./internal/ipc` passed.
- After resident provider gateway: `go test ./internal/session ./cmd/relay-kernel` passed.
- After resident provider gateway: `go test ./...` passed.
- After `UserPromptSubmit` hook wiring: `go test ./internal/session` passed.
- After `UserPromptSubmit` hook wiring: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session` passed.
- After `UserPromptSubmit` hook wiring: `go test ./...` passed.
- After hook order/matcher slice: `go test ./internal/session` passed.
- After hook order/matcher slice: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session` passed.
- After hook order/matcher slice: `go test ./...` passed.
- After compile-time hook matcher validation: `go test ./internal/profile` passed.
- After compile-time hook matcher validation: `go test ./internal/session` passed.
- After compile-time hook matcher validation: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session` passed.
- After compile-time hook matcher validation: `go test ./...` passed.
- After `PreCompact` hook slice: `go test ./internal/session` passed.
- After `PreCompact` hook slice: `go test ./internal/storage` passed.
- After `PreCompact` hook slice: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After `PreCompact` hook slice: `go test ./...` passed.
- After `SessionStart`/`SessionEnd` hook slice: `go test ./internal/session` passed.
- After `SessionStart`/`SessionEnd` hook slice: `go test ./internal/provider` passed.
- After `SessionStart`/`SessionEnd` hook slice: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After `SessionStart`/`SessionEnd` hook slice: `go test ./...` passed.
- After hook slot constant alignment: `go test ./internal/session` passed.
- After hook slot constant alignment: `go test ./internal/profile` passed.
- After hook slot constant alignment: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After hook slot constant alignment: `go test ./...` passed.
- After removing `PreProvider`: `go test ./internal/session` passed.
- After removing `PreProvider`: `go test ./internal/profile` passed.
- After removing `PreProvider`: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After removing `PreProvider`: `go test ./...` passed.
- After same-order hook layer merge/conflict detection: `go test ./internal/session` passed.
- After same-order hook layer merge/conflict detection: `go test ./internal/profile` passed.
- After same-order hook layer merge/conflict detection: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After same-order hook layer merge/conflict detection: `go test ./...` passed.
- After hook decision/context merge and `Stop` payload alignment: `go test ./internal/session` passed.
- After hook decision/context merge and `Stop` payload alignment: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After hook decision/context merge and `Stop` payload alignment: `go test ./...` passed.
- After removing kernel-owned tool approval: `go test ./internal/contracts ./internal/session ./internal/storage` passed.
- After removing kernel-owned tool approval: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After removing kernel-owned tool approval: `go test ./...` passed.
- After concurrent same-order hook invocation: `go test ./internal/session` passed.
- After concurrent same-order hook invocation: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After concurrent same-order hook invocation: `go test ./...` passed.
- After persistent `PreCompact.handoffTemplate`: `go test ./internal/session ./internal/storage` passed.
- After persistent `PreCompact.handoffTemplate`: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After persistent `PreCompact.handoffTemplate`: `go test ./...` passed.
- After advisory hook failure recording: `go test ./internal/session` passed.
- After advisory hook failure recording: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After advisory hook failure recording: `go test ./...` passed.
- After CLI flag/mode alias alignment: `go test ./cmd/relay-kernel` passed.
- After CLI flag/mode alias alignment: `go test ./cmd/relay-kernel ./internal/profile ./internal/session` passed.
- After CLI flag/mode alias alignment: `go test ./...` passed.
- After session selector prefix matching: `go test ./cmd/relay-kernel -run 'TestResolveSessionID|TestSessionIDCreatesMissingSessionWhenAgentProvided|TestResumeFlagUsesLatestSession|TestForkFlagCreatesForkedSessionBeforeProviderInit'` passed.
- After session selector prefix matching: `go test ./...` passed.
- After CLI `--fork` lifecycle alignment: `go test ./cmd/relay-kernel` passed.
- After CLI `--fork` lifecycle alignment: `go test ./cmd/relay-kernel ./internal/session` passed.
- After CLI `--fork` lifecycle alignment: `go test ./...` passed.
- After CLI `--no-session` and `--resume` aliases: `go test ./cmd/relay-kernel` passed.
- After CLI `--no-session` and `--resume` aliases: `go test ./cmd/relay-kernel ./internal/session` passed.
- After CLI `--no-session` and `--resume` aliases: `go test ./...` passed.
- After resume/continue direct-latest coverage: `go test ./internal/cli ./cmd/relay-kernel -run 'TestParseOptionsSupportsResumeAndContinueShorthands|TestResumeFlagUsesLatestSession|TestContinueFlagUsesLatestSession|TestKernelArgsUseRPCModeAndForwardSelectionFlags'` passed.
- After resume/continue direct-latest coverage: `go test ./...` passed.
- After execution-loop/hook stale-gap plan cleanup: `go test ./...` passed.
- After orchestration-boundary runner rename: `go test ./internal/session` passed.
- After orchestration-boundary runner rename: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After orchestration-boundary runner rename: `go test ./...` passed.
- After removing new-session `profile` symlink creation: `go test ./internal/session` passed.
- After removing new-session `profile` symlink creation: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After removing new-session `profile` symlink creation: `go test ./...` passed.
- After effective-profile hash lookup: `go test ./internal/session` passed.
- After effective-profile hash lookup: `go test ./cmd/relay-kernel ./internal/profile ./internal/session ./internal/storage` passed.
- After effective-profile hash lookup: `go test ./...` passed.
- After provider/tool cancellation cleanup: `go test ./internal/session ./internal/provider` passed.
- After provider/tool cancellation cleanup: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After provider/tool cancellation cleanup: `go test ./...` passed.
- After hash-only cache-backed session metadata: `go test ./internal/session ./cmd/relay-kernel` passed.
- After hash-only cache-backed session metadata: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After hash-only cache-backed session metadata: `go test ./...` passed.
- After removing new-metadata `effectiveProfile` path fallback: `go test ./internal/session ./cmd/relay-kernel` passed.
- After removing new-metadata `effectiveProfile` path fallback: `go test ./cmd/relay-kernel ./internal/profile ./internal/provider ./internal/session ./internal/storage` passed.
- After removing new-metadata `effectiveProfile` path fallback: `go test ./...` passed.
- After introducing `cmd/relay` thin CLI: `go test ./internal/cli ./cmd/relay ./cmd/relay-kernel` passed.
- After introducing `cmd/relay` thin CLI: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- After introducing `cmd/relay` thin CLI: `go test ./...` passed.
- After slimming `relay-kernel` to JSONL rpc mode: `go test ./cmd/relay-kernel` passed.
- After slimming `relay-kernel` to JSONL rpc mode: `go test ./internal/cli ./cmd/relay` passed.
- After slimming `relay-kernel` to JSONL rpc mode: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- After slimming `relay-kernel` to JSONL rpc mode: `go test ./...` passed.
- After prompt/history frame and request-id correlation slice: `go test ./internal/session ./internal/cli ./cmd/relay-kernel` passed.
- After prompt/history frame and request-id correlation slice: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- After prompt/history frame and request-id correlation slice: `go test ./...` passed.
- After unified `configure` ingress frame slice: `go test ./internal/session ./internal/cli ./cmd/relay-kernel` passed.
- After unified `configure` ingress frame slice: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- After unified `configure` ingress frame slice: `go test ./...` passed.
- After steer vocabulary and busy egress slice: `go test ./internal/session ./internal/cli ./cmd/relay-kernel` passed.
- After steer vocabulary and busy egress slice: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- After steer vocabulary and busy egress slice: `go test ./...` passed.
- After full-duplex JSON worker loop slice: `go test ./internal/session ./internal/storage` passed.
- After full-duplex JSON worker loop slice: `go test -race ./internal/session -run TestRunStdinWorkerLoopJSONRespondsToHistoryWhileTurnRuns` passed.
- After full-duplex JSON worker loop slice: `go test ./...` passed.
- After abort ingress cancellation race slice: `go test ./internal/session -run 'TestAbortIngressEmitsAbortEvent|TestRunStdinWorkerLoopJSONAbortCancelsActiveTurn|TestSteerWithoutRunningTurnEmitsBusy'` passed.
- After abort ingress cancellation race slice: `go test ./...` passed.
- After active-turn steer injection slice: `go test ./internal/session -run 'TestRunStdinWorkerLoopJSONSteerAppendsMessageAndContinuesTurn|TestSteerWithoutRunningTurnEmitsBusy|TestPromptWhileRunnerIsRunningEmitsBusy|TestRunStdinWorkerLoopJSONRespondsToHistoryWhileTurnRuns'` passed.
- After active-turn steer injection slice: `go test -race ./internal/session -run TestRunStdinWorkerLoopJSONSteerAppendsMessageAndContinuesTurn` passed.
- After active-turn steer injection slice: `go test ./internal/session ./internal/storage ./cmd/relay-kernel ./internal/cli` passed.
- After provider-boundary completion audit and removing `providerOptions`: `go test ./internal/provider ./internal/contracts ./internal/storage ./internal/session` passed.
- After provider-boundary completion audit and removing `providerOptions`: `go test ./...` passed.
- After orchestration-boundary completion audit: no code changes were needed beyond `docs/design-alignment-plan.md`; latest `go test ./...` remained passed.
- After execution-loop abort/steer/teardown audit: `go test ./internal/session -run 'TestRunStdinWorkerLoopJSONAbortCancelsActiveTurn|TestRunStdinWorkerLoopJSONSteerAppendsMessageAndContinuesTurn|TestRunStdinWorkerLoopJSONRespondsToHistoryWhileTurnRuns|TestSteerWithoutRunningTurnEmitsBusy|TestPromptWhileRunnerIsRunningEmitsBusy'` passed.
- After execution-loop abort/steer/teardown audit: `go test ./...` passed.
- Final verification after deleting historical `docs/protocol.md`: `go test ./...` passed.
- Final verification after deleting historical `docs/protocol.md`: `go build -o /tmp/relay ./cmd/relay && go build -o /tmp/relay-kernel ./cmd/relay-kernel` passed.
- Final stale-reference search found no active README/design/code dependency on
  `docs/protocol.md`. Remaining matches for historical names such as
  `tool_approval`, `pre_provider`, `sessionId`, and `providerOptions` are
  negative regression tests or this plan's audit record.
- After active-turn steer injection slice: `go test ./...` passed.
- After trajectory mirror request-id slice: `go test ./internal/session -run 'TestRunStdinWorkerLoopJSONSessionInfo|TestRunStdinWorkerLoopJSONTrajectoryMirrorIDsDoNotMutateEventLog|TestRunStdinWorkerLoopJSONConfigureUpdatesRuntimeState|TestRunStdinWorkerLoopJSONSteerAppendsMessageAndContinuesTurn|TestRunStdinWorkerLoopJSONRewindAndTree|TestRunStdinWorkerLoopJSONEditUserMessage'` passed.
- After trajectory mirror request-id slice: `go test ./internal/session ./internal/storage ./cmd/relay-kernel ./internal/cli` passed.
- After trajectory mirror request-id slice: `go test ./...` passed.
- After `navigate` ingress frame slice: `go test ./internal/session ./internal/contracts -run 'TestRunStdinWorkerLoopJSONNavigateSetsActiveLeafToTarget|TestRunStdinWorkerLoopJSONRewindAndTree|TestRunStdinWorkerLoopJSONCorrelatesRequestID'` passed.
- After `navigate` ingress frame slice: `go test ./...` passed.
- After provider neutral tool schema normalization: `go test ./internal/provider ./internal/contracts -run 'TestBuildRequestNormalizesToolsToNeutralParameters|TestBuildRequestAppliesRuntimeState|TestProviderRequestJSON|TestToolDefinitionJSON'` passed.
- After provider neutral tool schema normalization: `go test ./internal/session ./internal/provider ./internal/contracts ./cmd/relay-kernel ./internal/cli` passed.
- After provider neutral tool schema normalization: `go test ./...` passed.
- After provider session-id isolation and neutral stream wording: `go test ./internal/provider ./internal/contracts ./internal/storage -run 'TestBuildRequestDoesNotExposeSessionIdentifier|TestBuildRequestAppliesRuntimeState|TestProviderRequestJSON|TestToolDefinitionJSON|TestKernelEventLogRuntimeState'` passed.
- After provider session-id isolation and neutral stream wording: `go test ./...` passed.
- After IPC JSONL frame-size slice: `go test ./internal/ipc ./internal/provider ./internal/contracts ./internal/storage -run 'TestJsonlChannelReceivesLargeFrame|TestJsonlChannelRejectsMalformedFrame|TestBuildRequestDoesNotExposeSessionIdentifier|TestProviderRequestJSON|TestToolDefinitionJSON'` passed.
- After IPC JSONL frame-size slice: `go test ./...` passed.
- After tool runtime schema normalization: `go test ./internal/session -run 'TestToolRuntimeInputSchemaIsNormalizedToParameters|TestReadComponentToolRuntimeDefinitionsFromToolsJSON|TestReadProfileToolRuntimeDefinitionsFromRootToolsJSON'` passed.
- After tool runtime schema normalization: `go test ./...` passed.
- After tool runtime protocol-failure containment: `go test ./internal/session ./internal/ipc -run 'TestResidentToolRuntimeProtocolErrorStopsRuntimeAndRecordsFailure|TestReceiveWithContext|TestJsonlChannel'` passed.
- After tool runtime protocol-failure containment: `go test ./...` passed.
- After native tool timeout/crash containment: `go test ./internal/session -run 'TestResidentToolRuntimeProtocolErrorStopsRuntimeAndRecordsFailure|TestResidentToolRuntimeTimeoutStopsRuntimeAndRecordsFailure|TestResidentToolRuntimeCrashDetectionStopsRuntime'` passed.
- After native tool timeout/crash containment: `go test ./...` passed.
- After minimal interactive CLI steer command: `go test ./internal/cli -run 'TestDriveKernelPrintWritesPromptIngress|TestDriveKernelInteractiveSupportsSteerCommand|TestKernelArgsUseRPCModeAndForwardSelectionFlags'` passed.
- After minimal interactive CLI steer command: `go test ./...` passed.
- After MCP hook matcher validation: `go test ./internal/profile -run 'TestMaterializeEffectiveProfileAllowsMCPHookMatcherWhenServerExists|TestMaterializeEffectiveProfileRejectsMCPHookMatcherUnknownServer|TestMaterializeEffectiveProfileRejectsUnknownHookMatcherTool|TestMaterializeEffectiveProfileValidatesHookMatcherTool'` passed.
- After MCP hook matcher validation: `go test ./...` passed.
- After stdio MCP adapter slice: `go test ./internal/session -run 'TestSessionToolRegistryDiscoversAndCallsStdioMCPTools|TestResidentToolRuntimeProtocolErrorStopsRuntimeAndRecordsFailure|TestReadProfileToolRuntimeDefinitionsFromRootToolsJSON'` passed.
- After stdio MCP adapter slice: `go test ./...` passed.
- After MCP http/sse declaration-shape slice: `go test ./internal/profile -run 'TestMaterializeEffectiveProfilePreservesHTTPMCPServerDeclaration|TestMaterializeEffectiveProfileCompilesComponentDeclarations|TestMaterializeEffectiveProfileRejectsDuplicateMCPServers'` passed.
- After MCP http/sse declaration-shape slice: `go test ./internal/session -run 'TestReadProfileMCPServerDefinitionsAcceptsHTTPShape|TestSessionToolRegistryRejectsUnsupportedMCPTransportClearly|TestSessionToolRegistryDiscoversAndCallsStdioMCPTools'` passed.
- After MCP http/sse declaration-shape slice: `go test ./...` passed.
- After MCP network runtime slice: `go test ./internal/session -run 'TestSessionToolRegistryDiscoversAndCallsHTTPMCPTools|TestMCPHTTPServerAcceptsRequestScopedSSEResponse|TestSessionToolRegistryDiscoversAndCallsStdioMCPTools|TestReadProfileMCPServerDefinitionsAcceptsHTTPShape'` passed.
- After MCP network runtime slice: `go test ./...` passed.
- After SessionStart run-context shape slice: `go test ./internal/session ./internal/provider -run 'TestSessionStartHookInjectsRunContextWithoutPersisting|TestBuildRequestPrependsRunContextMessages|TestBuildRequestAppliesRuntimeState'` passed.
- After SessionStart run-context shape slice: `go test ./...` passed.
- After PreToolUse `ask` advisory semantics slice: `go test ./internal/session -run 'TestPreToolUseAskIsAdvisoryAndDoesNotBlockTool|TestInvokeHooksMergesSameOrderAskAboveAllow|TestPreToolUseDenyDoesNotExecuteTool|TestToolsExecuteWithoutKernelApproval|TestInvokeHooksMergesSameOrderPermissionDecisionByStrictness'` passed.
- After PreToolUse `ask` advisory semantics slice: `go test ./...` passed.
- After MCP Streamable HTTP DELETE shutdown slice: `go test ./internal/session -run 'TestSessionToolRegistryDiscoversAndCallsHTTPMCPTools|TestMCPHTTPServerAcceptsRequestScopedSSEResponse|TestSessionToolRegistryDiscoversAndCallsStdioMCPTools|TestReadProfileMCPServerDefinitionsAcceptsHTTPShape'` passed.
- After MCP Streamable HTTP DELETE shutdown slice: `go test ./...` passed.

Slice 1 remaining follow-up:

- None currently known. Hook slot naming and matcher semantics were aligned in
  the hook boundary slices.

Next action:

1. Final verification has passed. The design-alignment branch is ready for user
   review. Remaining noted items are optional depth or external-provider work,
   not mandatory alignment gaps.

## Open Design Questions

- Resolved: scope rules should follow Claude Code conventions where they do not
  conflict with relay's philosophy. In particular, local scope should be modeled
  after Claude Code's `.claude/settings.local.json` behavior.
- Resolved: project-level profile search should use only the nearest applicable
  project scope, not every ancestor scope.
- Resolved: skill store layout and precedence should follow Claude Code
  conventions where compatible with relay.
- Resolved: effective profile component compilation should write
  `tools.json`, `hooks.json`, and `mcps.json` directly at the effective-profile
  root. The effective profile must also record which components participated,
  because later runtime storage needs component-private storage areas.
- Resolved: historical `docs/protocol.md` was not used as a reference or source
  of truth and has been removed after the mandatory alignment audit.
