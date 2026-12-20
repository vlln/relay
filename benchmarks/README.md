# Relay Cross-Harness Benchmark Suite

A reproducible, version-pinned empirical benchmark harness comparing **`relay`**, **`fx`** (Vercel), **`pi`** (`@mariozechner/pi-coding-agent`), and **`dsh`** (`@deepseek-ai/dsh`) on the exact same machine.

## Design Principles

1. **Zero unverified claims**: `evidence/REPORT.md` is 100% auto-generated from `evidence/latest.json` by `benchmarks/run.py`. No numbers are hand-transcribed.
2. **Version-resilient architecture**: Target versions, commit SHAs, npm packages, and CLI flags live solely in `targets.json`. Each project is isolated behind a uniform adapter in `adapters/`. Updating to a new upstream release requires updating `targets.json` and reinstalling that target—never rewriting benchmark logic.
3. **Deterministic canonical corpus**: `corpus/generate.py` defines a `SplitMix64(seed=20261219)` 4-event turn workload across $N \in \{10^2, 10^4, 10^5, 10^6\}$ and records a SHA-256 boundary manifest in every run's evidence.
4. **Honest asymmetry reporting**: Architectural differences (e.g. `fdatasync` durable append vs buffered `appendFileSync`, $O(\text{tail})$ compacted open vs $O(N)$ full-log parse, CLI-only binary vs embeddable library API) are recorded explicitly in the JSON evidence rather than smoothed over or extrapolated.

## Layout

- `targets.json` — Pinned versions, commit SHAs, npm package specs, and corpus defaults.
- `corpus/generate.py` — Deterministic workload specification and SHA-256 boundary manifest.
- `adapters/{base,relay,fx,pi,dsh}.py` — Pluggable target adapters measuring footprint, `os.wait4()` CLI startup latency + Peak RSS, and session engine scaling.
- `adapters/helpers/{relay_bench.go,pi_bench.mjs,dsh_bench.mjs}` — Minimal native engine drivers invoking each project's real production session store.
- `run.py` — Orchestrator producing `evidence/latest.json` and `evidence/REPORT.md`.
- `evidence/` — Archived raw JSON evidence and generated Markdown report.

## Running the Suite

```bash
python3 benchmarks/run.py \
  --targets relay,fx,pi,dsh \
  --scales 100,10000,100000,1000000 \
  --runs 15 \
  --env-dir /path/to/.bench-env
```

To benchmark a single target or a subset of scales during development:

```bash
python3 benchmarks/run.py --targets relay,pi --scales 100,10000 --runs 5
```

## Updating Target Versions

1. Update the pinned version/SHA in `benchmarks/targets.json`.
2. Reinstall only the changed target inside your `--env-dir` (e.g., download the new `fx` release binary or run `npm install <pkg>@<ver>` in `<env-dir>/pi` or `<env-dir>/dsh`).
3. Re-run `python3 benchmarks/run.py` to regenerate `evidence/latest.json` and `evidence/REPORT.md`.
