<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/relay-logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/relay-logo.svg" />
    <img src="docs/assets/relay-logo.svg" alt="relay" width="320" />
  </picture>
</p>
<p align="center">
  An embeddable, <strong>zero-dependency</strong> AI agent microkernel in pure Go —
  <strong>1.2k-line</strong> WASM-ready core, <strong>8.5 MiB</strong> static binary (<code>-tags no_ext</code> for core-only), <strong>TLA+</strong> verified.
</p>
<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#benchmarks">Benchmarks</a> ·
  <a href="#architecture">Architecture</a> ·
  <a href="#specs--verification">Specs</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/bench-summary-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/bench-summary.svg" />
    <img src="docs/assets/bench-summary.svg" alt="relay vs jcode, fx, dsh, and pi: 3x2 orthogonal performance matrix (install size, CLI startup, 1-session and per-extra-session RAM, 10^6 cold disk open, and fork disk delta)" width="100%" />
  </picture>
</p>

## How it works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/primitives-dag-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/primitives-dag.svg" />
    <img src="docs/assets/primitives-dag.svg" alt="relay 4 core control verbs DAG" width="100%" />
  </picture>
</p>
<p align="center"><em>Every session change reduces to four verbs over a Git-style append-only branch DAG—<code>checkout</code> + <code>append</code> forks without copying history.</em></p>

<details>
<summary>Time-travel branching diagram</summary>
<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/branching-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/branching.svg" />
    <img src="docs/assets/branching.svg" alt="Time-travel branching DAG with zero-copy fork" width="100%" />
  </picture>
</p>
</details>

## Quick start

**Prerequisites:** Go `1.26.1+` (matching `go.mod`; zero third-party module dependencies).

```bash
make build                            # single static binary (all built-in tools included)
export OPENAI_API_KEY="sk-..."        # or ANTHROPIC_API_KEY / DEEPSEEK_API_KEY
./relay                               # interactive session (auto-loads AGENTS.md & skills)
./relay "Fix the failing tests"       # one-shot prompt
```

<p align="center">
  <img src="docs/assets/chat-demo.svg" alt="relay chat TTY output: tool call, /checkout, fork, and /tree" width="88%" />
</p>
<p align="center"><em>Tool call, <code>/checkout</code>, fork, and <code>/tree</code> in <code>relay chat</code>.</em></p>

<details>
<summary>Sessions, flags, tools & environment</summary>

```bash
./relay chat                                # interactive session (bare relay defaults to chat)
./relay -p "Fix the failing tests"          # -p boolean one-shot mode (never swallows trailing flags)
git diff | ./relay -p                       # bare -p (or `relay -p -`) reads the prompt from piped stdin
./relay chat "Fix the failing tests" -m openai_chat/gpt-4o   # -m/--model and flags may follow positional prompt
./relay resume                              # interactive session picker on TTY (auto-resumes latest in non-TTY / -p)
./relay --resume task-alpha "Continue this" # resume by number / exact name / prefix (or `relay resume [target]`)
./relay chat --session task-alpha           # --session also accepts saved session number/name (paths still work)
./relay chat -C ./sub --thinking medium     # -C alias for --cwd; default Relay prompt + 4-tool minimal preset
./relay help chat                           # grouped help (also `relay help <command>`)
```

Interactive session highlights: `/new` starts a genuinely fresh session (resetting context), `/resume [#|name]` opens an inline filterable session picker with summaries (and Tab completion) or switches directly with OS-lock rollback on failure, `/model [proto/]model` and `/thinking [level]` (`off|low|medium|high`) switch model or reasoning effort on a forked session, `/compact [focus]` runs structured LLM handoff compaction (pluggable via `$RELAY_COMPACT`, with heuristic fallback), `/tree` renders the full branch tree (preserving future nodes after `/checkout`), and `/checkout <id|root>` moves HEAD across branches. On a TTY, the minimal reference REPL also supports multiline input, dropdown Tab completion, mid-turn steer output buffering, and a 200ms waiting indicator while preserving native terminal scrollback. With `--approve ask`, answering `always` auto-approves only the exact shell command (or that specific non-shell tool) for the current session — never all future shell commands.

