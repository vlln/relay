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

The profile symlink points to an effective profile with `model.json`, `SYSTEM.d`
compiled into `system.md`, and component declarations under
`components/<name>/{tools,hooks,mcps}.json`. Real provider channels, API keys,
endpoints, and protocol drivers are handled by the global Provider Gateway.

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
  "cwd": "<working-directory>"
}
```

| Field | Type | Description |
|---|---|---|
| `type` | string | Always `"session"` |
| `version` | number | Protocol version, currently `1` |
| `id` | string | Session identifier (8-char hex or UUID) |
| `timestamp` | string | Creation time in RFC 3339 |
| `cwd` | string | Working directory at session creation |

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
    "usage": {"input_tokens": 150, "output_tokens": 80},
    "stopReason": "tool_use"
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
| `parentId` | string\|null | Linear chain: points to previous entry, `null` for first |
| `timestamp` | string | ISO 8601 timestamp |

**`message` field:**

| Field | Type | Description |
|---|---|---|
| `role` | string | `"user"` or `"assistant"` |
| `content` | string \| ContentBlock[] | Anthropic Messages API format |
| `model` | string? | Provider model name (assistant only) |
| `usage` | object? | Token usage `{input_tokens, output_tokens}` (assistant only) |
| `stopReason` | string? | `"end_turn"` or `"tool_use"` (assistant only) |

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
  "model": "summary-small"
}
```

Records a kernel-owned context compaction. The entry is append-only: old events
remain in `events.jsonl` for replay/history, but future provider context uses a
synthetic summary message followed by message entries from `firstKeptEntryId`.

The kernel decides when to compact, constructs the summary prompt, calls
Provider Gateway with the configured compaction model, and appends this event.
Hooks may be added later as optional policy extension points, but no external
process owns compaction state or writes `compaction` entries directly.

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

Emitted when a turn encounters an error.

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

Request history replay at a given offset.

```json
{"type": "replay", "offset": 0, "limit": 50}
```

| Field | Type | Description |
|---|---|---|
| `offset` | number | Start index (0 = first entry) |
| `limit` | number | Max entries to return (default 50) |

Response: `history_batch` + N × `message` + `history_batch_end` + `ready`.

Multiple `replay` requests can be sent (e.g. for infinite scroll). Each batch
is independent.

### JSON Mode Lifecycle

```
stdout:  session                    ← header
stdout:  ready                      ← kernel ready for commands
stdin:   {"type":"replay","limit":50}
stdout:  history_batch              ← batch metadata
stdout:  message * N                ← history entries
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

### Session Resume (Replay, text mode)

```
session                    ← header
message * N                ← all entries from events.jsonl
  (then live turn events as above)
```

### Session Resume (Replay, JSON ingress mode)

```
session                    ← header
ready                      ← kernel ready
  (UI sends replay, then ingress)
```

---

## LLM Context Derivation

The provider reads `events.jsonl` and builds its request by:

1. Filter entries where `type == "message"`
2. Extract the `message` field
3. Collect into `{role, content}` pairs

```go
func (l *KernelEventLog) MessagesForContext() []ContextMessage {
    var msgs []ContextMessage
    for _, e := range l.entries {
        if e["type"] != "message" { continue }
        msg := e["message"].(map[string]any)
        msgs = append(msgs, ContextMessage{
            Role:    msg["role"].(string),
            Content: msg["content"],
        })
    }
    return msgs
}
```

Non-`message` entries (`session`, `compaction`, future extension types) are
transparent to the LLM provider.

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
