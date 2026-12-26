# Relay v3 Engineering & Verification Contract

Relay v3 is a Kolmogorov-minimal, pure effect-yielding Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime (**Layer 1 Runtime**), reference CLI (`relay chat`), embeddable Go narrow waist (`pkg/relay`), and outer-kit bridges (`ext/`).

## Hard Architectural Boundaries

- **Zero external Go dependencies**: `go.mod` MUST contain zero `require` directives (Go standard library only). `tests/integration/external_pkg/go.mod` may only `require relay v0.0.0` via `replace relay => ../../..`.
- **Zero internal mock unit tests**: Never add `*_test.go` under `cmd/`, `ext/`, `internal/`, or `pkg/`. All verification lives under `tests/{unit,integration,conformance,verification,bench}` run with `-race`.
- **Zero backward-compatibility baggage**: Prefer one canonical design, schema, and wire field name over legacy aliases, dual fallbacks, or dead shims.
- **Layer 0 Core (`internal/kernel`, `internal/trace`, `internal/profile`, `pkg/relay`)**:
  - MUST NOT import `os`, `syscall`, `os/exec`, or `net/http` (zero filesystem, zero OS syscalls, zero subprocesses, zero network/TLS in L0 or `ext/driver` — natively compilable to `GOOS=js GOARCH=wasm`). Model transport enters only via `StreamProvider` + `ProviderError`, causal storage via `trace.Store` (`ext/store.*Log` or zero-disk `*trace.MemStore`), semantic profile identity excludes pure transport fields, and provider continuation metadata is stored in vendor-agnostic `Opaque` maps.
  - MUST NOT hardcode model-specific tables, magic limits, or policy overrides in L0; declare capabilities and tuning parameters via `EffectiveProfile` (`manifest.json`) or CLI flags.
  - Session storage MUST remain AHS v4-aligned (`manifest.json` + `records/<branch>.jsonl` + `blobs/sha256-<hex>`), with zero `manifest.json` rewrites on normal append hot paths and zero-disk-read Level-1 `first_kept_id` / unsupported-media degradation in `Project`.
- **Layer 1 (`ext/provider`, `ext/store`, `ext/rpc`, `ext/driver`, `ext/runtime`, `ext/chat`, `ext/compiler`, `cmd/relay`) & Layer 2 (`ext/relay-*`)**:
  - All HTTP/SSE vendor adapters, tool execution, approvals, heavy media/OCR/STT transforms, compaction summarization, spend ceilings, and channel integrations belong in Layer 1 / Layer 2—never inside L0.

## Canonical Primitives (Single Source of Truth)

Reuse these existing primitives instead of re-implementing local helpers (enforced by `make guard`):

| Capability | Canonical Primitive |
| --- | --- |
| Resident-jsonl tool server loop (`--list-tools`, cancel, progress) | `ext/toolhost.Serve` / `toolhost.PrintTools` |
| Runtime control-plane XML envelope (`<runtime event=...>`) | `ext/toolhost.FormatControlEventAttrs` (or `runtime.FormatControlEvent`) |
| Tool JSON schemas & parameter names | `ext/toolschema` (`FS`, `Shell`, `PTY`, `Subagent`, `Web`, `Pi`) |
| Compaction cut, ephemeral filtering, CAS blob hydration & replay | `trace.Log.Project` / `trace.ProjectWithBlobStrings` |
| Atomic file write (`tmp -> Sync -> Close -> Rename`) in `store` | `ext/store.writeAtomicFile` |
| Short random hex IDs | `trace.NewID()` |
| Software version string (build-injected via `-ldflags`) | `ext/toolhost.Version` (`-X relay/ext/toolhost.Version=...`) |
| Official HTTP/SSE model provider adapters (`anthropic`, `openai_chat`, `openai_responses`) | `ext/provider` (`NewClient`, `NewClientFromProfileDir`, `WithTransport`, `WithHTTPClient`) |
| Embedded Go turn loop, `Retry-After` backoff, `compact_retry`, reset fence, crash abort | `ext/driver` (`Driver`, `AbortPendingTools`, `RetryDelay`, `SleepContext`, `IsContextOverflow`) |
| Read-only session/blob inspection, profile-drift sentinel & cross-model fork | `pkg/relay` (`Header`, `ActivePath`, `ReadBlob`, `Fork`, `ErrProfileMismatch`, `StreamProvider`) |

## Repro-First Bug Fixing

For any bug or edge case:
1. Write a real counterexample test under `tests/` that **fails first** against the unpatched code (no tautological/always-green tests).
2. Fix the root cause.
3. Verify the test passes under `-race`.

## Proportionally Fair Pareto Optimization Protocol (`P = (L, T, S)`)

When optimizing kernel or runtime architecture, never rely on subjective scoring—close the loop against hard, automated measurements:

