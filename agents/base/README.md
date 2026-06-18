Base runnable coding profile for the current relay-go kernel.

This directory is a runnable profile root using the current declarative schema:

- `SYSTEM.d/`
- `model.json`
- `components/pi-tools/tools.json`

It is intended for:

- end-to-end reference testing
- bootstrapping a session through the `relay` CLI or `relay-kernel` RPC entry
- demonstrating a runnable profile closure with a real external provider and pi-style local coding tools

`model.json` declares the model alias and agent-level model options. API channels and credentials live in the global Provider Gateway config.
`components/pi-tools/tools.json` declares a resident JSONL runtime exposing four pi-aligned tools: `read`, `write`, `edit`, and `bash`. The runtime is an external process; the relay-go kernel only launches it through the file contract and JSONL IPC.

The system prompt is synthesized from `SYSTEM.d/` in sorted order. `SYSTEM.d/` is maintained directly by the profile as markdown fragments:

- `00-identity-and-metainfo.md`
- `10-security.md`
- `20-environment.md`
- `30-task-execution-guidelines.md`
- `40-sole-and-tone.md`
- `50-memory.md`
