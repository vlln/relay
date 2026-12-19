# Empirical Cross-Harness Benchmark Report

> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. Every number below is measured directly on the same host with zero manual transcription.

## 1. Measurement Host & Toolchains

- **Captured (UTC)**: `2026-12-19T13:51:41Z`
- **CPU**: `Intel(R) Xeon(R) 6985P-C` (2 logical cores)
- **Memory**: `7.76 GiB`
- **OS / Kernel**: `Linux 6.12.117+ (x86_64)`
- **Workspace Filesystem**: `xfs`
- **Toolchains**: `go version go1.27.5 linux/amd64`, `node v24.24.0`, `python 3.11.2`, `git version 2.39.5`

## 2. Pinned Target Manifest

- **Relay (`relay`)**: Go, observed `relay 3.0.0-dev`, pinned `24622570abb385b1ad9554f82cfdb14f3f1837e0`, runtime `none`, storage engine: ext/store (append-only JSONL branch log + O(tail) compaction tail reader).
- **Vercel fx (`fx`)**: Zig, observed `0.0.21`, pinned `a34b7c700de90d2aa019d1377809cd10994cd26a`, runtime `none`, storage engine: native schema-v3 projected session.json + events.jsonl + commit watermark.
- **Pi Coding Agent (`pi`)**: TypeScript (Node.js), observed `0.73.1`, pinned `0.73.1`, runtime `node v24.24.0`, storage engine: SessionManager (JSONL parentId tree + compaction entry).
- **DeepSeek Harness (dsh) (`dsh`)**: TypeScript (Node.js), observed `0.3.0-rc.4`, pinned `0.3.0-rc.4`, runtime `node v24.24.0`, storage engine: @deepseek-ai/dsh-session-persistence-jsonl (checksummed zstd / plain JSONL generations).

## 3. Canonical Workload Construction

All session-scaling fixtures are deterministically generated from `benchmarks/corpus/generate.py` using `SplitMix64(seed=20261219)` with base timestamp `1797638400000` ms and a repeating 4-event turn cycle (user prompt, assistant tool call, tool result, assistant response). For $N \ge 100$, engines that support compaction place a compaction boundary keeping the final `50` active events.

- **N = 100**: avg logical event `178.9 B`, compaction at index `50`, active tail `50`, boundary SHA-256 `edf1541aed1ae288...`
- **N = 10,000**: avg logical event `180.2 B`, compaction at index `9950`, active tail `50`, boundary SHA-256 `ff99b8b6d2602d31...`
- **N = 100,000**: avg logical event `180.8 B`, compaction at index `99950`, active tail `50`, boundary SHA-256 `160f6d815349c68c...`
- **N = 1,000,000**: avg logical event `181.4 B`, compaction at index `999950`, active tail `50`, boundary SHA-256 `514863f46212f749...`

## 4. Delivery Footprint & Runtime Closure

- **Relay (`single_static_binary`)**: installed closure 7.73 MiB (8,110,343 B) across `1` files; runtime binary 0.00 MiB (0 B); total with runtime 7.73 MiB (8,110,343 B); `0` direct deps / `0` transitive packages.
  - Layer 0 pure deterministic kernel: `1,209` SLOC (zero OS/network/time/rand imports).
- **Vercel fx (`single_native_binary`)**: installed closure 17.55 MiB (18,405,032 B) across `1` files; runtime binary 0.00 MiB (0 B); total with runtime 17.55 MiB (18,405,032 B); `0` direct deps / `0` transitive packages.
- **Pi Coding Agent (`npm_package_tree_plus_node_runtime`)**: installed closure 142.00 MiB (148,893,135 B) across `19,659` files; runtime binary 121.07 MiB (126,954,960 B); total with runtime 263.07 MiB (275,848,095 B); `21` direct deps / `196` transitive packages.
- **DeepSeek Harness (dsh) (`npm_package_tree_plus_node_runtime`)**: installed closure 705.48 MiB (739,751,562 B) across `43,437` files; runtime binary 121.07 MiB (126,954,960 B); total with runtime 826.56 MiB (866,706,522 B); `98` direct deps / `737` transitive packages.

## 5. CLI Process Startup Latency & Peak RSS

Measured with `os.wait4()` (`ru_maxrss` in KiB) and `time.perf_counter_ns()` after 2 warmup runs on warm OS page cache.

