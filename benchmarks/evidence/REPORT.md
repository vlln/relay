# Empirical Cross-Harness Benchmark Report (v2)

> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. Every number below is measured directly on the same host with zero manual transcription.

## 1. Measurement Host & Toolchains

- **Captured (UTC)**: `2026-12-19T14:47:32Z`
- **CPU**: `Intel(R) Xeon(R) 6985P-C` (2 logical cores)
- **Memory**: `7.76 GiB`
- **OS / Kernel**: `Linux 6.12.117+ (x86_64)`
- **Workspace Filesystem**: `xfs`
- **Toolchains**: `go version go1.27.5 linux/amd64`, `node v24.24.0`, `python 3.11.2`, `git version 2.39.5`

## 2. Pinned Target Manifest

- **Relay (`relay`)**: Go, observed `relay 3.0.0-dev`, pinned `4120aa8f79b2d9ad6a1597b356a35b454a053372` (working tree dirty), runtime `none`, storage engine: ext/store (append-only JSONL branch log + O(tail) compaction tail reader).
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
- `--version`: p50 1.947 ms (min 1.665, p95 2.203, iqr 0.188, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)
- `--help`: p50 1.814 ms (min 1.546, p95 1.961, iqr 0.172, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)

### Vercel fx (`0.0.21`)
- `--version`: p50 0.344 ms (min 0.290, p95 0.565, iqr 0.036, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)
- `--help`: p50 0.220 ms (min 0.203, p95 0.295, iqr 0.038, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)

### Pi Coding Agent (`0.73.1`)
- `--version`: p50 612.779 ms (min 591.735, p95 687.554, iqr 31.298, n=15), Peak RSS p50 148.70 MiB (max 149.61 MiB)
- `--help`: p50 627.732 ms (min 604.509, p95 707.517, iqr 11.375, n=15), Peak RSS p50 150.32 MiB (max 150.92 MiB)

### DeepSeek Harness (dsh) (`0.3.0-rc.4`)
- `--version`: p50 104.523 ms (min 97.052, p95 111.926, iqr 4.722, n=15), Peak RSS p50 62.07 MiB (max 62.27 MiB)
- `--help`: p50 102.635 ms (min 98.366, p95 110.935, iqr 3.520, n=15), Peak RSS p50 62.03 MiB (max 62.48 MiB)

## 6. Session Storage & Scaling ($N = 10^2 \dots 10^6$)

