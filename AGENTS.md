# Relay v3 Engineering & Verification Contract

Relay v3 is a Kolmogorov-minimal, pure effect-yielding Agent microkernel (**Layer 0 Core**) paired with a composable user-space runtime (**Layer 1 Runtime**), reference CLI (`relay chat`), embeddable Go narrow waist (`pkg/relay`), and outer-kit bridges (`ext/`).

## Hard Architectural Boundaries

- **Zero external Go dependencies**: `go.mod` MUST contain zero `require` directives (Go standard library only). `tests/external_pkg/go.mod` may only `require relay v0.0.0` via `replace relay => ../..`.
- **Zero internal mock unit tests**: Never add `*_test.go` under `internal/`. All verification lives in black-box `tests/conformance/`, `tests/boundary/`, and `tests/external_pkg/` run with `-race`.
- **Layer 0 Core (`internal/kernel`, `internal/trace`, `internal/provider`, `internal/profile`)**:
  - MUST NOT import `os/exec` or spawn subprocesses.
  - MUST NOT hardcode model-specific tables, magic limits, or policy overrides in L0; declare capabilities and tuning parameters via `EffectiveProfile` (`manifest.json`) or CLI flags.
  - Session storage MUST remain AHS v4-aligned (`manifest.json` + `records/<branch>.jsonl` + `blobs/sha256-<hex>`), with zero `manifest.json` rewrites on normal append hot paths and zero-disk-read Level-1 `fold_before_id` / unsupported-media degradation in `Project`.
- **Layer 1 (`internal/runtime`, `internal/cli`, `cmd/relay`) & Layer 2 (`ext/*`)**:
  - All tool execution, approvals, heavy media/OCR/STT transforms, compaction summarization, spend ceilings, and channel integrations belong in Layer 1 / Layer 2—never inside L0.

## Repro-First Bug Fixing

For any bug or edge case:
1. Write a real counterexample test in `tests/boundary/` (or `tests/conformance/`) that **fails first** against the unpatched code (no tautological/always-green tests).
2. Fix the root cause.
3. Verify the test passes under `-race`.

## Proportionally Fair Pareto Optimization Protocol (`P = (L, T, S)`)

When optimizing kernel or runtime architecture, never rely on subjective scoring—close the loop against hard, automated measurements:

- **Physical Coordinates `P = (L, T, S)`**:
  - **Description Length `L`**: Non-blank, non-comment SLOC and `gzip -9` compressed bytes of `internal/{kernel,trace,provider,profile}` + `pkg/relay` (Kolmogorov proxy).
  - **Time `T`**: Latency (`ns/op`) across multi-scale benchmarks (`N = 10^2, 10^4, 10^6`).
  - **Space `S`**: Heap allocations (`B/op`) across `N = 10^2, 10^4, 10^6`.
- **Prior-Free Proportionally Fair Utility**:
  $$\Delta U = \ln\frac{L_0}{L} + \ln\frac{T_0}{T} + \ln\frac{S_0}{S}$$
  Keep a change **only** when all tests pass, immutable test locks hold, and it either strictly advances the Pareto frontier or achieves $\Delta U > 0$; otherwise `git checkout -- .` and try another path.
- **Two Anti-Reward-Hacking Gates**:
  1. **Immutable Test Lock (`make test-lock`)**: During an optimization loop, `git diff --name-only -- tests/` MUST be empty (never weaken or delete tests to game `L`, `T`, or `S`).
  2. **Multi-Scale Asymptotic Gate (`make pareto`)**: Benchmarks MUST cover `N = 10^2`, `10^4`, and `10^6` to expose true asymptotic $O(1)$ vs $O(N)$ behavior.

## Layer-Gated Verification Matrix

Before committing any change, run the gates for every layer touched (plus Global Guards):

### Global Guards (Always Required)
```bash
make guard   # zero require in go.mod, zero internal/*_test.go, zero os/exec in L0
make vet     # go vet ./...
```

### Layer 0 (`internal/kernel/`, `internal/trace/`, `internal/provider/`, `internal/profile/`) & `pkg/relay/`
1. `make guard vet`
2. Full black-box race suite: `make test` (`conformance`, `boundary`, `external_pkg`)
3. Long-tail & multi-scale benchmarks: `make bench` and `make pareto`
4. **TLA+ Formal Verification**: Whenever changing worker state transitions, mailbox draining, `HEAD`/branch minting, compaction cuts, or crash recovery, update `docs/spec/kernel.tla` / `kernel.cfg` and run `make tlc` (0 invariant violations required).

### Layer 1 (`internal/runtime/`, `internal/cli/`, `cmd/relay/`)
1. `make guard vet test`
2. Add or verify end-to-end coverage in `tests/boundary/` for tool dispatch, streaming, cancellation, or session replay.

### Layer 2 (`ext/*`: `relay-tool-shell`, `relay-tool-pty`, `relay-compact`, `relay-mcp`, `relay-acp`)
1. `make guard vet test`
2. Build all 6 binaries (`make build build-ext`) and verify cross-compilation (`make cross-check` for `linux/amd64`, `darwin/arm64`, `windows/amd64`) so OS-specific files (`*_linux.go`, `*_darwin.go`, `*_other.go`) never drift.
3. Run subprocess end-to-end tests covering the modified extension (e.g. `session/load` + large `BlobRef` hydration for `relay-acp`, 20 KB ANSI flood for `relay-tool-pty`).
