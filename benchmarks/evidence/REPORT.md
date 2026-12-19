# Empirical Cross-Harness Benchmark Report (v2)

> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. Every number below is measured directly on the same host with zero manual transcription.

## 1. Measurement Host & Toolchains

- **Captured (UTC)**: `2026-12-19T14:13:51Z`
- **CPU**: `Intel(R) Xeon(R) 6985P-C` (2 logical cores)
- **Memory**: `7.76 GiB`
- **OS / Kernel**: `Linux 6.12.117+ (x86_64)`
- **Workspace Filesystem**: `xfs`
- **Toolchains**: `go version go1.27.5 linux/amd64`, `node v24.24.0`, `python 3.11.2`, `git version 2.39.5`

## 2. Pinned Target Manifest

- **Relay (`relay`)**: Go, observed `relay 3.0.0-dev`, pinned `e34eb4cee92bd26b4c8b6a428c5efe6fa7db9061`, runtime `none`, storage engine: ext/store (append-only JSONL branch log + O(tail) compaction tail reader).
- **Vercel fx (`fx`)**: Zig, observed `0.0.21`, pinned `a34b7c700de90d2aa019d1377809cd10994cd26a`, runtime `none`, storage engine: native schema-v3 projected session.json + events.jsonl + commit watermark.
- **Pi Coding Agent (`pi`)**: TypeScript (Node.js), observed `0.73.1`, pinned `0.73.1`, runtime `node v24.24.0`, storage engine: SessionManager (JSONL parentId tree + compaction entry).
- **DeepSeek Harness (dsh) (`dsh`)**: TypeScript (Node.js), observed `0.3.0-rc.4`, pinned `0.3.0-rc.4`, runtime `node v24.24.0`, storage engine: @deepseek-ai/dsh-session-persistence-jsonl (checksummed zstd / plain JSONL generations).

## 3. Canonical Workload Construction

All session-scaling fixtures are deterministically generated from `benchmarks/corpus/generate.py` using `SplitMix64(seed=20261219)` with base timestamp `1797638400000` ms and a repeating 4-event turn cycle (user prompt, assistant tool call, tool result, assistant response). We measure both **compacted** histories (tail `50` active events) and **uncompacted worst-case** histories, plus both **warm OS page cache** and **`posix_fadvise(POSIX_FADV_DONTNEED)` evicted** cold opens.

- **N = 100**: avg logical event `178.9 B`, compaction at index `50`, active tail `50`, boundary SHA-256 `edf1541aed1ae288...`
- **N = 10,000**: avg logical event `180.2 B`, compaction at index `9950`, active tail `50`, boundary SHA-256 `ff99b8b6d2602d31...`
- **N = 100,000**: avg logical event `180.8 B`, compaction at index `99950`, active tail `50`, boundary SHA-256 `160f6d815349c68c...`
- **N = 1,000,000**: avg logical event `181.4 B`, compaction at index `999950`, active tail `50`, boundary SHA-256 `514863f46212f749...`

## 4. Delivery Footprint & Measured Binary Linkage

- **Relay (`single_static_binary`)**: installed closure 7.69 MiB (8,061,088 B) across `1` files; runtime binary 0.00 MiB (0 B); total with runtime 7.69 MiB (8,061,088 B); `0` direct deps / `0` transitive packages.
  - Layer 0 pure deterministic kernel: `1,209` SLOC (zero OS/network/time/rand imports).
- **Vercel fx (`single_static_binary`)**: installed closure 17.55 MiB (18,405,032 B) across `1` files; runtime binary 0.00 MiB (0 B); total with runtime 17.55 MiB (18,405,032 B); `0` direct deps / `0` transitive packages.
- **Pi Coding Agent (`npm_package_tree_plus_node_runtime`)**: installed closure 142.00 MiB (148,893,135 B) across `19,659` files; runtime binary 121.07 MiB (126,954,960 B); total with runtime 263.07 MiB (275,848,095 B); `21` direct deps / `196` transitive packages.
- **DeepSeek Harness (dsh) (`npm_package_tree_plus_node_runtime`)**: installed closure 705.48 MiB (739,751,562 B) across `43,437` files; runtime binary 121.07 MiB (126,954,960 B); total with runtime 826.56 MiB (866,706,522 B); `98` direct deps / `737` transitive packages.

