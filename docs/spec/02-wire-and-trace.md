# Relay v3 Wire Protocols & Data Contracts

**Status**: Specification (v3)  
**Scope**: Normative JSON schemas for v3 OS-agnostic `EffectiveProfile`, `events.jsonl`, Layer 0 RPC frames, and Layer 1 external `resident-jsonl` tools.

---

## 1. Frozen OS-Agnostic `EffectiveProfile` (v3) & `profile_fingerprint`

The Layer 0 kernel never reads raw `SYSTEM.d/`, `extends` chains, or local tool executable configs. It only loads a **compiled, immutable, OS-agnostic profile directory**:

```
<effective-profile-dir>/
├── manifest.json    # Canonical v3 profile configuration (UTF-8)
└── system.md        # Compiled system prompt text (optional if empty)
```

### 1.1 `manifest.json` Schema (v3)

```json
{
  "version": 3,
  "name": "coder",
  "provider": {
    "protocol": "anthropic | openai_chat | openai_responses",
    "base_url": "https://api.anthropic.com",
    "api_key_env": "ANTHROPIC_API_KEY",
    "model": "claude-sonnet-4-20250514",
    "headers": {}
  },
  "options": {
    "max_tokens": 8192,
    "temperature": 0.0,
    "top_p": null,
    "stop_sequences": [],
    "reasoning": {
      "enabled": true,
      "effort": "high",
      "budget_tokens": 4096
    },
    "timeout_ms": 120000
  },
  "tools": [
    {
      "name": "bash",
      "description": "Execute a shell command.",
      "parameters": {
        "type": "object",
        "properties": { "cmd": { "type": "string" } },
        "required": ["cmd"]
      }
    }
  ]
}
```

*Note*: API keys are never embedded in `manifest.json` (only `api_key_env`). Executable commands, arguments, and working directories live exclusively in Layer 1 runtime configuration (`--tools <tools.json>`), keeping `profile_fingerprint` 100% OS-agnostic.

**Provider HTTP Endpoints** (`base_url` trailing `/v1` is normalized to avoid `/v1/v1` duplication):
- `anthropic`: `POST {base_url}/v1/messages` (`stream: true`)
- `openai_chat`: `POST {base_url}/v1/chat/completions` (`stream: true`, `stream_options.include_usage: true`)
- `openai_responses`: `POST {base_url}/v1/responses` (`stream: true`)

### 1.2 `profile_fingerprint` Algorithm

1. Canonicalize `manifest.json` using RFC 8785 (JCS).
2. Read `system.md` raw bytes (empty byte slice if absent).
3. Compute:
   ```
   SHA256("relay-profile-v3\n" || jcs(manifest.json) || "\n---\n" || bytes(system.md))
   ```
4. On session resume, Layer 0 **MUST** verify that the loaded `EffectiveProfile` fingerprint matches `session.profile_fingerprint` in `events.jsonl`; mismatch is a fatal startup error.

---

## 2. Session Trace (`events.jsonl`) Schema

Format: UTF-8 NDJSON (`\n`-terminated, fsynced on append, tear-safe on crash recovery). `relay rpc` and `relay chat` acquire a non-blocking OS-level exclusive lock on `<session-dir>/.lock` (`flock` on Unix, `LockFileEx` on Windows).

### 2.1 Line 1 — `session` (Root Header)

```json
{
  "type": "session",
  "version": 2,
  "id": "8077be34-09fd-4745-bc67-6de50c7789f3",
  "ts": "2026-12-13T18:00:00.000000Z",
  "profile_fingerprint": "sha256:9f86d081...",
  "parent_session": null,
  "parent_profile_fingerprint": null,
  "forked_from": null,
  "fork_boundary": null
}
```

### 2.2 Common Envelope & 4 Entry Types (Lines 2+)

Every non-header entry carries `type`, `id`, `parent_id`, and `ts` (RFC 3339 Nano UTC):
- **`observation`**: `source` (`"user" | "tool" | "<custom>"`), `ephemeral` (`bool`), `content` (`[]Block`: `text`, `tool_result`, `image`).
- **`action`**: `content` (`[]Block`: `thinking`, `text`, `tool_use`), `stop_reason`, `response_id`, `usage`, `error`.
- **`compaction`**: `summary`, `first_kept_id`.
- **`leaf`**: `target_id`.

---

## 3. Layer 0 Kernel RPC Protocol (Full-Duplex JSONL)

CLI: `relay rpc -profile <effective-profile-dir> -session <session-dir>`.

### 3.1 Ingress Frames (4 Verbs)

1. **`append` (observation)**:
   ```json
   { "id": "req-1", "type": "append", "kind": "observation", "source": "user", "ephemeral": false, "content": "Hello" }
   ```
   *(Tool results from Layer 1 / host use `source: "tool"` with `content: [{"type":"tool_result","tool_use_id":"...","content":"...","is_error":false}]`.)*
