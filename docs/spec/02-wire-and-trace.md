# Relay v3 Wire Protocols & Data Contracts

**Status**: Specification (v3)  
**Scope**: Normative JSON schemas for v3 OS-agnostic `EffectiveProfile`, AHS v4 session storage, Layer 0 RPC frames (`relay rpc`), and Layer 1 external `resident-jsonl` tools.

## 1. Frozen OS-Agnostic `EffectiveProfile` (v3) & `profile_fingerprint`

Layer 0 never reads raw `SYSTEM.d/`, `extends` chains, or local tool executable configs. It only loads a **compiled, immutable, OS-agnostic profile directory**:

```
<effective-profile-dir>/
├── manifest.json    # Canonical v3 profile configuration (UTF-8, strict unknown-field rejection)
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
    "headers": {},
    "modalities": ["text/*", "image/*"],
    "max_media_bytes": 10485760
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
      "name": "shell",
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

*Note*: API keys are never embedded in `manifest.json` (only `api_key_env`). Executable commands, arguments, and working directories live exclusively in Layer 1 runtime configuration, keeping `profile_fingerprint` 100% OS-agnostic.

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
4. On session resume, Layer 0 **MUST** verify that the loaded `EffectiveProfile` fingerprint matches `manifest.json`'s `profile_fingerprint`; mismatch fails closed with `ErrProfileMismatch` (resolved via `relay fork` / `relay.Fork`).

## 2. Session Trace Storage (AHS v4-Aligned Layout)

Each session is a directory guarded by a non-blocking OS-level exclusive lock on `<session-dir>/.lock` (`flock` on Unix, `LockFileEx` on Windows):

```
<session-dir>/
├── .lock                  # Non-blocking OS-level exclusive lock
├── manifest.json          # Immutable session metadata (version: 3, id, ts, profile_fingerprint, fork provenance)
├── branches.jsonl         # Append-only branch registry (single source of truth, tear-safe)
├── HEAD                   # Atomic active pointer ({"branch":"...","record_id":...})
├── records/
│   ├── main.jsonl         # Active/primary branch (UTF-8 NDJSON, fsynced, tear-safe)
│   └── b001.jsonl         # Minted automatically on append after non-tail checkout
└── blobs/
    └── sha256-<hex>       # CAS externalized payloads (>= 64 KiB by default)
```

`manifest.json` is written once and never rewritten. Normal appends write only to `records/<branch>.jsonl` (and `blobs/` when externalizing large payloads); branch minting appends one line to `branches.jsonl` and atomically updates `HEAD`.

### 2.1 `manifest.json` (`SessionHeader`)

```json
{
  "type": "session",
  "version": 3,
  "id": "8077be34-09fd-4745-bc67-6de50c7789f3",
  "ts": "2026-12-16T12:00:00.000000Z",
  "profile_fingerprint": "sha256:9f86d081...",
  "branches": {
    "main": { "parentBranch": null, "parentRecordId": null, "createdAt": "2026-12-16T12:00:00.000000Z" }
  },
  "HEAD": { "branch": "main" },
  "parent_session": null,
  "parent_profile_fingerprint": null,
  "forked_from": null,
  "fork_boundary": null
}
```

### 2.2 Record Entries (`records/<branch>.jsonl`)

Every record carries `type`, `id`, and `ts` (RFC 3339 Nano UTC):
- **`observation`**: `source` (`"user" | "tool" | "<custom>"`), `ephemeral` (`bool`), `content` (`[]Block`: `text`, `tool_result`, `image`, `blob_ref`).
- **`action`**: `content` (`[]Block`: `thinking`, `text`, `tool_use`), `stop_reason`, `opaque`, `usage`, `error`.
- **`compaction`**: `summary`, `first_kept_id`.

### 2.3 Content-Addressed Blobs (`BlobRef`)

When a `text`, `tool_result`, or media block exceeds `DefaultBlobThreshold` (64 KiB), Layer 0 stores the raw bytes atomically at `blobs/sha256-<hex>` and records a compact `blob_ref` inline:

```json
{
  "type": "blob_ref",
  "sha256": "<64-hex>",
  "mediaType": "text/plain",
  "byteLength": 131072,
  "preview": "first bytes..."
}
```

## 3. Layer 0 Kernel RPC Protocol (Full-Duplex JSONL)

CLI: `relay rpc --profile <effective-profile-dir> --session <session-dir>`.

### 3.1 Ingress Frames (4 Verbs)

1. **`append` (observation)**:
   ```json
   { "id": "req-1", "type": "append", "kind": "observation", "source": "user", "ephemeral": false, "content": "Hello" }
   ```
   *(Tool results use `source: "tool"` with `content: [{"type":"tool_result","tool_use_id":"...","content":"...","is_error":false}]`.)*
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
3. **`trace`** (exact mirror of every entry committed to `records/<branch>.jsonl`):
   ```json
   { "type": "trace", "entry": { "type": "action", "id": "...", ... } }
   ```
4. **`delta`** (real-time streaming increment for `text`, `thinking`, and `tool_use` arguments):
   ```json
   { "type": "delta", "block_index": 0, "block_type": "tool_use", "tool_use_id": "call_1", "tool_name": "shell", "text": "{\"cmd\":" }
   ```
5. **`turn_end`** (emitted whenever Worker transitions `Running -> Idle`):
   ```json
   { "type": "turn_end", "status": "completed | awaiting_tool | aborted | error", "active_leaf_id": "...", "pending_tool_uses": [...], "error": null }
   ```
6. **`error`** (carries `retryable` and parsed RFC `retry_after_ms` on provider errors):
   ```json
   { "type": "error", "id": "req-5", "code": "busy | invalid_frame | not_found | provider_error | rate_limited | invalid_request", "message": "...", "retryable": true, "retry_after_ms": 2000 }
   ```

## 4. Layer 1 External Tool Protocol (`resident-jsonl`)

Managed by Layer 1 (`ext/runtime`) and served canonically via `ext/toolhost.Serve` — never by Layer 0. Configured via `--tools <tools.json>`:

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
    "tools": ["shell"]
  }
]
```

