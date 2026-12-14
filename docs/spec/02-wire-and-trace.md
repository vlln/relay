# Relay v2 Wire Protocols & Data Contracts

**Status**: Draft Specification (v2)  
**Scope**: Normative JSON schemas for `EffectiveProfile`, `events.jsonl`, RPC ingress/egress frames, and external `resident-jsonl` tools. All conformance tests validate strictly against this document.

---

## 1. Frozen `EffectiveProfile` & `profile_fingerprint`

The kernel runtime never reads raw `SYSTEM.d/`, `extends` inheritance chains, or `skills/` directories. It only loads a **compiled, immutable profile directory** containing:

```
<effective-profile-dir>/
├── manifest.json    # Canonical profile configuration (no comments, UTF-8)
└── system.md        # Compiled system prompt text (optional if empty)
```

### 1.1 `manifest.json` Schema

```json
{
  "version": 2,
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
      "name": "shell",
      "command": "./bin/relay-tool-shell",
      "args": [],
      "cwd": ".",
      "env": {},
      "timeout_ms": 60000,
      "declarations": [
        {
          "name": "bash",
          "description": "Execute a shell command.",
          "parameters": { "type": "object", "properties": { "cmd": { "type": "string" } }, "required": ["cmd"] }
        }
      ]
    }
  ]
}
```

*Note*: API keys themselves are **never** embedded in `manifest.json`; only the environment variable name (`api_key_env`) is declared so `profile_fingerprint` contains no secrets.

**Provider HTTP Endpoints** (`base_url` trailing `/v1` is normalized to avoid `/v1/v1` duplication):
- `anthropic`: `POST {base_url}/v1/messages` (`stream: true`)
- `openai_chat`: `POST {base_url}/v1/chat/completions` (`stream: true`, `stream_options.include_usage: true`)
- `openai_responses`: `POST {base_url}/v1/responses` (`stream: true`)

### 1.2 `profile_fingerprint` Algorithm

`profile_fingerprint` is a deterministic `sha256:<hex>` digest computed over the canonicalized profile content:
1. Canonicalize `manifest.json` using RFC 8785 (JCS — lexicographically sorted object keys, no extraneous whitespace).
2. Read `system.md` raw bytes (empty byte slice if absent).
3. Compute:
   ```
   SHA256("relay-profile-v2\n" || jcs(manifest.json) || "\n---\n" || bytes(system.md))
   ```
4. On session resume, the kernel **MUST** verify that the loaded `EffectiveProfile` fingerprint matches `session.profile_fingerprint` in `events.jsonl`; mismatch is a fatal startup error.

---

## 2. Session Trace (`events.jsonl`) Schema

Format: UTF-8 NDJSON (one JSON object per line, `\n`-terminated, fsynced on append). Incomplete trailing lines on crash recovery are ignored (tear-safe). `relay rpc` acquires a non-blocking OS-level exclusive lock on `<session-dir>/.lock` (`flock` on Unix, `LockFileEx` on Windows) so two live runtimes cannot corrupt the same session; the OS releases the lock automatically even on `SIGKILL`. Read-only commands (`relay project`, `relay fork -from`) do not acquire the write lock.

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

- `id`: session identifier (defaults to the `-session` directory basename).
- When created via `relay fork`:
  - `parent_session`: source session ID (string).
  - `parent_profile_fingerprint`: source session's `profile_fingerprint` (string, `null` for non-forked sessions).
  - `forked_from`: source entry ID in `parent_session` where the fork occurred.
  - `fork_boundary`: ID of the last copied entry inside **this** session (loss-mask boundary: `<= fork_boundary` is inherited context, `> fork_boundary` is on-policy).

### 2.2 Common Envelope for Entries (Lines 2+)

Every non-header entry carries:
- `type`: `"observation" | "action" | "compaction" | "leaf"`
- `id`: unique 8–16 char hex/UUID string within the session
- `parent_id`: parent entry `id`, or `null` if direct child of `session` root
- `ts`: RFC 3339 Nano UTC timestamp

### 2.3 `observation`

```json
{
  "type": "observation",
  "id": "e1a2b3c4",
  "parent_id": null,
  "ts": "2026-12-13T18:00:01.000000Z",
  "source": "user",
  "ephemeral": false,
  "content": [
    { "type": "text", "text": "Inspect the build failure." }
  ]
}
```

- `source`: non-empty string (`"user"`, `"tool"`, `"worker:42"`, `"cron:daily"`, etc.).
- `ephemeral`: boolean, always serialized explicitly (`false` or `true`) on `observation` entries.
- `content`: array of typed blocks (`text`, `tool_result`, `image`, etc.). Tool results use `source: "tool"` with blocks:
  ```json
  { "type": "tool_result", "tool_use_id": "call_1", "content": "...", "is_error": false }
  ```

### 2.4 `action`

```json
{
  "type": "action",
  "id": "f5e6d7c8",
  "parent_id": "e1a2b3c4",
  "ts": "2026-12-13T18:00:03.250000Z",
  "content": [
    { "type": "thinking", "text": "...", "signature": "..." },
    { "type": "text", "text": "Running tests now." },
    { "type": "tool_use", "id": "call_1", "name": "bash", "input": { "cmd": "go test ./..." } }
  ],
  "stop_reason": "tool_use",
  "response_id": "msg_01...",
  "usage": {
    "input": 1200,
    "output": 140,
    "cache_read": 800,
    "cache_write": 0,
    "total_tokens": 1340
  },
  "error": null
}
```