### Relay (`relay 3.0.0-dev`)
- `--version`: p50 2.075 ms (min 1.890, p95 2.223, max 2.251, n=15), Peak RSS p50 9.25 MiB (max 9.25 MiB)
- `--help`: p50 2.065 ms (min 1.962, p95 2.274, max 2.430, n=15), Peak RSS p50 9.25 MiB (max 9.25 MiB)

### Vercel fx (`0.0.21`)
- `--version`: p50 0.200 ms (min 0.181, p95 0.380, max 0.500, n=15), Peak RSS p50 9.25 MiB (max 9.25 MiB)
- `--help`: p50 0.200 ms (min 0.186, p95 0.294, max 0.392, n=15), Peak RSS p50 9.25 MiB (max 9.25 MiB)

### Pi Coding Agent (`0.73.1`)
- `--version`: p50 661.546 ms (min 642.413, p95 701.172, max 720.868, n=15), Peak RSS p50 151.18 MiB (max 152.18 MiB)
- `--help`: p50 633.845 ms (min 577.805, p95 654.687, max 660.019, n=15), Peak RSS p50 152.60 MiB (max 153.52 MiB)

### DeepSeek Harness (dsh) (`0.3.0-rc.4`)
- `--version`: p50 91.367 ms (min 83.470, p95 98.617, max 99.420, n=15), Peak RSS p50 63.66 MiB (max 63.92 MiB)
- `--help`: p50 96.518 ms (min 90.254, p95 102.477, max 102.736, n=15), Peak RSS p50 63.80 MiB (max 64.22 MiB)

## 6. Session Storage & Scaling ($N = 10^2 \dots 10^6$)

### Relay — ext/store (append-only JSONL branch log + O(tail) compaction tail reader)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **N = 100** (log 0.02 MiB (23,612 B), projected `49` msgs): Cold Open p50 0.207 ms (min 0.194, p95 0.261, max 0.291, n=10); Compacted Project p50 0.020 ms (min 0.012, p95 0.032, max 0.035, n=20); Durable Append p50 2.095 ms (min 1.589, p95 2.695, max 3.369, n=20); Go HeapAlloc `2.59 MiB`.
- **N = 10,000** (log 2.26 MiB (2,372,283 B), projected `49` msgs): Cold Open p50 0.163 ms (min 0.152, p95 0.189, max 0.197, n=10); Compacted Project p50 0.008 ms (min 0.007, p95 0.022, max 0.028, n=20); Durable Append p50 1.780 ms (min 1.313, p95 3.035, max 6.470, n=20); Go HeapAlloc `3.33 MiB`.
- **N = 100,000** (log 22.65 MiB (23,747,842 B), projected `49` msgs): Cold Open p50 0.168 ms (min 0.153, p95 0.169, max 0.169, n=5); Compacted Project p50 0.008 ms (min 0.006, p95 0.019, max 0.034, n=20); Durable Append p50 1.712 ms (min 1.280, p95 2.997, max 16.523, n=20); Go HeapAlloc `2.73 MiB`.
- **N = 1,000,000** (log 226.72 MiB (237,729,689 B), projected `49` msgs): Cold Open p50 0.187 ms (min 0.173, p95 0.571, max 0.645, n=5); Compacted Project p50 0.008 ms (min 0.006, p95 0.012, max 0.047, n=20); Durable Append p50 1.964 ms (min 1.447, p95 6.959, max 94.147, n=20); Go HeapAlloc `1.46 MiB`.

### Vercel fx — native schema-v3 projected session.json + events.jsonl + commit watermark
- **N = 100** (sparse `events.jsonl` 0.02 MiB (24,000 B)): `fx sessions` (projected schema-v3) p50 0.500 ms (min 0.454, p95 0.590, max 0.606, n=7), Peak RSS p50 9.25 MiB (max 9.25 MiB).
- **N = 10,000** (sparse `events.jsonl` 2.29 MiB (2,400,000 B)): `fx sessions` (projected schema-v3) p50 0.479 ms (min 0.463, p95 0.508, max 0.518, n=7), Peak RSS p50 9.25 MiB (max 9.25 MiB).
- **N = 100,000** (sparse `events.jsonl` 22.89 MiB (24,000,000 B)): `fx sessions` (projected schema-v3) p50 0.496 ms (min 0.440, p95 0.631, max 0.683, n=7), Peak RSS p50 9.25 MiB (max 9.25 MiB).
- **N = 1,000,000** (sparse `events.jsonl` 228.88 MiB (240,000,000 B)): `fx sessions` (projected schema-v3) p50 0.486 ms (min 0.450, p95 0.979, max 1.167, n=7), Peak RSS p50 9.25 MiB (max 9.25 MiB).
- Note: `fx` ships as a standalone native CLI binary without a public embeddable library API for in-process `Open`/`Project`/`Append` microbenchmarks; accordingly, only its real CLI `fx sessions` projected-open path is reported above.

