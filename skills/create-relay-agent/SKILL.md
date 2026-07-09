---
name: create-relay-agent
description: Create or revise relay agent profiles using the current file-contract schema, including model config, SYSTEM.d prompts, components, tools, MCP servers, hooks, skill references, and real validation runs.
license: MIT
compatibility: Requires a relay checkout and a runnable relay binary for validation.
metadata:
  skit:
    version: 0.1.0
    keywords:
      - relay
      - agent-profile
      - file-contract
---

# Create Relay Agent

## When To Use

Use this skill when asked to create, update, audit, or make runnable a relay agent profile. A relay agent is a directory profile under a discoverable agents root, usually `~/.relay/agents/<name>/` or `.relay/agents/<name>/`, and is defined by files rather than plugin code.

## Workflow

1. Inspect the target profile root and the current relay docs before editing:
   - `docs/design/02-agent-profile.md`
   - `docs/design/07-tool.md` when tools or MCP are involved
   - `docs/design/08-hook.md` when hooks are involved
   - existing runnable profiles such as `~/.relay/agents/base` and `~/.relay/agents/minimal`
2. Decide whether to create a directory profile or a single-file profile. Use a directory profile for anything with components, multiple prompt fragments, custom prompts, or inheritance.
3. Create or update the minimal directory shape:
   ```text
   <agent>/
   ├── agent.json
   ├── model.json
   ├── SYSTEM.d/
   ├── components/
   └── prompts/
   ```
   Omit empty optional directories unless they will contain files.
4. Write `agent.json` with identity fields and only real references:
   ```json
   {
     "name": "my-agent",
     "description": "Short purpose.",
     "version": "2026-06-18",
     "extends": "base",
     "skills": ["create-relay-agent"]
   }
   ```
   `extends` and `skills` are optional. Do not put model credentials, endpoints, or runtime behavior in `agent.json`.
5. Write `model.json` with a runtime model alias, not a raw upstream model name unless the runtime registry maps that alias directly:
   ```json
   {
     "model": "reasoning-large",
     "options": {
       "maxTokens": 4096,
       "reasoning": {
         "enabled": true,
         "effort": "high",
         "display": "summary"
       }
     }
   }
   ```
   Add `compaction` only when the agent needs non-default context behavior or custom compaction prompt files.
6. Put durable behavior instructions in sorted `SYSTEM.d/*.md` fragments. Use numeric prefixes such as `00-identity.md`, `10-security.md`, `20-environment.md`, `30-task-execution.md`. Keep environment/tool descriptions aligned with the actual components declared.
7. Add capabilities as components. Each `components/<name>/` may contain:
   - `tools.json` for native tool runtimes.
   - `mcps.json` for MCP connections.
   - `hooks.json` for lifecycle policy.
   Component names are overlay units: a child profile replacing `components/pty` must restate the complete intended component.
8. For native tools, declare the runtime process and tool schemas in `components/<name>/tools.json`:
   ```json
   {
     "toolRuntimes": {
       "my-runtime": {
         "type": "resident-jsonl",
         "command": "/absolute/or/profile-relative/run",
         "args": [],
         "env": {},
         "tools": {
           "my_tool": {
             "description": "Do one concrete thing.",
             "parameters": {
               "type": "object",
               "properties": {
                 "input": { "type": "string" }
               },
               "required": ["input"]
             }
           }
         }
       }
     }
   }
   ```
   The tool process must speak relay's JSONL tool runtime protocol: kernel sends `{"type":"call","name":"...","arguments":{...}}`; runtime responds with `start`, zero or more `delta`, then `done` or `error`.
9. For MCP, write only connection config in `components/<name>/mcps.json`; do not duplicate tools statically:
   ```json
   {
     "mcpServers": {
       "server": {
         "type": "stdio",
         "command": "server-command",
         "args": ["--stdio"],
         "env": {}
       }
     }
   }
   ```
10. For hooks, write `components/<name>/hooks.json` and keep approval or policy outside the kernel. Tool approval is a `PreToolUse` hook behavior, not a kernel primitive.
11. If the agent references skills, install or create them in a discoverable store:
   - project: `.relay/skills/<name>/` or project `skills/<name>/`
   - user: `~/.relay/skills/<name>/`
   - system: `/etc/relay/skills/<name>/`
   Use `agent.json` references such as `"skills": ["code-review"]` or `{ "name": "local", "path": "./skills/local" }`. Use `preload: true` only for skills that must be in the initial system prompt.
12. Validate with progressively stronger checks:
   - JSON parse: `jq . <file>` for every JSON file when `jq` exists, otherwise `python -m json.tool <file>`.
   - Build if code changed: `go test ./...`.
   - Materialize/startup smoke: `./relay --agent <name> --mode print "Reply exactly: RELAY_AGENT_SMOKE_OK"` or `./relay --agent <name> --mode rpc`.
   - For tool agents, run a real prompt that must call the declared tool and verify the tool result appears in egress or session history.

## Rules

- Keep the profile declarative. Execution logic belongs in external tool, hook, MCP, or model services.
- Keep model credentials, endpoints, and protocol mappings in `$RELAY_HOME/models/registry.json` or `RELAY_MODEL_REGISTRY`, not in the agent profile.
- Do not copy skill directories into an agent profile. Profiles reference skills; relay materialization writes `registry/skills.json` and appends the available skill list to `system.md`.
- Do not rely on old ingress names such as `ingress`, `replay`, `model_change`, or `model_options_change`. Current caller/kernel frames are `prompt`, `history`, and `configure`.
- Do not add approval UI assumptions to the profile. Use hooks for policy and blocking.
- Prefer extending a known runnable base profile when creating specialized agents. Create a fully standalone profile only when the closure must be explicit for testing or distribution.
- Treat empty prompt fragments as placeholders only when an existing profile convention needs them; otherwise omit them.

## Output

When finished, report:

- profile path and whether it is standalone or extends another profile
- files created or changed
- model alias and declared capabilities
- exact validation commands and results
- any external prerequisites that remain, such as missing model aliases, tool binaries, MCP credentials, or environment variables
