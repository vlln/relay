# Preset Profiles

Ready-to-compile starter profiles for `relay build`. Swap providers/models by editing `manifest.json` or creating a child profile with `"extends": "../coding"`.

| Profile | Tools | Included context | Use case |
| --- | --- | --- | --- |
| `coding/` | `fs`, `shell`, `web` | `AGENTS.md`, `skills/code-review/SKILL.md` (indexed by `location` + `sha256`, read directly) | Day-to-day repository editing and debugging |
| `freehand/` | `shell` (`bash` only) | Minimal descriptive `system.md` | Free-form shell exploration with zero prescribed workflow |
| `pi/` | `read`, `bash`, `edit`, `write` (verbatim `pi 0.73.1` schemas) | Verbatim `pi 0.73.1` `system.md` template | Model-facing prompt and tool-schema parity with `pi` |
| `pty/` | `pty` (`pty_open`, `pty_send`, `pty_read`, `pty_list`, `pty_close`) | Interactive PTY `system.md` | Stateful REPLs, debuggers, and TUI sessions |
| `readonly/` | `read_file`, `glob`, `grep` | Strict read-only `system.md` | Safe code review and Q&A without write/exec tools |

Build and run a preset:

```bash
./relay build --src examples/profiles/coding --out /tmp/coding.profile --context ./AGENTS.md
./relay chat --profile /tmp/coding.profile --session /tmp/sess -p "Summarize README.md"
```
