# `pi` Parity Profile (`@mariozechner/pi-coding-agent` 0.73.1)

A declarative `relay` v3 profile that emits the exact same model-facing `system` prompt and `tools` JSON schemas (`read`, `bash`, `edit`, `write`) as `pi 0.73.1`, with **zero L0/L1 code changes**.

## What matches verbatim

- **System prompt (`system.md`)**: exact output of `pi`'s `buildSystemPrompt(...)` for the 4 default tools (`read`, `bash`, `edit`, `write`), including intro, `Available tools:` snippets, deduplicated `Guidelines:`, and the `Pi documentation` section.
- **Tool definitions (`manifest.json`)**: exact `name`, `description`, and JSON Schema `parameters` (including `required`, `properties`, `description`, and `additionalProperties: false` on `edit`) extracted from `create{Read,Bash,Edit,Write}ToolDefinition(...)`.
- **Wire projection**: `relay`'s `internal/trace/project.go` and `ext/provider/{openai,anthropic}.go` forward `prof.System` and `prof.Manifest.Tools` unchanged.

## Dynamic fields

`pi` injects 5 environment-specific strings at prompt-build time: `PI_README_PATH`, `PI_DOCS_PATH`, `PI_EXAMPLES_PATH`, `DATE` (`YYYY-MM-DD`), and `CWD`. Because `relay` freezes `system.md` deterministically into `profile_fingerprint`, substitute those placeholders in a temporary source copy before running `relay build`:

```bash
./relay build --src /path/to/rendered-pi-profile --out /tmp/pi.profile
```

## Verify parity

`verify_parity.py` captures the live HTTP request emitted by `relay chat` against a local mock `/v1/chat/completions` endpoint and asserts byte-for-byte `system` prompt equality and canonical JSON equality for all 4 `tools`:

```bash
python3 examples/profiles/pi/verify_parity.py \
  --relay ./relay \
  --node /path/to/node \
  --pi-pkg /path/to/@mariozechner/pi-coding-agent
```

## Scope note (prompt parity vs. tool runtime)

This profile guarantees **model-facing input parity** (system prompt + tool schemas). Executing tool calls live inside `relay` still requires tool handlers matching `read`, `bash`, `edit`, and `write` (e.g., via `toolhost` or a thin name/arg adapter).
