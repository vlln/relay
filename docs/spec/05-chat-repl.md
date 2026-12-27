# Relay v3 Reference Chat REPL Contract

**Status**: Specification (v3)  
**Scope**: Testable behavioral invariants for `ext/chat` (`relay chat`, `relay resume`). Visual styling details (colors, glyph aesthetics) are intentionally out of scope.

## 1. Boundary & Non-Goals

- `ext/chat` is a **minimal, zero-dependency reference host** in Layer 1 (`shell` layer). It MUST NOT import `internal/kernel` directly, MUST NOT introduce third-party dependencies, and MUST stay within the `ext/` 1,000-line per-file cap.
- Output uses **native terminal scrollback** only. Full-screen alternate buffers (`?1049h`) and TUI frameworks are out of scope.

## 2. Terminal Input & POSIX TTY Invariants

1. **Raw Mode & Bracketed Paste Lifecycle**: On a TTY, the line editor enables raw mode and bracketed paste (`\x1b[?2004h`) during input and restores cooked mode and `\x1b[?2004l` cleanly on exit or handoff. Multi-line bracketed pastes exceeding 8 lines fold inline to `[pasted N lines]` while preserving the full pasted payload.
2. **Non-Blocking Bare `Esc` Detection**: Escape-sequence disambiguation on real POSIX TTY file descriptors MUST use `select(2)` (`waitTTYReadable` with `EINTR` retry and a 35ms timeout) rather than `os.File.SetReadDeadline`, so a standalone `Esc` keypress resolves immediately instead of blocking for a second byte.
3. **Multiline Input & Empty Enter**: `\` + Enter and Shift+Enter (CSI u `\x1b[13;2u`) insert newlines with CJK wide-character width accounting. Pressing Enter on an empty prompt is a no-op.
4. **Exclusive Stdin Handoff (`readCtrl`)**: While an inline sub-prompt (e.g. approval prompt or `/resume` session picker) owns the terminal, the main REPL reader pauses and yields exclusive stdin access, then resumes cleanly once the sub-prompt exits.
5. **Completion**: Tab completion supports slash commands, `/resume` saved sessions, and `/checkout` node short IDs across all branches (including `root`, deduplicated).

## 3. Streaming Renderer & Timing Invariants

1. **200ms TTFT Waiting Grace Period**: `StartWaiting()` MUST remain silent for the first 200ms and render the waiting indicator promptly once the 200ms timer fires (not quantized to a coarser ticker interval), clearing cleanly on the first streamed token or `ClearLive()`.
2. **Mid-Turn Input Buffering**: `PauseForInput()` / `ResumeFromInput()` MUST buffer concurrent streaming output and thinking updates without dropping tokens or racing under `go test -race`.

## 4. Session Switching & Branching Invariants

1. **Interactive Picker vs. Non-TTY Fallback**:
   - `relay resume` (no positional target) and REPL `/resume` (no argument) open an inline, filterable session picker on a TTY showing relative time, turn count, and first-user-prompt preview (8-row scrollable window with wrap-around, CJK-safe clipping, `Esc`/`Ctrl+C` cancel, `Backspace`/`Ctrl+U` filter recovery, and resilience against corrupted sibling session directories).
   - In non-TTY environments or `-p` mode, `relay resume` (no target) automatically resumes the most recent session under `<workDir>/.relay/sessions`, or exits non-zero with `"no previous session found"` when none exists.
   - Combining a positional target with `--resume` exits with usage code `2`.
2. **Atomic Lock Rollback on `/resume`**: Switching sessions via `/resume` MUST acquire the target session's OS lock before replacing the active session. If the target is locked or fails to open, the REPL MUST roll back cleanly (`stayed on current session`) and remain usable on the original session.
3. **Fresh `/new` & Full-Tree `/tree`**: `/new` starts a fresh session directory; `/tree` renders the full branch DAG (preserving future nodes after `/checkout`, folding histories longer than 28 entries with `earlier entries`, and marking compaction entries with `≈`).
