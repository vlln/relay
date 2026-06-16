# Relay Kernel Protocol

## Overview

The relay kernel communicates via **NDJSON** (Newline-Delimited JSON) over stdout.
Each line is a self-contained JSON object. The same format is used for both live
turns and session replay — the frontend receives identical event streams in both
cases.

Persistence is a single file: `kernel/events.jsonl`. Egress is a superset:
persisted events from `events.jsonl` plus transient streaming events.

---

## Workspace Layout

```
session/
├── kernel/
│   ├── events.jsonl          ← single source of truth
│   ├── session-layout.json   ← layout version marker
│   └── kernel.log            ← kernel debug log
├── provider/
│   └── stream.jsonl          ← transmission medium (raw provider events)
├── tools/
└── profile/ → symlink        ← agent profile
```

The profile symlink points to an effective profile materialized by the kernel:
`model.json`, `SYSTEM.d` fragments compiled into `system.md`, and component
declarations under `components/<name>/{tools,hooks,mcps}.json`. Optional
`prompts/` files are copied into the effective profile and may be referenced by
`model.json` compaction `promptFiles`. Real provider channels, API keys,
endpoints, and protocol drivers are handled by the global Provider Gateway.
Profile inheritance merges components by `components/<name>`; a child profile
replaces the whole component when it defines the same component name.

Profile `skills/<name>/SKILL.md` files are not copied into the effective profile.
The materialized profile writes `registry/skills.json` with `name`,
`description`, and `location`, then appends an `<available_skills>` XML block to
`system.md`.

---

## Persistence: `kernel/events.jsonl`

### Header (line 1)

Every file begins with a session header:

```json
{
  "type": "session",
  "version": 1,
  "id": "<session-id>",
  "timestamp": "<ISO 8601>",
  "cwd": "<working-directory>",
  "parentSession": "<source-session-dir-optional>",
  "forkedFromEntryId": "<source-entry-id-optional>"
}
```

| Field | Type | Description |
|---|---|---|
| `type` | string | Always `"session"` |
| `version` | number | Protocol version, currently `1` |
| `id` | string | Session identifier (8-char hex or UUID) |
| `timestamp` | string | Creation time in RFC 3339 |
| `cwd` | string | Working directory at session creation |
| `parentSession` | string? | Source session directory when this session was created by `fork` |
| `forkedFromEntryId` | string? | Source entry id used as the fork point |

### Entry: `message`

Records one turn in the conversation. All roles (`user`, `assistant`) and all
content types (text, tool_use, tool_result) share the same entry type.

```json
{
  "type": "message",
  "id": "<8-char-hex>",
  "parentId": "<parent-entry-id-or-null>",
  "timestamp": "<ISO 8601>",
  "message": {
    "role": "user",
    "content": "hello"
  }
}
```

```json
{
  "type": "message",
  "id": "b34f6a81",
  "parentId": "e12a5f70",
  "timestamp": "2026-05-31T10:00:02Z",
  "message": {
    "role": "assistant",
    "content": [
      {"type": "text", "text": "Hi there!"},
      {"type": "tool_use", "id": "toolu_01", "name": "read", "input": {"path": "/tmp/x"}}
    ],
    "model": "claude-sonnet-4-5",
    "usage": {"input": 150, "output": 80, "cacheRead": 1024, "cacheWrite": 0, "totalTokens": 1254},
    "stopReason": "tool_use",
    "responseId": "msg_01...",
    "cacheUsage": {"cache_read_input_tokens": 1024},
    "diagnostics": {"system_fingerprint": "fp_abc"}
  }
}
```

```json
{
  "type": "message",
  "id": "c45f7b92",
  "parentId": "b34f6a81",
  "timestamp": "2026-05-31T10:00:03Z",
  "message": {
    "role": "user",
    "content": [
      {"type": "tool_result", "tool_use_id": "toolu_01", "content": "file content...", "is_error": false}
    ]
  }
}
```