### Relay — ext/store (append-only JSONL branch log + O(tail) compaction tail reader)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **Compacted (active tail = 50)**:
  - **N = 100** (log 0.02 MiB (23,612 B), projected `49` msgs): Cold Open (warm cache) p50 0.190 ms (min 0.183, p95 0.238, iqr 0.021, n=10); Cold Open (`fadvise` evicted) p50 0.293 ms (min 0.247, p95 0.521, iqr 0.037, n=10); Project p50 0.024 ms (min 0.018, p95 0.382, iqr 0.013, n=15); Durable Append p50 1.850 ms (min 1.468, p95 2.043, iqr 0.124, n=15); HeapAlloc `0.41 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,283 B), projected `49` msgs): Cold Open (warm cache) p50 0.181 ms (min 0.150, p95 0.626, iqr 0.069, n=10); Cold Open (`fadvise` evicted) p50 0.298 ms (min 0.266, p95 0.584, iqr 0.120, n=10); Project p50 0.010 ms (min 0.007, p95 0.043, iqr 0.007, n=15); Durable Append p50 1.927 ms (min 1.670, p95 2.217, iqr 0.083, n=15); HeapAlloc `11.77 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,842 B), projected `49` msgs): Cold Open (warm cache) p50 0.230 ms (min 0.173, p95 0.469, iqr 0.051, n=5); Cold Open (`fadvise` evicted) p50 0.289 ms (min 0.252, p95 0.669, iqr 0.032, n=5); Project p50 0.008 ms (min 0.006, p95 0.028, iqr 0.002, n=15); Durable Append p50 2.402 ms (min 2.132, p95 2.845, iqr 0.143, n=15); HeapAlloc `1.19 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,689 B), projected `49` msgs): Cold Open (warm cache) p50 0.176 ms (min 0.161, p95 0.405, iqr 0.022, n=5); Cold Open (`fadvise` evicted) p50 0.289 ms (min 0.239, p95 0.681, iqr 0.009, n=5); Project p50 0.010 ms (min 0.008, p95 0.024, iqr 0.002, n=15); Durable Append p50 1.995 ms (min 1.732, p95 2.606, iqr 0.289, n=15); HeapAlloc `0.84 MiB`.
- **Uncompacted Worst-Case (full history replay, no compaction record)**:
  - **N = 100** (log 0.02 MiB (23,678 B), projected `100` msgs): Cold Open (warm cache) p50 0.202 ms (min 0.181, p95 0.229, iqr 0.016, n=10); Cold Open (`fadvise` evicted) p50 0.280 ms (min 0.249, p95 0.489, iqr 0.025, n=10); Project p50 0.037 ms (min 0.025, p95 0.384, iqr 0.017, n=15); HeapAlloc `0.69 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,347 B), projected `10000` msgs): Cold Open (warm cache) p50 34.549 ms (min 33.729, p95 35.579, iqr 1.276, n=10); Cold Open (`fadvise` evicted) p50 40.885 ms (min 34.980, p95 42.207, iqr 1.701, n=10); Project p50 2.969 ms (min 1.289, p95 5.449, iqr 1.637, n=15); HeapAlloc `20.93 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,905 B), projected `100000` msgs): Cold Open (warm cache) p50 204.027 ms (min 200.779, p95 207.783, iqr 3.862, n=5); Cold Open (`fadvise` evicted) p50 206.939 ms (min 205.992, p95 248.640, iqr 2.706, n=5); Project p50 47.579 ms (min 33.792, p95 70.238, iqr 10.105, n=15); HeapAlloc `113.35 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,751 B), projected `1000000` msgs): Cold Open (warm cache) p50 2307.140 ms (min 2208.714, p95 2367.315, iqr 112.305, n=5); Cold Open (`fadvise` evicted) p50 2551.933 ms (min 2220.791, p95 2806.027, iqr 241.026, n=5); Project p50 569.210 ms (min 357.312, p95 1506.875, iqr 285.397, n=15); HeapAlloc `1593.87 MiB`.