### 4.1 Request & Soft Cancel (Runtime → Tool `stdin`)
- **Call**: `{ "call_id": "call_1", "name": "shell", "input": { "cmd": "ls -la" } }`
- **LSP-style Soft Cancel**: `{ "type": "cancel", "call_id": "call_1" }`

### 4.2 Streaming Progress & Final Response (Tool `stdout` → Runtime)
- **Ephemeral Progress** (optional, zero trace pollution):
  ```json
  { "type": "progress", "call_id": "call_1", "chunk": "compiling...\n" }
  ```
- **Final Result**:
  ```json
  { "call_id": "call_1", "content": "total 16\n...", "is_error": false }
  ```

### 4.3 Lifecycle & Isolation Contracts
- **Soft Cancel with Process-Group Fallback**: On cancellation or timeout, `ext/runtime` sends `{"type":"cancel","call_id":...}` and waits `cancel_grace_ms` (default 200ms). Stateful tools (PTY, MCP) that respond promptly keep their process and state alive; unresponsive tools are terminated via process group (`Setpgid` / Job Object) and lazily restarted on the next call.
- **Cross-Platform `stdin` EOF Cleanup**: Tool processes **MUST** monitor `stdin` for EOF and terminate their own child process groups immediately upon parent exit (including `SIGKILL`).
- **Approval Gating (`ApprovalFunc`)**: `ext/runtime` supports pre-execution gating for side-effecting tools, returning a `tool_result(is_error=true)` control envelope without invoking the handler when denied.

### 4.4 Layer 1 Control-Plane Envelope (`<runtime>`)
Following strict layered encapsulation, Layer 0 treats `tool_result.content` as an opaque string, while Layer 1 cleanly separates **data-plane tool outputs** from **control-plane runtime events** using the canonical `<runtime>` envelope constructed solely via `ext/toolhost.FormatControlEventAttrs` (enforced by `make guard`):

```xml
<runtime event="permission_denied" tool="shell">Tool call rejected by user. Reason: edit staging instead</runtime>
```

Standard Layer 1 `event` values:
- `permission_denied`: Rejected by `ApprovalFunc` (with optional user reason).
- `aborted`: Interrupted via context cancellation / user abort before completion.
- `timeout`: Exceeded configured tool execution timeout.
- `unknown_tool`: No handler registered for the requested tool name.
- `runtime_error`: External `resident-jsonl` process startup, write, or framing/EOF failure.

Any literal `</runtime>` sequence inside the body is escaped so frame boundaries remain unambiguous. Normal command outputs and tool-level execution errors remain unwrapped so models can distinguish execution failures from runtime control signals.