**Base fields (all entries):**

| Field | Type | Description |
|---|---|---|
| `type` | string | Always `"message"` |
| `id` | string | 8-char hex identifier, unique within session |
| `parentId` | string\|null | Tree edge: points to the parent entry on this branch, `null` for root |
| `timestamp` | string | ISO 8601 timestamp |

**`message` field:**

| Field | Type | Description |
|---|---|---|
| `role` | string | `"user"` or `"assistant"` |
| `content` | string \| ContentBlock[] | Anthropic Messages API format |
| `model` | string? | Provider model name (assistant only) |
| `usage` | object? | Provider-normalized token usage `{input, output, cacheRead, cacheWrite, totalTokens, cost?}` (assistant only) |
| `stopReason` | string? | `"end_turn"`, `"tool_use"`, `"error"`, or `"aborted"` (assistant only) |
| `responseId` | string? | Provider response id, when exposed by the gateway |
| `cacheUsage` | object? | Raw provider prompt-cache usage details for diagnostics |
| `errorMessage` | string? | Provider/kernel failure text for `stopReason: "error" \| "aborted"` |
| `diagnostics` | object? | Redacted provider/kernel diagnostics |

**`content` block types:**

| type | Fields | Role |
|---|---|---|
| `text` | `text: string` | assistant text output |
| `tool_use` | `id, name, input: object` | assistant tool call |
| `tool_result` | `tool_use_id, content: string, is_error: bool` | user tool result |

> **Backward compat:** `content` may also be a plain string for simple text messages.

### Entry: `compaction`

```json
{
  "type": "compaction",
  "id": "<8-char-hex>",
  "parentId": "<parent-entry-id>",
  "timestamp": "<ISO 8601>",
  "summary": "Previously, the user discussed...",
  "firstKeptEntryId": "<oldest-kept-entry-id>",
  "tokensBefore": 8500,
  "messageCountBefore": 64,
  "model": "summary-small",
  "details": {
    "inputTokens": 1800,
    "truncated": false,
    "chunks": 1
  }
}
```

Records a kernel-owned context compaction. The entry is append-only: old events
remain in `events.jsonl` for replay/history, but future provider context uses a
synthetic handoff summary message followed by message entries from
`firstKeptEntryId`.

The kernel decides when to compact, constructs the summary prompt, calls
Provider Gateway with the configured compaction model, and appends this event.
Hooks may be added later as optional policy extension points, but no external
process owns compaction state or writes `compaction` entries directly.

The summary text is data. The handoff wrapper is a separate prompt template used
only when rebuilding future provider context. The default wrapper is:

```text
The conversation history before this point was compacted into the following summary:

<summary>
{{summary}}
</summary>
```

### Entry: `leaf`

```json
{
  "type": "leaf",
  "id": "<8-char-hex>",
  "parentId": "<previous-active-leaf-or-null>",
  "timestamp": "<ISO 8601>",
  "targetId": "<active-entry-id-or-null>"
}
```

Records an append-only active-leaf move. `leaf` entries do not become normal
conversation parents. They update the session's active position; the next
message or compaction is appended as a child of `targetId`.

### Entry: `branch_summary`

```json
{
  "type": "branch_summary",
  "id": "<8-char-hex>",
  "parentId": "<target-entry-id-or-null>",
  "timestamp": "<ISO 8601>",
  "summary": "Summary of the branch that was left...",
  "fromId": "<old-leaf-id>",
  "details": {
    "model": "summary-small",
    "inputTokens": 1800,
    "truncated": false,
    "chunks": 1,
    "commonAncestorId": "<shared-entry-id>",
    "fromId": "<old-leaf-id>",
    "targetId": "<rewind-target-id>"
  }
}
```

Records optional context carried from an abandoned branch after a tree rewind.
It is represented in provider context as a synthetic user message. The summary
input is the segment from the common ancestor's child through `fromId`, not the
entire source or target branch. If the segment exceeds the summary model input
budget, the kernel summarizes chunks and then summarizes those chunk summaries.