### Pi Coding Agent — SessionManager (JSONL parentId tree + compaction entry)
- Append durability semantics: buffered OS write (no `fsync` per append).
- **N = 100** (log 0.04 MiB (43,774 B), projected `50` msgs): Cold Open p50 0.435 ms (min 0.304, p95 0.760, max 0.953, n=10); Project (`buildSessionContext`) p50 0.030 ms (min 0.024, p95 0.279, max 0.543, n=20); Append (no fsync) p50 0.016 ms (min 0.007, p95 0.361, max 0.477, n=20); Node RSS `53.82 MiB`.
- **N = 10,000** (log 4.20 MiB (4,399,674 B), projected `50` msgs): Cold Open p50 47.714 ms (min 38.045, p95 58.834, max 60.283, n=10); Project (`buildSessionContext`) p50 5.965 ms (min 5.634, p95 7.380, max 8.928, n=20); Append (no fsync) p50 0.020 ms (min 0.009, p95 0.129, max 1.017, n=20); Node RSS `217.69 MiB`.
- **N = 100,000** (log 41.98 MiB (44,022,735 B), projected `50` msgs): Cold Open p50 875.581 ms (min 674.848, p95 1224.982, max 1280.373, n=5); Project (`buildSessionContext`) p50 700.375 ms (min 670.612, p95 766.383, max 809.047, n=20); Append (no fsync) p50 0.012 ms (min 0.008, p95 0.091, max 0.986, n=20); Node RSS `589.88 MiB`.
- **N = 1,000,000**: `error` (exit_code=-6: <--- Last few GCs --->)

### DeepSeek Harness (dsh) — @deepseek-ai/dsh-session-persistence-jsonl (checksummed zstd / plain JSONL generations)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **N = 100** (zstd log 0.00 MiB (3,331 B), loaded `120` events): Cold Open+Read p50 5.273 ms (min 3.204, p95 16.332, max 21.650, n=10); Durable Append p50 2.848 ms (min 2.424, p95 5.245, max 5.808, n=20); Node RSS `87.09 MiB`.
- **N = 10,000** (zstd log 0.28 MiB (289,177 B), loaded `10,020` events): Cold Open+Read p50 64.013 ms (min 51.184, p95 89.728, max 90.169, n=10); Durable Append p50 2.595 ms (min 2.232, p95 3.633, max 6.238, n=20); Node RSS `254.13 MiB`.
- **N = 100,000** (zstd log 2.73 MiB (2,865,860 B), loaded `100,020` events): Cold Open+Read p50 510.216 ms (min 424.279, p95 545.492, max 546.668, n=5); Durable Append p50 2.668 ms (min 2.254, p95 3.212, max 4.659, n=20); Node RSS `453.11 MiB`.
- **N = 1,000,000** (zstd log 27.32 MiB (28,651,105 B), loaded `1,000,020` events): Cold Open+Read p50 4594.425 ms (min 4494.022, p95 4850.149, max 4878.563, n=3); Durable Append p50 3.295 ms (min 2.169, p95 4.133, max 6.217, n=20); Node RSS `1384.44 MiB`.

## 7. Methodological Notes & Threats to Validity

- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`. Append latencies reflect this real architectural difference and must be interpreted alongside crash-recovery guarantees.
- **Compaction semantics**: `relay` and `pi` place a compaction boundary keeping the final 50 active events; `relay` reads only the compacted tail on cold open ($O(\text{tail})$), whereas `pi` parses the full JSONL file into its in-memory entry map on `SessionManager.open()` ($O(N)$) before slicing the compacted tail in `buildSessionContext()`. `dsh`'s `JsonlSessionPersistence` stores full validated generations in checksummed Zstandard frames and replays/validates the generation on cold open ($O(N)$) while achieving high on-disk compression.
- **fx projected listing**: `fx sessions` reads `session.json` + `display.json` rather than scanning `events.jsonl`, so its latency remains flat across sparse log sizes; full-log cold replay inside `fx` requires an interactive/model-backed resume path and is intentionally not extrapolated.

