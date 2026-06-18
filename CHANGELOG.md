# Changelog

All notable changes to relay-go are documented here.

## v0.1.0-beta - 2026-06-18

This is the first beta release of relay-go as a minimal single-agent kernel for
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