### Entry: `session_info`

```json
{
  "type": "session_info",
  "id": "<8-char-hex>",
  "parentId": "<active-leaf-or-null>",
  "timestamp": "<ISO 8601>",
  "name": "User-visible session name"
}
```

Records mutable session metadata as append-only state. The latest
`session_info.name` on the active path is the session display name. Future fields
may include `tags` and `description`.

### Entry: `model_change`

```json
{
  "type": "model_change",
  "id": "<8-char-hex>",
  "parentId": "<active-leaf-or-null>",
  "timestamp": "<ISO 8601>",
  "model": "model-alias"
}
```

Changes the model alias for subsequent provider requests on this active path.

### Entry: `model_options_change`

```json
{
  "type": "model_options_change",
  "id": "<8-char-hex>",
  "parentId": "<active-leaf-or-null>",
  "timestamp": "<ISO 8601>",
  "options": {
    "maxTokens": 4096,
    "reasoning": {"enabled": true, "effort": "high", "budgetTokens": 1024}
  }
}
```

Changes model options for subsequent provider requests on this active path.
Runtime options are merged over `model.json` defaults.

### Entry: `tool_approval`

```json
{
  "type": "tool_approval",
  "id": "<8-char-hex>",
  "parentId": "<active-leaf-or-null>",
  "timestamp": "<ISO 8601>",
  "toolCallId": "toolu_01",
  "toolName": "pty_exec",
  "approved": false,
  "reason": "Denied by user"
}
```

Records a human approval decision for one assistant `tool_use` id. The kernel
checks approvals on the active path before executing tools configured with
`approval: "always"`. Replays and resumed sessions reuse this persisted
decision and do not request approval again.

---

## Egress Protocol (stdout)

Egress events are NDJSON lines emitted to stdout during live turns and session
replay. The protocol is a **superset** of `events.jsonl`: persisted entries are
emitted directly, plus transient events for streaming and turn boundaries.

### Event Reference

| `type` | Persisted | Description |
|---|---|---|
| `session` | ✓ | Session header (first event) |
| `message` | ✓ | Conversation message |
| `stream_event` | ✗ | Provider streaming delta (only with `--include-partial-messages`) |
| `result` | ✗ | Turn boundary summary |
| `error` | ✗ | Transient error |
| `compaction` | ✓ | Kernel-owned context compaction summary |
| `leaf` | ✓ | Active leaf move for rewind/tree navigation |
| `branch_summary` | ✓ | Summary of an abandoned branch |
| `session_info` | ✓ | Append-only session metadata |
| `model_change` | ✓ | Active-path model override |
| `model_options_change` | ✓ | Active-path model option override |
| `tool_approval` | ✓ | Tool approval decision |
| `tool_approval_request` | ✗ | Request human approval before sensitive tool execution |
| `tree` | ✗ | Current session tree snapshot |
| `edit` | ✗ | User-message edit/resubmit payload |
| `fork` | ✗ | Create an independent session from a conversation point |
| `ready` | ✗ | Kernel ready for commands (JSON ingress mode only) |
| `history_batch` | ✗ | History replay batch start (JSON ingress mode only) |
| `history_batch_end` | ✗ | History replay batch end (JSON ingress mode only) |

### `session` (persisted)

Emitted first on session start and resume. Identical to the `events.jsonl` header.

```json
{
  "type": "session",
  "version": 1,
  "id": "abc12345",
  "timestamp": "2026-05-31T10:00:00Z",
  "cwd": "/home/user/project"
}
```

### `message` (persisted)

Emitted when appended to `events.jsonl` (live) or during replay. Identical to the
persisted entry format.

```json
{
  "type": "message",
  "id": "e12a5f70",
  "parentId": null,
  "timestamp": "2026-05-31T10:00:01Z",
  "message": {"role": "user", "content": "hello"}
}
```