### 2.5 `compaction`

```json
{
  "type": "compaction",
  "id": "c9d0e1f2",
  "parent_id": "f5e6d7c8",
  "ts": "2026-12-13T18:05:00.000000Z",
  "summary": "Condensed summary of prior work...",
  "first_kept_id": "e1a2b3c4"
}
```

### 2.6 `leaf`

```json
{
  "type": "leaf",
  "id": "a1b2c3d4",
  "parent_id": "f5e6d7c8",
  "ts": "2026-12-13T18:06:00.000000Z",
  "target_id": "e1a2b3c4"
}
```

---

## 3. Kernel RPC Protocol (Full-Duplex JSONL)

Transport-agnostic NDJSON framing (default: `stdin` → kernel, `stdout` → caller). Every ingress frame may include an opaque `"id"` string; the kernel echoes `"id"` on the corresponding acknowledgement or error frame. Closing `stdin` (EOF) or sending `SIGTERM`/`SIGINT` waits for clean convergence and exits gracefully.

**CLI Invocation**: `relay rpc -profile <effective-profile-dir> -session <session-dir>` (see also `relay build`, `relay fork`, `relay project`, `relay chat`).

### 3.1 Ingress Frames (4 Verbs)

1. **`append` (observation)**:
   ```json
   { "id": "req-1", "type": "append", "kind": "observation", "source": "user", "ephemeral": false, "content": "Hello" }
   ```
   *(Shorthand: `content` may be a plain string — normalized to `[{"type":"text","text":"..."}]` — or a block array. `kind` defaults to `"observation"`, `source` defaults to `"user"`, `ephemeral` defaults to `false`.)*
2. **`append` (compaction)**:
   ```json
   { "id": "req-2", "type": "append", "kind": "compaction", "summary": "...", "first_kept_id": "e1a2b3c4" }
   ```
3. **`run`**:
   ```json
   { "id": "req-3", "type": "run" }
   ```
4. **`abort`**:
   ```json
   { "id": "req-4", "type": "abort" }
   ```
5. **`checkout`**:
   ```json
   { "id": "req-5", "type": "checkout", "target_id": "e1a2b3c4" }
   ```

### 3.2 Egress Frames

1. **`ready`** (emitted once after session load; historical entries are **not** replayed over RPC — clients read `<session-dir>/events.jsonl` directly for history. `active_leaf_id` is `null` on a fresh session):
   ```json
   { "type": "ready", "session_id": "...", "profile_fingerprint": "sha256:...", "active_leaf_id": null }
   ```
2. **`ack`** (echoes `id` and verb-specific metadata: `append` → `queued`, `run` → `already_running`, `abort` → `aborted`, `checkout` → `active_leaf_id`):
   ```json
   { "type": "ack", "id": "req-1", "verb": "append", "queued": true }
   ```
3. **`trace`** (exact mirror of every entry committed to `events.jsonl`):
   ```json
   { "type": "trace", "entry": { "type": "observation", "id": "...", ... } }
   ```
4. **`delta`** (optional real-time streaming token/thinking/tool-input increment during inference):
   ```json
   { "type": "delta", "block_index": 0, "block_type": "text", "text": "Running" }
   ```
5. **`turn_end`** (emitted whenever Worker transitions `Running -> Idle`):
   ```json
   { "type": "turn_end", "status": "completed | aborted | error", "active_leaf_id": "...", "error": null }
   ```
6. **`error`** (protocol parse error, invalid `checkout` while running, or non-fatal diagnostic):
   ```json
   { "type": "error", "id": "req-5", "code": "busy | invalid_frame | not_found | provider_error", "message": "..." }
   ```

---

## 4. External Tool Protocol (`resident-jsonl`)

Every external tool runtime is a long-lived child process launched by the kernel (one process per `tools[]` entry in `manifest.json`) communicating strictly over NDJSON on `stdin` / `stdout`. `stderr` is forwarded to diagnostic logs only.

### 4.1 Request (Kernel → Tool `stdin`)

```json
{ "call_id": "call_1", "name": "bash", "input": { "cmd": "ls -la" } }
```

### 4.2 Response (Tool `stdout` → Kernel)

```json
{ "call_id": "call_1", "content": "total 16\n...", "is_error": false }
```

### 4.3 Lifecycle, Ordering & Cross-Platform Isolation
- **Process-group isolation**: Tool processes are started in their own process group (`Setpgid` on Unix; Job Object on Windows). On `abort` or tool timeout (`timeout_ms`), the kernel kills the entire process group and restarts the tool process lazily on the next call.
- **Cross-platform `stdin` EOF cleanup contract**: Because the OS unconditionally closes the pipe write end whenever `relay` exits (including `SIGTERM` or `SIGKILL`), tool processes **MUST** monitor `stdin` asynchronously for EOF, immediately cancel any active execution, terminate their own child process groups, and exit cleanly. This guarantees leak-free cleanup across Linux, macOS, and Windows without OS-specific parent-death syscalls.
- **Deterministic serial execution**: Multiple `tool_use` blocks in a single `action` are executed strictly in emitted order by the kernel. Because the kernel never inspects tool `input` semantics, serial execution structurally eliminates cross-tool side-effect races (such as concurrent edits to the same file or `write` followed by `bash`) and preserves 100% deterministic replay.
- **Zero semantic inspection**: The kernel never inspects or rewrites tool `input` or `content` semantics.