### Vercel fx — native schema-v3 projected session.json + events.jsonl + commit watermark
- **N = 100** (sparse `events.jsonl` 0.02 MiB (24,000 B)): `fx sessions` (projected schema-v3) p50 0.529 ms (min 0.499, p95 0.567, iqr 0.027, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 10,000** (sparse `events.jsonl` 2.29 MiB (2,400,000 B)): `fx sessions` (projected schema-v3) p50 0.518 ms (min 0.488, p95 0.629, iqr 0.039, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 100,000** (sparse `events.jsonl` 22.89 MiB (24,000,000 B)): `fx sessions` (projected schema-v3) p50 0.512 ms (min 0.476, p95 0.733, iqr 0.029, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- **N = 1,000,000** (sparse `events.jsonl` 228.88 MiB (240,000,000 B)): `fx sessions` (projected schema-v3) p50 0.525 ms (min 0.471, p95 0.561, iqr 0.055, n=7), Peak RSS p50 9.62 MiB (max 9.62 MiB).
- Note: `fx` ships as a standalone CLI binary without a public embeddable library API for raw in-process Open/Project/Append/Fork microbenchmarks.

### Pi Coding Agent — SessionManager (JSONL parentId tree + compaction entry)
- Append durability semantics: buffered OS write (no `fsync` per append).
- **Compacted (active tail = 50)**:
  - **N = 100** (log 0.04 MiB (43,787 B), projected `50` msgs): Cold Open (warm cache) p50 0.388 ms (min 0.303, p95 0.927, iqr 0.191, n=10); Cold Open (`fadvise` evicted) p50 1.156 ms (min 0.749, p95 1.873, iqr 0.254, n=10); Project p50 0.030 ms (min 0.022, p95 0.198, iqr 0.017, n=15); Append (no fsync) p50 0.019 ms (min 0.008, p95 0.204, iqr 0.013, n=15); Node RSS `52.67 MiB`.
  - **N = 10,000** (log 4.20 MiB (4,399,687 B), projected `50` msgs): Cold Open (warm cache) p50 41.959 ms (min 35.138, p95 51.215, iqr 3.854, n=10); Cold Open (`fadvise` evicted) p50 46.318 ms (min 38.014, p95 55.597, iqr 5.954, n=10); Project p50 7.161 ms (min 5.649, p95 11.992, iqr 1.774, n=15); Append (no fsync) p50 0.012 ms (min 0.008, p95 0.298, iqr 0.017, n=15); Node RSS `236.61 MiB`.
  - **N = 100,000** (log 41.98 MiB (44,022,748 B), projected `50` msgs): Cold Open (warm cache) p50 586.610 ms (min 542.456, p95 677.456, iqr 92.401, n=5); Cold Open (`fadvise` evicted) p50 626.343 ms (min 557.771, p95 734.685, iqr 100.186, n=5); Project p50 676.155 ms (min 663.816, p95 697.486, iqr 8.827, n=15); Append (no fsync) p50 0.016 ms (min 0.009, p95 0.455, iqr 0.020, n=15); Node RSS `783.19 MiB`.
  - **N = 1,000,000**: `timeout` (exceeded 60s timeout)
- **Uncompacted Worst-Case (no compaction record)**:
  - **N = 100** (log 0.04 MiB (44,130 B), projected `100` msgs): Cold Open (warm cache) p50 0.350 ms (min 0.315, p95 0.847, iqr 0.119, n=10); Cold Open (`fadvise` evicted) p50 0.773 ms (min 0.631, p95 1.640, iqr 0.198, n=10); Project p50 0.025 ms (min 0.016, p95 0.206, iqr 0.026, n=15); Node RSS `52.74 MiB`.
  - **N = 10,000** (log 4.20 MiB (4,400,026 B), projected `10000` msgs): Cold Open (warm cache) p50 46.770 ms (min 37.205, p95 60.413, iqr 8.620, n=10); Cold Open (`fadvise` evicted) p50 52.047 ms (min 43.711, p95 60.184, iqr 9.187, n=10); Project p50 6.196 ms (min 5.631, p95 16.632, iqr 3.741, n=15); Node RSS `256.81 MiB`.
  - **N = 100,000** (log 41.98 MiB (44,023,085 B), projected `100000` msgs): Cold Open (warm cache) p50 600.803 ms (min 584.529, p95 753.334, iqr 147.132, n=5); Cold Open (`fadvise` evicted) p50 623.483 ms (min 589.502, p95 767.659, iqr 31.773, n=5); Project p50 673.540 ms (min 652.500, p95 683.720, iqr 9.376, n=15); Node RSS `790.42 MiB`.

### DeepSeek Harness (dsh) — @deepseek-ai/dsh-session-persistence-jsonl (checksummed zstd / plain JSONL generations)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **Shipped Default (`compression: zstd`)**:
  - **N = 100** (zstd log 0.00 MiB (3,338 B), exact loaded `100` events): Cold Open+Read (warm cache) p50 3.692 ms (min 2.174, p95 11.758, iqr 2.143, n=10); Cold Open+Read (`fadvise` evicted) p50 6.010 ms (min 4.381, p95 17.655, iqr 3.417, n=10); Durable Append p50 3.296 ms (min 2.607, p95 6.381, iqr 0.769, n=15); Node RSS `85.03 MiB`.
  - **N = 10,000** (zstd log 0.28 MiB (289,184 B), exact loaded `10,000` events): Cold Open+Read (warm cache) p50 64.524 ms (min 53.856, p95 96.609, iqr 18.420, n=10); Cold Open+Read (`fadvise` evicted) p50 69.030 ms (min 60.785, p95 95.396, iqr 13.455, n=10); Durable Append p50 3.045 ms (min 2.670, p95 8.555, iqr 1.076, n=15); Node RSS `287.38 MiB`.
  - **N = 100,000** (zstd log 2.73 MiB (2,865,869 B), exact loaded `100,000` events): Cold Open+Read (warm cache) p50 500.149 ms (min 444.774, p95 608.437, iqr 20.386, n=5); Cold Open+Read (`fadvise` evicted) p50 515.315 ms (min 456.886, p95 570.578, iqr 83.485, n=5); Durable Append p50 3.228 ms (min 2.420, p95 8.804, iqr 0.591, n=15); Node RSS `700.76 MiB`.
  - **N = 1,000,000** (zstd log 27.32 MiB (28,651,112 B), exact loaded `1,000,000` events): Cold Open+Read (warm cache) p50 5101.084 ms (min 4511.245, p95 6001.158, iqr 794.961, n=3); Cold Open+Read (`fadvise` evicted) p50 4937.689 ms (min 4555.770, p95 4999.374, iqr 225.229, n=3); Durable Append p50 3.381 ms (min 2.809, p95 5.619, iqr 0.789, n=15); Node RSS `1750.81 MiB`.
- **Uncompressed Ablation (`compression: none`)**:
  - **N = 100** (raw JSONL 0.03 MiB (27,160 B), exact loaded `100` events): Cold Open+Read (warm cache) p50 2.946 ms (min 2.174, p95 15.124, iqr 1.923, n=10); Cold Open+Read (`fadvise` evicted) p50 5.551 ms (min 4.022, p95 8.647, iqr 2.846, n=10); Durable Append p50 2.786 ms (min 2.511, p95 5.140, iqr 0.185, n=15); Node RSS `83.98 MiB`.
  - **N = 10,000** (raw JSONL 2.61 MiB (2,740,331 B), exact loaded `10,000` events): Cold Open+Read (warm cache) p50 55.126 ms (min 45.675, p95 65.303, iqr 1.931, n=10); Cold Open+Read (`fadvise` evicted) p50 67.306 ms (min 54.429, p95 93.078, iqr 24.856, n=10); Durable Append p50 2.553 ms (min 2.164, p95 5.258, iqr 0.577, n=15); Node RSS `302.67 MiB`.
  - **N = 100,000** (raw JSONL 26.35 MiB (27,625,890 B), exact loaded `100,000` events): Cold Open+Read (warm cache) p50 528.966 ms (min 437.083, p95 555.408, iqr 110.775, n=5); Cold Open+Read (`fadvise` evicted) p50 500.774 ms (min 456.516, p95 533.263, iqr 33.192, n=5); Durable Append p50 2.413 ms (min 2.079, p95 8.027, iqr 0.481, n=15); Node RSS `473.16 MiB`.

## 7. Branch & Fork Scaling ($N = 10^2 \dots 10^6$)

### Relay — Zero-Copy In-Session Branch (`Checkout` + `Append`)
- **N = 100**: `7.666 ms`, disk delta `335 B`.
- **N = 10,000**: `8.625 ms`, disk delta `335 B`.
- **N = 100,000**: `8.423 ms`, disk delta `335 B`.
- **N = 1,000,000**: `9.449 ms`, disk delta `335 B`.

### Vercel fx (`0.0.21`) — `fx session fork <id> --json` (v2 CRC32C-framed `log.jsonl`)
- **N = 100** (actual `96` events, `18` turns, log `17,233 B`): `21.81 ms`, disk delta `18,389 B` (`18.0 KiB`), `files_complete: true`.
- **N = 10,000** (actual `9,996` events, `1,998` turns, log `1,868,261 B`): `54.00 ms`, disk delta `1,869,975 B` (`1.78 MiB`), `files_complete: true`.
- **N = 100,000** (actual `99,996` events, `19,998` turns, log `18,892,255 B`): `591.84 ms`, disk delta `18,893,989 B` (`18.02 MiB`), `files_complete: true`.

### DeepSeek Harness (`dsh 0.3.0-rc.4`) — Native `JsonlSessionPersistence.create({ parentSource })` Fork
- **`compression: none`**:
  - **N = 100** (base `19,430 B`): `3.81 ms`, disk delta `19,461 B`.
  - **N = 10,000** (base `1,986,834 B`): `81.20 ms`, disk delta `1,986,867 B` (`1.89 MiB`).
  - **N = 100,000** (base `20,166,836 B`): `753.78 ms`, disk delta `20,166,870 B` (`19.23 MiB`).
- **`compression: zstd` (shipped default)**:
  - **N = 100** (base `815 B`): `3.56 ms`, disk delta `832 B`.
  - **N = 10,000** (base `29,702 B`): `98.90 ms`, disk delta `28,519 B`.
  - **N = 100,000** (base `310,444 B`): `809.15 ms`, disk delta `299,106 B` (`292.1 KiB`).

### Pi Coding Agent — In-File `branch()` vs Standalone `createBranchedSession()`
- **N = 100**: in-file `branch()+append` `0.038 ms` (disk delta `174 B`); standalone `createBranchedSession` `2.125 ms` (disk delta 0.04 MiB (43,918 B)).
- **N = 10,000**: in-file `branch()+append` `0.088 ms` (disk delta `174 B`); standalone `createBranchedSession` `32.226 ms` (disk delta 4.20 MiB (4,399,820 B)).
- **N = 100,000**: in-file `branch()+append` `0.067 ms` (disk delta `174 B`); standalone `createBranchedSession` `1007.863 ms` (disk delta 41.98 MiB (44,022,882 B)).

## 8. Large Payload Append (128 KiB) & Torn-Tail Crash Recovery (N = 10,000)

- **Relay 128 KiB append**: `4.956 ms`, log delta `601 B`, total disk delta `131,673 B`.
- **Relay torn-tail crash recovery**: status `auto_repaired_and_appended`, recovery `43.037173 ms`, entries after reopen `10001` / expected `10001`.
- **Pi Coding Agent 128 KiB append**: `0.507 ms`, log delta `131,332 B`, total disk delta `131,332 B`.
- **Pi Coding Agent torn-tail crash recovery**: status `torn_line_not_truncated_fused_append_lost`, recovery `43.7986 ms`, entries after reopen `10000` / expected `10001`.
- **DeepSeek Harness (dsh) 128 KiB append**: `3.383 ms`, total disk delta `184 B`.
- **DeepSeek Harness (dsh) torn-tail crash recovery**: status `auto_repaired_and_appended`, recovery `58.7382 ms`, entries after reopen `10017` / expected `10017`.
- **Vercel fx (`0.0.21`) torn-tail crash recovery** (`10,000` valid CRC32C-framed events, `1,999` turns, `1,682,992 B` + `103 B` truncated tail): `fx session recover` status `recovered`, recovery `34.56 ms`, `10,000` valid lines (`contains_torn: false`, `permission_rules_dropped: false`), copy disk delta `1,683,714 B` (`1.61 MiB`). Direct `fx session --id <id> --tail 5 --json` (`27.53 ms`) and `fx session fork` (`51.24 ms`) also succeed with `1,999` valid turns.

## 9. Methodological Notes & Threats to Validity

- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`.
- **OS page-cache eviction**: Evicted cold opens call `posix_fadvise(POSIX_FADV_DONTNEED)` on the session log files outside the timed window before every iteration; warm-cache numbers are reported side by side for transparency.
- **Compacted vs. uncompacted control**: Reporting both compacted (active tail = 50) and uncompacted full-history runs eliminates cherry-picking and exposes each engine's true $O(\text{tail})$ fast path alongside its $O(N)$ worst-case slope.
- **dsh event envelope**: To satisfy `dsh` v4's strict turn/step lifecycle validator without inflating event counts beyond $N$ with extra `turn/start`/`step/start` wrapper rows, `dsh` fixtures emit $N$ identified `user/message` events carrying the exact canonical text payloads.

## 10. Relay Micro-Benchmarks (`benchmarks/micro`)

Raw output: [`micro-latest.json`](micro-latest.json) · runner: `go run ./benchmarks/micro --bin ./relay --profile <dir>`.

### 10.1 Concurrent Worker Density (`./relay rpc`)

| Workers | Wall (ms) | Ready p50 (ms) | Ready p99 (ms) | Total RSS (MiB) | Avg RSS / worker (MiB) |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 2.471 | 2.340 | 2.340 | 6.93 | 6.93 |
| 10 | 12.719 | 8.492 | 10.309 | 68.77 | 6.88 |
| 25 | 30.635 | 14.281 | 23.750 | 172.38 | 6.90 |
| 50 | 62.382 | 35.993 | 51.484 | 343.81 | 6.88 |

### 10.2 Incremental `Append` Latency Distribution (1,000 appends)

| Base entries | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) | avg (ms) |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 0.002 | 0.005 | 0.016 | 0.087 | 0.003 |
| 1,000 | 0.002 | 0.003 | 0.010 | 0.076 | 0.003 |
| 10,000 | 0.002 | 0.005 | 0.007 | 0.016 | 0.003 |

### 10.3 MCTS / Beam Search Fork Throughput (10 appends / fork)

After replacing full `manifest.json` rewrites (`1b20d0a`) with append-only `branches.jsonl`, an atomic `HEAD` pointer, and an $O(1)$ branch counter (`8a93d96`):

| Forks | Before (ms) | After (ms) | Per fork (after) | Disk delta / fork | Speedup |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 26.990 | **11.645** | `0.116 ms` | `1,707 B` | 2.3× |
| 1,000 | 1,388.677 | **125.713** | `0.126 ms` | `1,716 B` | **11.0×** |

Phase breakdown of `1,000` forks × `10` appends (`117.51 ms` profiled run): `1,000 × Checkout` `28.43 ms` (`28.4 µs/op`, `fsync + rename` on `HEAD`), `1,000 × 1st Append` `58.47 ms` (`58.5 µs/op`, `branches.jsonl` + `HEAD` + `open(O_CREATE)`), `9,000 × normal Append` `30.61 ms` (`3.4 µs/op`).

### 10.4 Deep Nested Branch Tree (20 levels × 5 entries = 100 records)

- `Open`: `0.415 ms`
- `PathToRoot` (100 entries across 20 branches): `0.010 ms`
- `Checkout` (level 1 / level 20): `0.038 ms` / `0.026 ms`

### 10.5 Cross-Harness Micro-Benchmark Comparison (`fx`, `dsh`, `pi`)

Raw outputs: [`fx-micro-latest.json`](fx-micro-latest.json) · [`dsh-micro-latest.json`](dsh-micro-latest.json) · [`pi-micro-latest.json`](pi-micro-latest.json).

#### Concurrent Worker Density (spawn → RPC ready, `/proc/<pid>/status` `VmRSS`)

| Harness | Workers | Wall (ms) | Ready p50 / p99 (ms) | Total RSS (MiB) | Avg RSS / worker (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `relay rpc` | 50 | 62.382 | 35.993 / 51.484 | 343.81 | 6.88 |
| `fx acp --full-access` (`0.0.21`) | 50 | 64.300 | **10.900 / 27.600** | **299.59** | **5.99** |
| `pi --mode rpc` (`0.73.1`, Node 24) | 25 | 15,457.82 | 15,013.50 / 15,298.98 | 3,555.77 | 142.23 |
| `pi --mode rpc` (`0.73.1`, Node 24) | 50 | timeout (>30s) | — | — | — |
| `dsh --profile acp` (`0.3.0-rc.4`, Node 24) | 1 | 1,183.92 | 1,183.41 / 1,183.41 | 238.50 | 238.50 |
| `dsh --profile acp` (`0.3.0-rc.4`, Node 24) | 10 | 9,877.11 | 9,717.28 / 9,803.53 | 2,339.10 | 233.91 |
| `dsh --profile acp` (`0.3.0-rc.4`, Node 24) | 25 | 28,598.69 | 28,061.92 / 28,448.67 | 5,923.44 | 236.94 |

#### Incremental `Append` Latency (1,000 sequential ops, no per-line `fsync`)

| Base entries | `relay` p50 / p99 / max (ms) | `fx` fmt-level* p50 / p99 / max (ms) | `dsh` (`none`) p50 / p99 / max (ms) | `pi` (`SessionManager`) p50 / p99 / max (ms) |
| ---: | ---: | ---: | ---: | ---: |
| 100 | **0.002 / 0.016 / 0.087** | 0.013 / 0.023 / 0.202 | 0.100 / 0.607 / 17.291 | 0.009 / 0.027 / 0.624 |
| 1,000 | **0.002 / 0.010 / 0.076** | 0.013 / 0.021 / 0.032 | 0.095 / 0.251 / 2.196 | 0.007 / 0.016 / 0.585 |
| 10,000 | **0.002 / 0.007 / 0.016** | 0.013 / 0.022 / 0.181 | 0.093 / 0.126 / 5.067 | 0.007 / 0.015 / 1.216 |

*`fx` exposes no standalone CLI append verb; numbers measure Python v2 CRC32C-framed appends to `log.jsonl`, not Zig runtime internals. `pi` requires at least one `assistant` message to enable real disk persistence in `_persist()` (seeded before timing); without one, `_persist()` runs an $O(N)$ `fileEntries.some(...)` scan on every append.*

#### MCTS / Beam Search Fork Throughput (`100` base entries, `10` writes / fork)

| Harness | 100 forks (ms / B per fork) | 1,000 forks (ms / B per fork) |
| --- | ---: | ---: |
| `relay` (`Checkout` + `Append`, atomic `HEAD`) | 11.645 ms / `1,707 B` | 125.713 ms / `1,716 B` |
| `fx session fork` (`0.0.21`, copy) | 252.10 ms / `19,173 B` | 2,251.70 ms / `18,696 B` |
| `dsh` (`none`, `parentSource` copy) | 187.75 ms / `20,175 B` | 1,827.38 ms / `20,188 B` |
| `pi` in-file `branch()` (in-memory `leafId` ptr) | **7.03 ms / `1,669 B`** | **77.31 ms / `1,679 B`** |
| `pi` standalone `createBranchedSession()` (export only) | 12.77 ms / `9,271 B` | 84.48 ms / `9,274 B` |

#### Deep Nested Branch Tree (`20` levels × `5` entries / level)

- **`relay`**: single store, `Open` `0.415 ms`, `PathToRoot` `0.010 ms` (`len=100`), `Checkout` root `0.038 ms` / tip `0.026 ms`.
- **`fx 0.0.21`**: 20 copy-based session dirs, total disk `228,605 B` (`root=1,562 B`, `tip=19,133 B`, $O(D^2)$ amplification), `inspect_tip` `1.08 ms`, `fork_root` `1.18 ms`, `fork_tip` `1.70 ms`.
- **`dsh 0.3.0-rc.4`** (`none`, with `session/end-seed` markers): 20 copy-based session dirs, total disk `210,434 B` (`tip=119` events), `open_tip` `2.428 ms`, `fork_root` `2.600 ms`, `fork_tip` `2.723 ms`.
- **`pi 0.73.1`**: single JSONL `17,407 B`, `open` `0.370 ms`, `getBranch` `0.010 ms` (`len=101`), `branch(root)` `0.001 ms`, `branch(tip)` `<0.001 ms`.