### `stream_event` (transient)

Wraps raw provider NDJSON events. Only emitted when `--include-partial-messages`
is set. The `event` field contains the provider's original event.

```json
{
  "type": "stream_event",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "event": {
    "type": "content_block_delta",
    "index": 0,
    "delta": {"type": "text_delta", "text": "Hello"}
  }
}
```

Supported inner event types: `message_start`, `content_block_start`,
`content_block_delta`, `content_block_stop`, `message_delta`, `message_stop`,
`error`.

### `result` (transient)

Emitted at the end of each turn. Signals the frontend that a response is complete.

```json
{
  "type": "result",
  "subtype": "success",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "is_error": false,
  "duration_ms": 1234,
  "result": "final assistant text"
}
```

| Field | Type | Description |
|---|---|---|
| `subtype` | string | `"success"` or `"error"` |
| `is_error` | bool | Whether the turn ended in error |
| `duration_ms` | number | Wall-clock duration of the turn |
| `result` | string | Concatenated assistant text output |

### `error` (transient)

Emitted when a turn encounters an error. Provider and abort failures are also
persisted as assistant `message` entries with `stopReason: "error"` or
`"aborted"` so replay, tree, and future context derive from stable session
state rather than transient egress alone.

```json
{
  "type": "error",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "subtype": "provider_error",
  "message": "provider timeout",
  "is_error": true
}
```

Persisted assistant failure example:

```json
{
  "type": "message",
  "id": "b34f6a81",
  "parentId": "e12a5f70",
  "timestamp": "2026-05-31T10:00:02Z",
  "message": {
    "role": "assistant",
    "content": [{"type": "text", "text": "provider unavailable"}],
    "stopReason": "error",
    "errorMessage": "provider unavailable",
    "diagnostics": {"source": "provider"}
  }
}
```

### `compaction` (persisted)

Same format as the persisted entry. Emitted when the kernel appends a successful
compaction event.

### `ready` (transient, JSON ingress mode only)

Emitted after the `session` header and after each `history_batch_end` when
`--ingress-format=json` is set. Signals that the kernel is ready to receive
control messages on stdin.

```json
{
  "type": "ready",
  "uuid": "<uuid>",
  "session_id": "abc12345"
}
```

### `history_batch` / `history_batch_end` (transient, JSON ingress mode only)

Emitted in response to a `replay` ingress event. `history_batch` describes the
range being returned; `history_batch_end` marks end of the batch.

```json
{
  "type": "history_batch",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "offset": 0,
  "limit": 50,
  "total": 387,
  "shown": 50
}
```

```json
{
  "type": "history_batch_end",
  "uuid": "<uuid>",
  "session_id": "abc12345"
}
```

---

## Ingress Protocol (stdin)

