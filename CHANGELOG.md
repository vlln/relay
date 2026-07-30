# Changelog

All notable changes to relay are documented here.

## v0.3.0 - 2026-07-30

This release migrates relay's external protocol from a custom JSONL ingress/egress
format to the Agent Client Protocol v1 (ACP), a JSON-RPC 2.0 / NDJSON standard
shared among agent runtimes. The internal kernel engine and all existing session
storage remain compatible — sessions created by v0.2.x open and operate normally
under the new protocol. **Breaking:** `--mode rpc` is no longer the recommended
external interface; use `--mode acp`. The rpc mode is retained internally for
testing but removed from the help text.

### Added

- `--mode acp`: ACP v1 JSON-RPC 2.0 server over stdio, implementing the full
  method set (`initialize`, `session/new`, `session/load`, `session/prompt`,
  `session/cancel`, `session/set_config_option`, `_relay/rewind`,
  `_relay/navigate`, `_relay/edit`, `_relay/tree`, `_relay/fork`).
- `session/request_permission` reverse request: PreToolUse hook bridges to the
  client for permission approval before tool execution.
- `_relay/compaction` notification: emitted during turn and on load replay when
  compaction events are encountered.
- `internal/acp` package: production frame layer, server, replay mapping, and
  turn bridge (spike-validated design, 9/9 PASS).
- e2e ACP test harness (14 tests covering the full method set) with fake model
  server integration.

### Changed

- `--mode rpc` removed from help text; the internal ingress/egress pipeline is
  retained for the ACP turn bridge and test session fabrication.
- Fork lineage: `parentSession` now stores the session ID (UUID) instead of the
  absolute session directory path (BL-0003).
- Model-stream diagnostic output (`kernel/model-stream.jsonl`) is now gated on
  `RELAY_KERNEL_DEBUG=1` (BL-0006).
- Design doc `11-kernel-io.md` marked superseded by ACP v1.

### Fixed

- `frame.Result any + omitempty` bug: empty result objects (`{}`) were dropped
  from the wire, violating JSON-RPC response shape. Result/Params now use
  `json.RawMessage`.
- Session/new race: concurrent first calls could bypass the once-per-process
  binding check. Decision and creation now hold the state lock.

## v0.2.1 - 2026-07-29

Hotfix for the v0.2.0 release pipeline. The `v0.2.0` tag was withdrawn before
any artifacts were published (release workflows failed on their first real
run); this patch carries the same changes with a working pipeline.

### Fixed

- Release workflows: remove leftover provider-gateway build/publish legs (the
  module was dropped in this release) that failed every binary and image job.
- Release binaries matrix: drop the windows-amd64 target. `internal/ipc`
  relies on Unix process APIs (`Socketpair`, `Wait4`, process groups), so
  Windows builds never succeeded; Windows support is now tracked as backlog
  work instead of a broken artifact.
- Container image: bump the Go toolchain to 1.26.5 (go.mod and Dockerfile) to
  clear CRITICAL/HIGH stdlib CVEs found by the release image vulnerability
  scan.
- CI: add a cross-compile gate for all release targets so matrix breakage is
  caught before tagging.

## v0.2.0 - 2026-07-29

This release replaces the session storage model with a multi-branch records +
manifest design, and hardens the rpc protocol and tree egress. **Breaking:**
sessions created by v0.1.0-beta (layout version 2, `events.jsonl`) are rejected
on open (`unsupported session layout version`); no migration is provided.

### Added

- Black-box e2e suite (`tests/e2e`): drives the built binary over the rpc
  JSONL protocol against a hermetic fake model server, covering record purity,
  rewind/navigate/edit, implicit branching, fork, model-state folding, resume,
  and legacy-layout rejection.

### Changed

- Storage model v2 ([ADR-0002](docs/adr/0002-storage-multibranch.md)): session
  traces move from a single `events.jsonl` (mixed data + pointer events) to
  per-branch `records/<branch>.jsonl` files (pure data) plus an atomic
  `manifest.json` holding HEAD and the branch registry. Records are typed
  structs in `internal/contracts`; the legacy `leaf`, `session_info`, and
  `session` header events are eliminated (egress synthesizes them for protocol
  compatibility). Session layout version bumps to 3.
- Rewind/navigate/edit now write only the manifest; message appends write only
  the branch file; the first append after a rewind forks implicitly. Fork
  copies the active path into the new session with recordIds unchanged.
- rpc loop: steer messages are queued until the turn boundary, aborted turns
  are classified separately from errors, and the loop continues after aborted
  turns.
- Tree egress exposes leaf nodes, restores pi-compatible raw tree output, and
  projects prompt-only session trees; fork ingress uses the active path.

### Fixed

- Batched tool result messages.
- Base agent profile no longer references a skill that is not shipped with the
  repository (fresh installs could fail to start with "skill not found").
- CI: gofmt gate and develop-branch triggers.

### Removed

- `internal/storage/eventlog.go` (v1 event log store) and the provider-gateway
  module.

## v0.1.0-beta - 2026-06-18

This is the first beta release of relay as a minimal single-agent kernel for
file-defined agents.

The release establishes the core runtime shape: a thin CLI caller, a single
agent kernel, file-based agent profiles, provider gateway integration, external
tool runtimes, lifecycle hooks, skill discovery, session traces, branching
events, context projection, and compaction support.

It also includes built-in agent profiles under `./agents`. `base` provides the
pi-aligned coding tool surface (`read`, `write`, `edit`, `bash`), while `pty`
keeps the PTY-oriented tool contract (`pty_exec`, `pty_wait`, `pty_fork`,
`pty_list`). Users can install these profiles into their own Relay home and
customize them there.

The project documentation was reorganized around a GitHub-facing README and a
design document set under `docs/design/`. CI now covers kernel and provider
gateway tests, vet, builds, container smoke tests, release image publishing, and
release binary archives.
