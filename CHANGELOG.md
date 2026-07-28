# Changelog

All notable changes to relay are documented here.

## Unreleased

### Changed

- Storage model v2 ([ADR-0002](docs/adr/0002-storage-multibranch.md)): session
  traces move from a single `events.jsonl` (mixed data + pointer events) to
  per-branch `records/<branch>.jsonl` files (pure data) plus an atomic
  `manifest.json` holding HEAD and the branch registry. Records are typed
  structs in `internal/contracts`; the legacy `leaf`, `session_info`, and
  `session` header events are eliminated (egress synthesizes them for protocol
  compatibility). Session layout version bumps to 3; v1/v2 sessions are
  rejected on open, no migration.
- Rewind/navigate/edit now write only the manifest; message appends write only
  the branch file; the first append after a rewind forks implicitly. Fork
  copies the active path into the new session with recordIds unchanged.

### Removed

- `internal/storage/eventlog.go` (v1 event log store) and the provider-gateway
  module.

### Fixed

- CI: gofmt gate and develop-branch triggers.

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