By default (`--ingress-format=text`), stdin accepts plain text lines with `\`
continuation. When `--ingress-format=json` is set, stdin uses NDJSON — the
same format as egress.

### Text Mode (default)

```
hello world\n              ← plain text ingress
line one\\n                ← continuation (\ at end)
line two\n                 ← yields "line one\nline two"
```

### JSON Mode (`--ingress-format=json`)

Stdin accepts NDJSON control messages. Unknown types emit an error on stdout.

#### `ingress`

User message. Equivalent to text mode plain text.

```json
{"type": "ingress", "content": "hello world"}
```

| Field | Type | Description |
|---|---|---|
| `content` | string | User message text |

#### `replay`

Request current active-path history replay at a given offset.

```json
{"type": "replay", "offset": 0, "limit": 50}
```

| Field | Type | Description |
|---|---|---|
| `offset` | number | Start index (0 = first entry) |
| `limit` | number | Max entries to return (default 50) |

Response: `history_batch` + N × active-path entries + `history_batch_end` +
`ready`. After `rewind`, replay omits abandoned branch entries; use `tree` to
inspect the full session branch structure.

Multiple `replay` requests can be sent (e.g. for infinite scroll). Each batch
is independent.

#### `tree`

Request the current session tree snapshot.

```json
{"type": "tree"}
```

Response: a transient `tree` event with `activeLeafId` and `nodes`.

```json
{
  "type": "tree",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "activeLeafId": "b34f6a81",
  "nodes": [
    {
      "id": "b34f6a81",
      "type": "message",
      "parentId": "e12a5f70",
      "timestamp": "2026-05-31T10:00:02Z",
      "children": ["c45f7b92"],
      "active": true,
      "activePath": true,
      "role": "assistant",
      "rewindable": false,
      "preview": "Hi there!",
      "summary": "optional summary text for summary-like nodes",
      "metadata": {
        "model": "claude-sonnet-4-5",
        "usage": {"input": 150, "output": 80, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 230},
        "stopReason": "end_turn"
      }
    }
  ]
}
```

`leaf` entries are not included in `nodes`; they only determine
`activeLeafId`. Tree nodes intentionally do not expose raw persisted `message`
objects.

The user-facing rewind tree is scoped to the current session only. Its
interactive nodes are entries with `rewindable: true`: user-authored text
`message` entries. Assistant messages, tool results (`role: "user"` with
`tool_result` content), metadata changes, and summaries may be returned in the
raw snapshot for ancestry and diagnostics, but they should not be presented as
rewindable tree nodes.
Forked sessions are independent sessions and are not branches in this tree.

#### `rewind`

Move the active leaf to the state before a rewindable user message without
deleting history.

```json
{"type": "rewind", "targetId": "b34f6a81"}
```

The target must be a tree node with `rewindable: true`. The kernel resolves that
node to its `parentId` and sets the active leaf there. A later `ingress` creates
a sibling branch next to the original user message, preserving all prior
assistant/tool history in context.

With `"summarize": true`, the kernel first summarizes the branch being left and
appends a `branch_summary` under the resolved target leaf when summarization
succeeds.

#### `edit`

Prepare a user message for edit-and-resubmit.

```json
{"type": "edit", "targetId": "c45f7b92"}
```

The target must be a `message` entry whose role is `user`. The kernel moves the
active leaf to that message's parent and emits an `edit` event containing the
original content. Submitting a later `ingress` creates a new branch.

#### `fork`

Create an independent session from a point in the current conversation.

```json
{"type": "fork", "targetId": "b34f6a81", "title": "Optional title"}
```

`targetId` is optional; when omitted, the kernel forks from the current
`activeLeafId`. The new session contains only the path from root to `targetId`,
with fresh entry ids and rewritten `parentId` edges. It reuses the same
effective profile symlink as the source session. The source session is not
mutated. This is separate from the current session rewind tree: `fork` does not
create a branch inside the source session.

Response:

```json
{
  "type": "fork",
  "uuid": "<uuid>",
  "session_id": "<source-session-id>",
  "newSessionId": "<new-session-id>",
  "sourceEntryId": "<source-target-entry-id>",
  "activeLeafId": "<new-session-active-leaf-id>",
  "idMap": {
    "<old-entry-id>": "<new-entry-id>"
  },
  "title": "Optional title"
}
```

#### `abort`

Request cancellation of the currently running provider/tool turn.

```json
{"type": "abort"}
```

Response:

```json
{
  "type": "abort",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "aborted": true
}
```

If a turn is cancelled after the user message was accepted, the kernel persists
an assistant message with `stopReason: "aborted"` and `errorMessage` before the
turn ends. If no turn is active, `aborted` is `false`.

#### `session_info`

Append session metadata.

```json
{"type": "session_info", "name": "Display name"}
```

Response: the persisted `session_info` entry followed by `ready`.

#### `model_change`

Append an active-path model override.

```json
{"type": "model_change", "model": "model-alias"}
```

#### `model_options_change`

Append active-path model options. The options object uses the same shape as
`model.json` `options`.

```json
{
  "type": "model_options_change",
  "options": {
    "maxTokens": 4096,
    "reasoning": {"enabled": true, "effort": "high", "budgetTokens": 1024}
  }
}
```

Both commands respond with the persisted entry followed by `ready`. Forked
sessions copy these entries when they are on the forked active path.

#### `tool_approval_request`

When a tool definition has `approval: "always"` and no active-path approval
entry exists for the pending `tool_use.id`, the kernel pauses tool execution and
emits:

```json
{
  "type": "tool_approval_request",
  "uuid": "<uuid>",
  "session_id": "abc12345",
  "toolCallId": "toolu_01",
  "toolName": "pty_exec",
  "input": {"cmd": "date"}
}
```

The client must answer with:

```json
{
  "type": "tool_approval",
  "toolCallId": "toolu_01",
  "approved": true,
  "reason": "Optional note"
}
```

The kernel persists the `tool_approval` entry. If `approved` is `false`, the
tool runtime is not called and the model receives a `tool_result` error with the
denial reason.

### JSON Mode Lifecycle

```
stdout:  session                    ← header
stdout:  ready                      ← kernel ready for commands
stdin:   {"type":"replay","limit":50}
stdout:  history_batch              ← batch metadata
stdout:  event * N                  ← active-path history entries
stdout:  history_batch_end
stdout:  ready                      ← kernel ready again
stdin:   {"type":"ingress","content":"hi"}
stdout:  message                    ← user ingress
stdout:  stream_event * N           ← live turn
stdout:  message                    ← assistant response
stdout:  result                     ← turn complete
stdin:   {"type":"ingress","content":"next"}
...
```

---

## Event Sequencing

### Live Turn

```
session                    ← header (first event only)
message                    ← user ingress
stream_event * N           ← provider streaming (optional)
message                    ← assistant response (with model/usage)
message                    ← tool_result (may repeat with assistant)
result                     ← turn complete
```

### Session Resume (text mode)

```
session                    ← header
event * N                  ← active-path entries
  (then live turn events as above)