## 5. CLI Process Startup Latency & Peak RSS

Measured with `os.wait4()` (`ru_maxrss` in KiB) and `time.perf_counter_ns()` after 2 warmup runs on warm OS page cache.

### Relay (`relay 3.0.0-dev`)
- `--version`: p50 1.254 ms (min 1.100, p95 1.379, iqr 0.155, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)
- `--help`: p50 1.263 ms (min 1.092, p95 1.408, iqr 0.175, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)

### Vercel fx (`0.0.21`)
- `--version`: p50 0.184 ms (min 0.176, p95 0.221, iqr 0.011, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)
- `--help`: p50 0.190 ms (min 0.176, p95 0.237, iqr 0.009, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)

### Pi Coding Agent (`0.73.1`)
- `--version`: p50 619.055 ms (min 600.058, p95 632.056, iqr 13.821, n=15), Peak RSS p50 149.03 MiB (max 149.54 MiB)
- `--help`: p50 641.666 ms (min 601.172, p95 650.236, iqr 11.191, n=15), Peak RSS p50 150.35 MiB (max 151.13 MiB)

### DeepSeek Harness (dsh) (`0.3.0-rc.4`)
- `--version`: p50 89.255 ms (min 83.053, p95 93.861, iqr 2.626, n=15), Peak RSS p50 61.81 MiB (max 62.38 MiB)
- `--help`: p50 96.672 ms (min 89.552, p95 99.719, iqr 4.527, n=15), Peak RSS p50 61.97 MiB (max 62.36 MiB)

## 6. Session Storage & Scaling ($N = 10^2 \dots 10^6$)

### Relay — ext/store (append-only JSONL branch log + O(tail) compaction tail reader)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **Compacted (active tail = 50)**:
  - **N = 100** (log 0.02 MiB (23,612 B), projected `49` msgs): Cold Open (warm cache) p50 0.196 ms (min 0.177, p95 0.223, iqr 0.031, n=10); Cold Open (`fadvise` evicted) p50 0.254 ms (min 0.220, p95 0.435, iqr 0.074, n=10); Project p50 0.022 ms (min 0.015, p95 0.110, iqr 0.008, n=15); Durable Append p50 2.499 ms (min 2.366, p95 2.765, iqr 0.110, n=15); HeapAlloc `0.24 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,283 B), projected `49` msgs): Cold Open (warm cache) p50 0.166 ms (min 0.146, p95 0.437, iqr 0.049, n=10); Cold Open (`fadvise` evicted) p50 0.260 ms (min 0.159, p95 0.379, iqr 0.031, n=10); Project p50 0.007 ms (min 0.005, p95 0.024, iqr 0.004, n=15); Durable Append p50 2.595 ms (min 2.321, p95 2.822, iqr 0.177, n=15); HeapAlloc `8.75 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,842 B), projected `49` msgs): Cold Open (warm cache) p50 0.214 ms (min 0.158, p95 0.571, iqr 0.034, n=5); Cold Open (`fadvise` evicted) p50 0.179 ms (min 0.152, p95 0.436, iqr 0.021, n=5); Project p50 0.008 ms (min 0.006, p95 0.035, iqr 0.003, n=15); Durable Append p50 2.654 ms (min 2.333, p95 5.901, iqr 0.299, n=15); HeapAlloc `82.93 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,689 B), projected `49` msgs): Cold Open (warm cache) p50 0.166 ms (min 0.156, p95 0.169, iqr 0.002, n=5); Cold Open (`fadvise` evicted) p50 0.229 ms (min 0.176, p95 0.553, iqr 0.053, n=5); Project p50 0.012 ms (min 0.007, p95 0.025, iqr 0.005, n=15); Durable Append p50 2.235 ms (min 2.013, p95 2.534, iqr 0.113, n=15); HeapAlloc `703.39 MiB`.
- **Uncompacted Worst-Case (full history replay, no compaction record)**:
  - **N = 100** (log 0.02 MiB (23,678 B), projected `100` msgs): Cold Open (warm cache) p50 0.192 ms (min 0.179, p95 0.221, iqr 0.019, n=10); Cold Open (`fadvise` evicted) p50 0.248 ms (min 0.228, p95 0.402, iqr 0.029, n=10); Project p50 0.059 ms (min 0.034, p95 0.209, iqr 0.056, n=15); HeapAlloc `0.64 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,347 B), projected `10000` msgs): Cold Open (warm cache) p50 37.067 ms (min 33.667, p95 40.011, iqr 2.134, n=10); Cold Open (`fadvise` evicted) p50 38.989 ms (min 35.075, p95 40.859, iqr 1.477, n=10); Project p50 4.841 ms (min 2.512, p95 8.775, iqr 2.730, n=15); HeapAlloc `11.42 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,905 B), projected `100000` msgs): Cold Open (warm cache) p50 206.147 ms (min 203.264, p95 207.417, iqr 2.380, n=5); Cold Open (`fadvise` evicted) p50 235.888 ms (min 218.001, p95 249.015, iqr 21.454, n=5); Project p50 51.201 ms (min 27.157, p95 80.169, iqr 16.200, n=15); HeapAlloc `114.00 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,751 B), projected `1000000` msgs): Cold Open (warm cache) p50 2211.295 ms (min 2076.822, p95 2986.621, iqr 162.079, n=5); Cold Open (`fadvise` evicted) p50 2306.677 ms (min 2173.529, p95 2965.066, iqr 209.447, n=5); Project p50 495.769 ms (min 322.207, p95 1115.594, iqr 319.676, n=15); HeapAlloc `1199.55 MiB`.