2. **`append` (compaction)**:
   ```json
   { "id": "req-2", "type": "append", "kind": "compaction", "summary": "...", "first_kept_id": "e1a2b3c4" }
   ```
3. **`run`**: `{ "id": "req-3", "type": "run" }`
4. **`abort`**: `{ "id": "req-4", "type": "abort" }`
5. **`checkout`**: `{ "id": "req-5", "type": "checkout", "target_id": "e1a2b3c4" }`

### 3.2 Egress Frames

1. **`ready`** (emitted once after session load; includes `pending_tool_uses` when the active leaf has unresolved `tool_use` blocks):
   ```json
   { "type": "ready", "session_id": "...", "profile_fingerprint": "sha256:...", "active_leaf_id": null, "pending_tool_uses": [] }
   ```
2. **`ack`**:
   ```json
   { "type": "ack", "id": "req-1", "verb": "append", "queued": true }
   ```
3. **`trace`** (exact mirror of every entry committed to `events.jsonl`):
   ```json
   { "type": "trace", "entry": { "type": "action", "id": "...", ... } }
   ```
4. **`delta`** (real-time streaming increment for `text`, `thinking`, and `tool_use` arguments):
   ```json
   { "type": "delta", "block_index": 0, "block_type": "tool_use", "tool_use_id": "call_1", "tool_name": "bash", "text": "{\"cmd\":" }
   ```
5. **`turn_end`** (emitted whenever Worker transitions `Running -> Idle`):
   ```json
   { "type": "turn_end", "status": "completed | awaiting_tool | aborted | error", "active_leaf_id": "...", "pending_tool_uses": [...], "error": null }
   ```
6. **`error`**:
   ```json
   { "type": "error", "id": "req-5", "code": "busy | invalid_frame | not_found | provider_error", "message": "..." }
   ```

---

## 4. Layer 1 External Tool Protocol (`resident-jsonl`)

Managed by Layer 1 (`internal/runtime`) or an external thick host — never by Layer 0. Configured via `--tools <tools.json>`:

```json
[
  {
    "name": "shell",
    "command": "./bin/relay-tool-shell",
    "args": [],
    "cwd": ".",
    "env": {},
    "timeout_ms": 60000,
    "cancel_grace_ms": 200,
    "tools": ["bash", "read_file", "write_file"]
  }
]
```

### 4.1 Request & Soft Cancel (Runtime → Tool `stdin`)
- **Call**: `{ "call_id": "call_1", "name": "bash", "input": { "cmd": "ls -la" } }`
- **LSP-style Soft Cancel**: `{ "type": "cancel", "call_id": "call_1" }`

### 4.2 Streaming Progress & Final Response (Tool `stdout` → Runtime)
- **Ephemeral Progress** (optional, zero `events.jsonl` pollution):
  ```json
  { "type": "progress", "call_id": "call_1", "chunk": "compiling...\n" }
  ```
- **Final Result**:
  ```json
  { "call_id": "call_1", "content": "total 16\n...", "is_error": false }
  ```

### 4.3 Lifecycle & Isolation Contracts
- **Soft Cancel with Process-Group Fallback**: On cancellation or timeout, Layer 1 sends `{"type":"cancel","call_id":...}` and waits `cancel_grace_ms` (default 200ms). Stateful tools (PTY, browser, LSP) that respond promptly keep their process and state alive; unresponsive tools are terminated via process group (`Setpgid` / Job Object) and lazily restarted on the next call.
- **Cross-Platform `stdin` EOF Cleanup**: Tool processes **MUST** monitor `stdin` for EOF and terminate their own child process groups immediately upon parent exit (including `SIGKILL`).
- **Approval Gating (`ApprovalFunc`)**: Layer 1 supports pre-execution gating for side-effecting tools, returning a `tool_result(is_error=true)` control envelope without invoking the handler when denied.

### 4.4 Layer 1 Control-Plane Envelope (`<relay-runtime>`)
Following strict layered encapsulation, Layer 0 treats `tool_result.content` as an opaque string, while Layer 1 cleanly separates **data-plane tool outputs** (raw stdout/stderr or command exit errors) from **control-plane runtime events** using a uniform XML envelope:

```xml
<relay-runtime event="permission_denied" tool="bash">Tool call rejected by user. Reason: edit staging instead</relay-runtime>
```

Standard Layer 1 `event` values:
- `permission_denied`: Rejected by `ApprovalFunc` (with optional user reason).
- `aborted`: Interrupted via context cancellation / user abort before completion.
- `timeout`: Exceeded configured tool execution timeout.
- `unknown_tool`: No handler registered for the requested tool name.
- `runtime_error`: External `resident-jsonl` process startup, write, or framing/EOF failure.

Any literal `</relay-runtime>` sequence inside the body is escaped to `&lt;/relay-runtime&gt;` to preserve frame-boundary integrity. Normal command outputs and tool-level execution errors remain unwrapped so models can distinguish execution failures (fix arguments and retry) from runtime control signals (respect rejection or abort).