```

### Session Resume (Replay, JSON ingress mode)

```
session                    ← header
ready                      ← kernel ready
  (UI sends replay for active-path entries, then ingress)
```

Replay is intentionally active-path scoped in both modes. It is the conversation
history for display and continuation, not a full dump of the append-only
`events.jsonl`. Use `tree` to inspect all branches in the current session.

---

## LLM Context Derivation

The kernel builds provider context from `events.jsonl` by:

1. Replay append-only entries to determine the active leaf.
2. Walk from active leaf to root through `parentId`, then reverse that path.
3. Resolve runtime state from `model_change` and `model_options_change` entries
   on that active path, merged over `model.json`.
4. Find the latest `compaction` entry on that active path, if any.
5. If present, render the configured handoff template with `summary` and append
   it as a synthetic `user` message.
6. If present, skip path entries before `firstKeptEntryId`.
7. Append remaining `message` entries as `{role, content}` pairs.
8. Append `branch_summary` entries as synthetic user messages.

```go
func (l *KernelEventLog) MessagesForContext() []ContextMessage {
    var msgs []ContextMessage
    path := l.ActivePath()
    if compaction := latestCompaction(path); compaction != nil {
        msgs = append(msgs, ContextMessage{
            Role: "user",
            Content: renderHandoff(compaction["summary"]),
        })
        path = entriesFromFirstKeptID(path, compaction["firstKeptEntryId"])
    }
    for _, e := range path {
        if e["type"] == "branch_summary" {
            msgs = append(msgs, branchSummaryMessage(e["summary"]))
            continue
        }
        if e["type"] != "message" {
            continue
        }
        msg := e["message"].(map[string]any)
        msgs = append(msgs, ContextMessage{
            Role:    msg["role"].(string),
            Content: msg["content"],
        })
    }
    return msgs
}
```

Non-`message` entries (`session`, `leaf`, future extension types) are not
forwarded directly to the LLM provider. `compaction` and `branch_summary` affect
context only through synthetic summary messages on the active path.

---

## Migration from v0 Egress

The v1 protocol unifies persistence and egress into a single format. Frontends
must update their event handlers.

### Event type mapping

| Old Event (`type`) | New Event (`type`) | Change |
|---|---|---|
| `system` (subtype:`init`) | `session` | Renamed. `session_id` → `id`, no `subtype` field |
| `assistant` (content: text) | `message` | Merged into `message`. Role in `message.role`, content in `message.content` |
| `assistant` (content: tool_use) | `message` | Same merge. `message.content[].type == "tool_use"` |
| `user` (content: tool_result) | `message` | Same merge. `message.role == "user"` |
| `user` (content: text) | `message` | Same merge. `message.role == "user"`, `message.content[].type == "text"` |
| `stream_event` | `stream_event` | **Unchanged** |
| `error` | `error` | Removed `duration_ms`. `subtype`/`message` unchanged |
| `result` | `result` | Removed `num_turns`, `provider`, `model`, `usage` (now in assistant `message`). `result` + `duration_ms` + `is_error` kept |

### Frontend adaptation guide

**On `session` (was `system` init):**
```javascript
// Old
if (event.type === "system" && event.subtype === "init") {
  sessionId = event.session_id;
}
// New
if (event.type === "session") {
  sessionId = event.id;
}
```

**On `message` (replaces separate `assistant`/`user` events):**
```javascript
// Old: separate events per content block
if (event.type === "assistant") {
  const msg = event.message;
  for (const block of msg.content) {
    if (block.type === "text") renderText(block.text);
    if (block.type === "tool_use") renderTool(block);
  }
}
if (event.type === "user") {
  const msg = event.message;
  for (const block of msg.content) {
    if (block.type === "tool_result") renderToolResult(block);
  }
}