Zero-config startup defaults to a self-contained Relay system prompt (`operating inside relay`, date + CWD only) plus the minimal 4-tool preset (`read`, `bash`, `edit`, `write`). It never probes `PATH` for or references external agent installations such as pi. Auto-discovers `AGENTS.md` (including nested subdirectory `AGENTS.md` on first file access) and zero-copy skills from `~/.agents/skills/`, `.agents/skills/`, or `.relay/skills/` (project overrides global; symlinks supported; indexed by path + SHA-256 without copying into cached profiles; invoke explicitly with `/skill:<name>`). Composable `--tool-sets`: `fs,shell,pty,subagent,web,pi` (pass `--tool-sets` explicitly to override the default `pi` tool set).

Supported environment variables: `ANTHROPIC_API_KEY` (`ANTHROPIC_BASE_URL`), `OPENAI_API_KEY` (`OPENAI_BASE_URL`), `DEEPSEEK_API_KEY` (`DEEPSEEK_BASE_URL`), `RELAY_HOME` (default `~/.relay`, optional `~/.relay/config.json`), and `RELAY_DAEMON` (default Unix socket for `--daemon`).
</details>

<details>
<summary>Editor integration (<code>relay acp</code>) & multi-window daemon (<code>relay serve</code>)</summary>

```bash
# ACP v1 over stdio (Zed, JetBrains, toad) — zero-config or with --profile / --model
./relay acp --tool-sets pi

# Optional multi-session Unix-socket daemon (shared HTTP/2 pool, ~110 KiB/session, idle hibernation)
./relay serve --socket ~/.relay/relay.sock --idle-ttl 5m
export RELAY_DAEMON=~/.relay/relay.sock
./relay chat                                # attaches to daemon automatically
```

<details>
<summary>Optional <code>~/.relay/config.json</code> example</summary>

```json
{
  "provider": {
    "protocol": "anthropic",
    "base_url": "https://api.anthropic.com",
    "model": "claude-sonnet-4-5",
    "api_key_env": "ANTHROPIC_API_KEY"
  },
  "thinking": "medium",
  "hooks": {
    "pre_tool_use": [{"matcher": "bash", "command": "sh -c 'cat >/dev/null'"}],
    "turn_end": [{"command": "sh -c 'cat >/dev/null'"}]
  },
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."]
    },
    "remote-api": {
      "url": "https://example.com/mcp",
      "headers": {"Authorization": "Bearer ${API_TOKEN}"}
    }
  }
}
```

Project-level `<workDir>/.relay/config.json` also supports `hooks` (`pre_tool_use` non-zero exit blocks the tool call; `post_tool_use` and `turn_end` log warnings only on non-zero exit) and `mcpServers` (also auto-loaded from `<workDir>/.mcp.json`; project overrides global; disable with `--no-mcp`). CLI `--thinking` overrides `config.json`.
</details>
</details>

<details>
<summary>Reproducible profiles & all commands (build, rpc, fork, project, verify, MCP)</summary>

```bash
# Compile a frozen, fingerprinted EffectiveProfile
./relay build --src examples/profiles/coding --out ./my-agent.profile --context ./AGENTS.md
./relay chat --profile ./my-agent.profile --session ./sess -p "Summarize README.md"

# Headless microkernel RPC, trace branching, dataset projection & offline verification
./relay rpc --profile ./my-agent.profile --session ./sess
./relay fork --from ./sess --to ./sess-b --profile ./my-agent.profile
./relay project --profile ./my-agent.profile --session ./sess --mode dataset
./relay verify --session ./sess --profile ./my-agent.profile

# MCP bridge (via multicall symlink from `make build-ext`)
make build-ext
./bin/relay-mcp --list-tools -- npx -y @modelcontextprotocol/server-filesystem .
```
</details>

<details>
<summary>Embed in Go</summary>

```go
drv, _, err := driver.Open(driver.OpenOptions{
	Profile:  prof,
	Provider: prov, // Anthropic, OpenAI, or custom StreamProvider
	Tool:     executeTool,
})
res, err := drv.Prompt(ctx, "Summarize README.md")
_, _, _ = drv.Checkout(earlierEntryID)
```
</details>

## Benchmarks

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/bench-scaling-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/bench-scaling.svg" />
    <img src="docs/assets/bench-scaling.svg" alt="Session open scaling from 10^2 to 10^6 events across relay, jcode, fx, dsh, and pi" width="100%" />
  </picture>
