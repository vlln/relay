PTY-based runnable profile for the current relay-go kernel.

This directory is a runnable profile root using the current declarative schema:

- `SYSTEM.d/`
- `model.json`
- `components/pty/tools.json`

It is intended for:

- end-to-end reference testing
- bootstrapping a PTY-backed session through the `relay` CLI or `relay-kernel` RPC entry
- demonstrating the smallest runnable profile closure with a real external provider and a default privileged PTY

`model.json` declares the model alias and agent-level model options. API channels and credentials live in the global Provider Gateway config.
`components/pty/tools.json` declares the resident PTY runtime and the PTY tool schemas. The runtime is an external process; the relay-go kernel only launches it through the file contract and JSONL IPC.

The system prompt is synthesized from `SYSTEM.d/` in sorted order. `SYSTEM.d/` is maintained directly by the profile as markdown fragments:

- `00-identity-and-metainfo.md`
- `10-security.md`
- `20-environment.md`
- `30-task-execution-guidelines.md`
- `40-sole-and-tone.md`
- `50-memory.md`
