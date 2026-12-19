# `pi` Parity Profile (`@mariozechner/pi-coding-agent` 0.73.1)

A declarative `relay` v3 profile plus an opt-in Layer 2 tool server (`ext/relay-tool-pi/`) matching `pi 0.73.1` with **zero L0/L1 code changes**.

## What matches verbatim

- **System prompt (`system.md`)**: exact output of `pi`'s `buildSystemPrompt(...)` for the 4 default tools (`read`, `bash`, `edit`, `write`), including intro, `Available tools:` snippets, deduplicated `Guidelines:`, and the `Pi documentation` section.
- **Tool definitions (`manifest.json`)**: exact `name`, `description`, and JSON Schema `parameters` (including `required`, `properties`, `description`, and `additionalProperties: false` on `edit`) extracted from `create{Read,Bash,Edit,Write}ToolDefinition(...)`.
- **Wire projection**: `relay`'s `internal/trace/project.go` and `ext/provider/{openai,anthropic}.go` forward `prof.System` and `prof.Manifest.Tools` unchanged.
- **Tool runtime (`ext/relay-tool-pi/`)**: standalone `resident-jsonl` server built on `ext/toolhost` implementing `read` (1-indexed `offset`/`limit`, 2000-line / 50KB head truncation), `bash` (`timeout` in seconds, 2000-line / 50KB tail truncation to temp file), `edit` (non-overlapping unique `edits[].oldText` matched against the original file, preserving BOM/CRLF), and `write` (auto `MkdirAll`). `relay-tool-pi --list-tools` matches `manifest.json` `tools` identically.

## Dynamic fields

`pi` injects 5 environment-specific strings at prompt-build time: `PI_README_PATH`, `PI_DOCS_PATH`, `PI_EXAMPLES_PATH`, `DATE` (`YYYY-MM-DD`), and `CWD`. Because `relay` freezes `system.md` deterministically into `profile_fingerprint`, substitute those placeholders in a temporary source copy before running `relay build`:

```bash
./relay build --src /path/to/rendered-pi-profile --out /tmp/pi.profile
go build -o /tmp/relay-tool-pi ./ext/relay-tool-pi
```

## Verify parity

`verify_parity.py` captures the live HTTP request emitted by `relay chat` against a local mock `/v1/chat/completions` endpoint and asserts byte-for-byte `system` prompt equality and canonical JSON equality for all 4 `tools`:

```bash
python3 examples/profiles/pi/verify_parity.py \
  --relay ./relay \
  --node /path/to/node \
  --pi-pkg /path/to/@mariozechner/pi-coding-agent
```