</p>
<p align="center"><em>Cold disk open latency after page-cache eviction (log-log). <code>relay (tail=50)</code> stops at the latest summary snapshot; <code>relay (full)</code> and <code>jcode (full)</code> read all events.</em></p>

| Metric | `relay` | [`jcode`](https://github.com/1jehuang/jcode) (`v1.11.7`) | [`fx`](https://github.com/vercel-labs/fx) | [`dsh`](https://github.com/deepseek-ai/deepseek-harness) | [`pi`](https://github.com/earendil-works/pi) |
| --- | ---: | ---: | ---: | ---: | ---: |
| Packaging | Static Go, `0` deps | Rust binary (`7` `.so`) | Static Zig, `0` deps | Node + `737` pkgs | Node + `196` pkgs |
| Install size (w/ runtime) | **8.5 MiB** (`1` file) | 163 MiB (`1` file) | 17.6 MiB (`1` file) | 827 MiB (`43k` files) | 263 MiB (`20k` files) |
| CLI `--version` | 1.7 ms | 4.0 ms | **0.3 ms** | 105 ms | 613 ms |
| 1-session RAM | 10.1 MiB *(PSS)* | 73.4 MiB *(PSS)* | **9.6 MiB** *(RSS)* | 62.1 MiB *(RSS)* | 149 MiB *(RSS)* |
| RAM / extra session | **0.42 MiB** *(daemon)* | 0.48 MiB *(daemon)* | 9.6 MiB *(per-proc)* | 62.1 MiB *(per-proc)* | 149 MiB *(per-proc)* |
| `10⁶` cold disk open | **0.30 ms** *(tail=50)* | 9.4 s *(full JSON)* | 0.53 ms *(`fx sessions`)* | 4.9 s *(`zstd` full)* | timeout (`> 60 s`) |
| Fork disk delta (`10⁵` / `10⁶`) | **`281 B`** (`8.6 ms` @ `10⁶`) | `19 MiB` (`1.1 s`) / `188 MiB` (`14.0 s`) | `18 MiB` (`592 ms` @ `10⁵`) | `19 MiB` (`754 ms` @ `10⁵`) | `42 MiB` (`1.0 s` @ `10⁵`) |
| `10k` crash-cut repair | **auto-repaired** | atomic snapshot | auto-repaired (copy) | auto-repaired | lost append |

<details>
<summary>Micro-benchmarks (concurrency, append, MCTS forks, deep tree)</summary>

| Micro-benchmark | `relay` | `fx` | `dsh` | `pi` |
| --- | ---: | ---: | ---: | ---: |
| Concurrent workers (RSS/w) | 50: 62 ms · `6.9 MiB` | 50: 64 ms · **`6.0 MiB`** | 25: 28.6 s · `237 MiB` *(acp)* | 25: 15.5 s · `142 MiB` *(50: timeout)* |
| Append `10k` base (p50 / p99) | **2 / 7 µs** | `13 / 22 µs` *(fmt)* | `93 / 126 µs` | `7 / 15 µs` |
| `1,000` MCTS forks (×10 writes) | 126 ms / `1.7 KiB` | 2.3 s / `18.3 KiB` | 1.8 s / `19.7 KiB` | **77 ms** / `1.6 KiB` *(in-mem ptr)* |
| Deep tree (`20` levels) | `0.4 ms` open · **10 µs** walk | `223 KiB` · `1.1 ms` | `206 KiB` · `2.4 ms` | `0.4 ms` open · `10 µs` walk |
</details>

*Full methodology, exact decimals, and raw JSON: [`REPORT.md`](benchmarks/evidence/REPORT.md) · [`relay-head-latest.json`](benchmarks/evidence/relay-head-latest.json) · [`jcode-and-pss-latest.json`](benchmarks/evidence/jcode-and-pss-latest.json) · [`latest.json`](benchmarks/evidence/latest.json) · [`micro-latest.json`](benchmarks/evidence/micro-latest.json) · [`deep-tree-latest.json`](benchmarks/evidence/deep-tree-latest.json) · [`live-api-latest.json`](benchmarks/evidence/live-api-latest.json) · [`fx`](benchmarks/evidence/fx-micro-latest.json) · [`dsh`](benchmarks/evidence/dsh-micro-latest.json) · [`pi`](benchmarks/evidence/pi-micro-latest.json).*

## Why relay

| Property | How it works |
| --- | --- |
| **Branch DAG** | Zero-copy forks from any point (`append`, `run`, `abort`, `checkout`) for rewind, MCTS, and RL sampling. |
| **Deterministic core** | No disk, net, clock, or RNG in L0; identical history produces identical requests. |
| **Declarative profiles** | Plain files (`manifest.json`, `system.md`, `AGENTS.md`, `skills/`)—incl. byte-exact [`pi` parity](examples/profiles/pi/README.md) (`ext/relay-tool-pi`). |
| **Fast long sessions** | Backward scan stops at the latest summary snapshot for sub-ms startup on million-event logs. |
| **Crash-safe & parallel** | Auto-repairs half-written lines on open; batches read-only tools in parallel. |
| **Formally verified** | TLA+ (`kernel.tla`, `driver_policy.tla`), differential tests, **11 native Go fuzzers**, and `-race`. |

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture.svg" />
    <img src="docs/assets/architecture.svg" alt="relay L2 L1 L0 architecture" width="100%" />
  </picture>
</p>
<p align="center"><em>Inward dependency flow: L0 is zero-dep and WASM-pure; L1 owns disk, HTTP, and execution; L2 dispatches all commands from one binary.</em></p>

## Non-goals

- No TUI framework (`relay chat` is a minimal reference host).
- No built-in permission UI (L1 exposes `ApprovalFunc`; UX belongs in L2).
- No orchestration in L0 (routing, key pools, memory, and budgets live in L1/L2).

## Specs & verification

- Specs: [Kernel Model](docs/spec/01-kernel-model.md) · [Wire & Trace](docs/spec/02-wire-and-trace.md) · [Binary Layout](docs/spec/03-binary-and-ecosystem.md) · [Acceptance](docs/spec/04-acceptance-criteria.md) · [Chat REPL](docs/spec/05-chat-repl.md)
- Formal: [`kernel.tla`](docs/spec/kernel.tla) · [`KernelMutants.tla`](docs/spec/KernelMutants.tla) · [`KernelTrace.tla`](docs/spec/KernelTrace.tla) · [`driver_policy.tla`](docs/spec/driver_policy.tla) · [`tlc-latest.log`](docs/spec/tlc-latest.log) · [`store_diff_test.go`](tests/verification/store_diff_test.go)
- Gate: `make guard vet test fuzz tlc cross-check`

## Contributing, citation & license

- Contributing & issue reporting: [`CONTRIBUTING.md`](CONTRIBUTING.md) · [GitHub Issues](https://github.com/vlln/relay/issues)
- Security reporting: [`SECURITY.md`](SECURITY.md)
- Citation metadata: [`CITATION.cff`](CITATION.cff)
- Archived releases: [Zenodo DOI 10.5281/zenodo.25458303](https://doi.org/10.5281/zenodo.25458303) (concept DOI: [10.5281/zenodo.25458302](https://doi.org/10.5281/zenodo.25458302))
- License: [MIT License](LICENSE)

### Cite Relay

If you use Relay in your research, please cite the archived release:

```bibtex
@software{gao_2026_25458303,
  author       = {Gao, Sheng},
  title        = {Relay: A Zero-Copy Causal-DAG Kernel for Deterministic LLM Agent Sessions},
  month        = dec,
  year         = 2026,
  publisher    = {Zenodo},
  version      = {v3.0.1},
  doi          = {10.5281/zenodo.25458303},
  url          = {https://doi.org/10.5281/zenodo.25458303},
}
```

For work that should track all versions, cite the concept DOI [`10.5281/zenodo.25458302`](https://doi.org/10.5281/zenodo.25458302).

## Development Timeline Note

Relay's core design (the causal-DAG kernel, the four control operations, and the
TLA+ formal specification) and its early experiments were developed iteratively
over a longer period. The commits dated December 19-20, 2026 reflect a
consolidation pass: prior work (experiment logs, benchmark scripts, and research
notes kept outside this repository) was reorganized into the current structure,
and the v3.0.0/v3.0.1 release metadata, JOSS paper draft, and verification evidence
archive were finalized during this window. As a result, the visible commit
history mainly reflects this consolidation, not the project's full development
timeline from inception.