- **Physical Coordinates `P = (L, T, S)`**:
  - **Description Length `L`**: Non-blank, non-comment SLOC, `gzip -9` bytes, AST size (`tools/pareto-l`), and cross-package API count of `internal/{kernel,trace,profile}` + `pkg/relay` (Kolmogorov proxy).
  - **Time `T`**: Latency (`ns/op`) across multi-scale benchmarks (`N = 10^2, 10^4, 10^6`).
  - **Space `S`**: Heap allocations (`B/op`) and disk/IO bytes across `N = 10^2, 10^4, 10^6`.
- **Prior-Free Proportionally Fair Utility**:
  $$\Delta U = \ln\frac{L_0}{L} + \ln\frac{T_0}{T} + \ln\frac{S_0}{S}$$
  Keep a change **only** when all tests pass, immutable test locks hold, and it either strictly advances the Pareto frontier or achieves $\Delta U > 0$; otherwise `git checkout -- .` and try another path.
- **Three Automated Gates**:
  1. **Complexity Ratchet (`make guard`)**: Enforces Layer 0 `L_sloc <= $(L0_MAX_SLOC)` and `L_api_cross <= $(L0_MAX_API_CROSS)` alongside single-source protocol invariants.
  2. **Immutable Test Lock (`make test-lock`)**: During an optimization loop, `git diff --name-only -- tests/` MUST be empty (never weaken or delete tests to game `L`, `T`, or `S`).
  3. **Multi-Scale Asymptotic Gate (`make pareto`)**: Benchmarks MUST cover `N = 10^2`, `10^4`, and `10^6` to expose true asymptotic $O(1)$ vs $O(N)$ behavior.

## Layer-Gated Verification Matrix

Before committing any change, run the gates for every layer touched (plus Global Guards):

### Global Guards (Always Required)
```bash
make guard   # zero require, test layout, zero os/exec & net/http in L0, single-source invariants, L0 Pareto ratchet
make vet     # go vet ./...
```

### Layer 0 (`internal/kernel/`, `internal/trace/`, `internal/profile/`) & `pkg/relay/`
1. `make guard vet`
2. Full black-box race suite & fuzzers: `make test fuzz`
3. Long-tail & multi-scale benchmarks: `make bench` and `make pareto`
4. **TLA+ Formal Verification**: Whenever changing worker state transitions, mailbox draining, `HEAD`/branch minting, compaction cuts, or crash recovery, update `docs/spec/kernel.tla` / `kernel.cfg` and run `make tlc` (0 invariant violations required).

### Layer 1 (`ext/store/`, `ext/rpc/`, `ext/rpcclient/`, `ext/provider/`, `ext/driver/`, `ext/runtime/`, `ext/session/`, `ext/toolhost/`, `ext/toolschema/`, `ext/procutil/`, `ext/chat/`, `ext/compiler/`, `ext/daemon/`, `ext/hooks/`, `cmd/relay/`)
1. `make guard vet test`
2. Add or verify end-to-end coverage under `tests/` for provider streaming, tool dispatch, cancellation, or session replay.

### Layer 2 (`ext/relay-*`: `relay-tool-shell`, `relay-tool-fs`, `relay-tool-pty`, `relay-tool-subagent`, `relay-tool-web`, `relay-tool-pi`, `relay-compact`, `relay-mcp`, `relay-acp`)
1. `make guard vet test`
2. Build all binaries (`make build build-ext`) and verify cross-compilation (`make cross-check` for `linux/amd64`, `darwin/arm64`, `windows/amd64`) so OS-specific files (`*_linux.go`, `*_darwin.go`, `*_other.go`) never drift.
3. Run subprocess end-to-end tests covering the modified extension (e.g. `session/load` + large `BlobRef` hydration for `relay-acp`, 20 KB ANSI flood for `relay-tool-pty`).

## Version Control & Release Contract

- **Single-Source Software Version**: Never hardcode release versions in commands or extensions; read `ext/toolhost.Version` (defaults to `3.0.0-dev`, overridden at build time via `make build VERSION=v3.x.y` or `release.yml` `-ldflags "-X relay/ext/toolhost.Version=..."`).
- **Decoupled Versioning (Software vs. Data Schemas)**:
  - **Software releases** follow SemVer (`v3.MINOR.PATCH`); `pkg/relay` and `relay rpc` remain backward-compatible within `v3.x`.
  - **On-disk schemas** (`EffectiveProfile` `manifest.json` `version: 3` and AHS v4 session `manifest.json` `version: 3`) are strictly decoupled from software releases — NEVER bump schema `version` for `v3.MINOR.PATCH` releases; increment only on breaking on-disk/fingerprint changes.
- **Commits, Branches & Tags**:
  - Use Conventional Commits: `feat|fix|refactor|test|docs|chore(scope): <summary>`.
  - `main` is the single active trunk (v3 lineage); all pre-v3 branches are archived under `archive/` and are read-only history.
  - Before tagging `v3.x.y`, update `CHANGELOG.md` and pass `make guard vet test fuzz tlc cross-check`.
- **Go Module Path**: `go.mod` currently uses `module relay` for local `replace` embedding (e.g. `tests/integration/external_pkg`, downstream hosts); if published for remote `go get`, the module path must adopt Go v2+ semantic import versioning (`.../relay/v3`).