// New: single event, dispatch by message.role + content[].type
if (event.type === "message") {
  const msg = event.message;
  if (msg.role === "assistant") {
    // model/usage available: msg.model, msg.usage
    for (const block of msg.content) {
      if (block.type === "text") renderText(block.text);
      if (block.type === "tool_use") renderTool(block);
    }
  }
  if (msg.role === "user") {
    for (const block of msg.content) {
      if (block.type === "text") renderUserText(block.text);
      if (block.type === "tool_result") renderToolResult(block);
    }
  }
}
```

**On `result`:**
```javascript
// Old: model/usage/provider in result event
if (event.type === "result") {
  onTurnEnd(event.result, event.duration_ms, event.model, event.usage);
}
// New: model/usage already received via assistant message entry
if (event.type === "result") {
  onTurnEnd(event.result, event.duration_ms, event.is_error);
}
```

**Streaming deduplication:**
During a live turn, `stream_event`s deliver incremental deltas, then a final
`message` entry delivers the complete assistant response. Frontends must:

1. Accumulate text from `stream_event.content_block_delta` (text_delta)
2. Accumulate JSON from `stream_event.content_block_delta` (input_json_delta) for tool calls
3. When the `message` (assistant) event arrives, skip already-streamed content
   — the `message` event is complete and authoritative

Track per-turn dedup state (reset on each `result`):
- `seenTextIndices: Set<number>` — indices of text blocks already rendered via streaming
- `seenToolIndices: Set<number>` — indices of tool_use blocks already rendered

### Summary of changes

| Aspect | v0 | v1 |
|---|---|---|
| First event | `system` init | `session` header |
| Messages | Separate `assistant`/`user` types | Unified `message` type |
| Model/usage | In `result` event | In assistant `message` entry |
| Replay | Via `OnContextRecord` callback | Direct `events.jsonl` emit |
| Persistence | `active.jsonl` + `stream.jsonl` | Single `events.jsonl` |
| Event derivation | `StandardEventEmitter` transforms | No derivation — stored = emitted |