### Vercel fx — native schema-v3 projected session.json + events.jsonl + commit watermark
- **N = 100** (sparse `events.jsonl` 0.02 MiB (24,000 B)): `fx sessions` (projected schema-v3) p50 0.502 ms (min 0.483, p95 0.538, iqr 0.020, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 10,000** (sparse `events.jsonl` 2.29 MiB (2,400,000 B)): `fx sessions` (projected schema-v3) p50 0.520 ms (min 0.475, p95 0.564, iqr 0.059, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 100,000** (sparse `events.jsonl` 22.89 MiB (24,000,000 B)): `fx sessions` (projected schema-v3) p50 0.616 ms (min 0.466, p95 1.228, iqr 0.419, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 1,000,000** (sparse `events.jsonl` 228.88 MiB (240,000,000 B)): `fx sessions` (projected schema-v3) p50 0.571 ms (min 0.524, p95 0.610, iqr 0.036, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- Note: `fx` ships as a standalone CLI binary without a public embeddable library API for raw in-process Open/Project/Append/Fork microbenchmarks.

### Pi Coding Agent — SessionManager (JSONL parentId tree + compaction entry)
- Append durability semantics: buffered OS write (no `fsync` per append).
- **Compacted (active tail = 50)**:
  - **N = 100** (log 0.04 MiB (43,787 B), projected `50` msgs): Cold Open (warm cache) p50 0.367 ms (min 0.296, p95 0.861, iqr 0.117, n=10); Cold Open (`fadvise` evicted) p50 0.845 ms (min 0.745, p95 1.685, iqr 0.121, n=10); Project p50 0.027 ms (min 0.019, p95 0.207, iqr 0.016, n=15); Append (no fsync) p50 0.015 ms (min 0.009, p95 0.041, iqr 0.013, n=15); Node RSS `52.85 MiB`.
  - **N = 10,000** (log 4.20 MiB (4,399,687 B), projected `50` msgs): Cold Open (warm cache) p50 42.934 ms (min 36.532, p95 51.733, iqr 4.770, n=10); Cold Open (`fadvise` evicted) p50 48.944 ms (min 39.937, p95 58.194, iqr 4.319, n=10); Project p50 5.640 ms (min 5.577, p95 7.765, iqr 0.859, n=15); Append (no fsync) p50 0.012 ms (min 0.009, p95 0.059, iqr 0.012, n=15); Node RSS `230.57 MiB`.
  - **N = 100,000** (log 41.98 MiB (44,022,748 B), projected `50` msgs): Cold Open (warm cache) p50 628.050 ms (min 581.022, p95 747.956, iqr 112.164, n=5); Cold Open (`fadvise` evicted) p50 671.638 ms (min 605.765, p95 738.941, iqr 44.409, n=5); Project p50 659.259 ms (min 639.081, p95 716.710, iqr 31.335, n=15); Append (no fsync) p50 0.017 ms (min 0.009, p95 0.102, iqr 0.018, n=15); Node RSS `768.97 MiB`.
  - **N = 1,000,000**: `timeout` (exceeded 60s timeout)
- **Uncompacted Worst-Case (no compaction record)**:
  - **N = 100** (log 0.04 MiB (44,130 B), projected `100` msgs): Cold Open (warm cache) p50 0.325 ms (min 0.288, p95 0.892, iqr 0.122, n=10); Cold Open (`fadvise` evicted) p50 0.738 ms (min 0.556, p95 1.530, iqr 0.222, n=10); Project p50 0.026 ms (min 0.015, p95 0.213, iqr 0.011, n=15); Node RSS `52.97 MiB`.
  - **N = 10,000** (log 4.20 MiB (4,400,026 B), projected `10000` msgs): Cold Open (warm cache) p50 43.017 ms (min 35.982, p95 52.497, iqr 4.893, n=10); Cold Open (`fadvise` evicted) p50 48.892 ms (min 40.751, p95 58.279, iqr 4.316, n=10); Project p50 5.988 ms (min 5.447, p95 12.691, iqr 2.235, n=15); Node RSS `256.94 MiB`.
  - **N = 100,000** (log 41.98 MiB (44,023,085 B), projected `100000` msgs): Cold Open (warm cache) p50 545.894 ms (min 528.427, p95 626.472, iqr 48.388, n=5); Cold Open (`fadvise` evicted) p50 668.170 ms (min 561.033, p95 740.193, iqr 59.877, n=5); Project p50 668.302 ms (min 649.815, p95 712.528, iqr 21.036, n=15); Node RSS `772.51 MiB`.

### DeepSeek Harness (dsh) — @deepseek-ai/dsh-session-persistence-jsonl (checksummed zstd / plain JSONL generations)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **Shipped Default (`compression: zstd`)**:
  - **N = 100** (zstd log 0.00 MiB (3,338 B), exact loaded `100` events): Cold Open+Read (warm cache) p50 2.344 ms (min 2.005, p95 9.745, iqr 1.864, n=10); Cold Open+Read (`fadvise` evicted) p50 4.515 ms (min 3.135, p95 12.925, iqr 2.277, n=10); Durable Append p50 3.253 ms (min 2.672, p95 4.273, iqr 0.747, n=15); Node RSS `87.05 MiB`.
  - **N = 10,000** (zstd log 0.28 MiB (289,184 B), exact loaded `10,000` events): Cold Open+Read (warm cache) p50 53.299 ms (min 47.576, p95 70.567, iqr 3.762, n=10); Cold Open+Read (`fadvise` evicted) p50 59.778 ms (min 55.164, p95 79.538, iqr 17.751, n=10); Durable Append p50 2.749 ms (min 2.325, p95 4.486, iqr 0.796, n=15); Node RSS `265.99 MiB`.
  - **N = 100,000** (zstd log 2.73 MiB (2,865,869 B), exact loaded `100,000` events): Cold Open+Read (warm cache) p50 479.517 ms (min 467.643, p95 583.973, iqr 11.729, n=5); Cold Open+Read (`fadvise` evicted) p50 478.250 ms (min 438.902, p95 561.972, iqr 62.978, n=5); Durable Append p50 3.191 ms (min 2.365, p95 4.903, iqr 0.490, n=15); Node RSS `698.88 MiB`.
  - **N = 1,000,000** (zstd log 27.32 MiB (28,651,112 B), exact loaded `1,000,000` events): Cold Open+Read (warm cache) p50 4884.568 ms (min 3966.256, p95 6021.898, iqr 1091.006, n=3); Cold Open+Read (`fadvise` evicted) p50 4562.367 ms (min 4262.992, p95 4661.769, iqr 204.911, n=3); Durable Append p50 2.530 ms (min 2.015, p95 6.371, iqr 0.664, n=15); Node RSS `1774.87 MiB`.
- **Uncompressed Ablation (`compression: none`)**:
  - **N = 100** (raw JSONL 0.03 MiB (27,160 B), exact loaded `100` events): Cold Open+Read (warm cache) p50 2.518 ms (min 2.040, p95 10.814, iqr 1.244, n=10); Cold Open+Read (`fadvise` evicted) p50 4.165 ms (min 3.181, p95 7.685, iqr 1.616, n=10); Durable Append p50 3.226 ms (min 2.654, p95 5.839, iqr 0.501, n=15); Node RSS `83.55 MiB`.
  - **N = 10,000** (raw JSONL 2.61 MiB (2,740,331 B), exact loaded `10,000` events): Cold Open+Read (warm cache) p50 51.798 ms (min 46.680, p95 55.291, iqr 3.957, n=10); Cold Open+Read (`fadvise` evicted) p50 60.432 ms (min 49.164, p95 95.503, iqr 21.289, n=10); Durable Append p50 2.432 ms (min 2.163, p95 3.325, iqr 0.361, n=15); Node RSS `265.34 MiB`.
  - **N = 100,000** (raw JSONL 26.35 MiB (27,625,890 B), exact loaded `100,000` events): Cold Open+Read (warm cache) p50 463.658 ms (min 423.579, p95 532.053, iqr 71.740, n=5); Cold Open+Read (`fadvise` evicted) p50 497.768 ms (min 417.154, p95 535.706, iqr 37.454, n=5); Durable Append p50 2.474 ms (min 2.196, p95 3.245, iqr 0.410, n=15); Node RSS `549.71 MiB`.

## 7. Branch & Fork Scaling ($N = 10^2 \dots 10^6$)

### Relay — Zero-Copy In-Session Branch (`Checkout` + `Append`)
- **N = 100**: `9.643 ms`, disk delta `335 B`.
- **N = 10,000**: `34.686 ms`, disk delta `335 B`.
- **N = 100,000**: `263.099 ms`, disk delta `335 B`.
- **N = 1,000,000**: `5663.005 ms`, disk delta `335 B`.

### Pi Coding Agent — In-File `branch()` vs Standalone `createBranchedSession()`
- **N = 100**: in-file `branch()+append` `0.535 ms` (disk delta `174 B`); standalone `createBranchedSession` `1.980 ms` (disk delta 0.04 MiB (43,918 B)).
- **N = 10,000**: in-file `branch()+append` `0.749 ms` (disk delta `174 B`); standalone `createBranchedSession` `28.782 ms` (disk delta 4.20 MiB (4,399,820 B)).
- **N = 100,000**: in-file `branch()+append` `1.191 ms` (disk delta `174 B`); standalone `createBranchedSession` `987.526 ms` (disk delta 41.98 MiB (44,022,882 B)).

## 8. Large Payload Append (128 KiB) & Torn-Tail Crash Recovery (N = 10,000)

- **Relay 128 KiB append**: `3.315 ms`, log delta `131,262 B`, total disk delta `131,262 B`.
- **Relay torn-tail crash recovery**: status `auto_repaired_and_appended`, recovery `46.308491 ms`, entries after reopen `10001` / expected `10001`.
- **Pi Coding Agent 128 KiB append**: `0.560 ms`, log delta `0 B`, total disk delta `0 B`.
- **Pi Coding Agent torn-tail crash recovery**: status `torn_line_not_truncated_fused_append_lost`, recovery `44.6953 ms`, entries after reopen `10000` / expected `10001`.
- **DeepSeek Harness (dsh) 128 KiB append**: `3.542 ms`, total disk delta `184 B`.
- **DeepSeek Harness (dsh) torn-tail crash recovery**: status `auto_repaired_and_appended`, recovery `53.9033 ms`, entries after reopen `10017` / expected `10017`.

## 9. Methodological Notes & Threats to Validity

- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`.
- **OS page-cache eviction**: Evicted cold opens call `posix_fadvise(POSIX_FADV_DONTNEED)` on the session log files outside the timed window before every iteration; warm-cache numbers are reported side by side for transparency.
- **Compacted vs. uncompacted control**: Reporting both compacted (active tail = 50) and uncompacted full-history runs eliminates cherry-picking and exposes each engine's true $O(\text{tail})$ fast path alongside its $O(N)$ worst-case slope.
- **dsh event envelope**: To satisfy `dsh` v4's strict turn/step lifecycle validator without inflating event counts beyond $N$ with extra `turn/start`/`step/start` wrapper rows, `dsh` fixtures emit $N$ identified `user/message` events carrying the exact canonical text payloads.

