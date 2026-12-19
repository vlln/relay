# Empirical Cross-Harness Benchmark Report (v2)

> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. Every number below is measured directly on the same host with zero manual transcription.

## 1. Measurement Host & Toolchains

- **Captured (UTC)**: `2026-12-19T14:30:47Z`
- **CPU**: `Intel(R) Xeon(R) 6985P-C` (2 logical cores)
- **Memory**: `7.76 GiB`
- **OS / Kernel**: `Linux 6.12.117+ (x86_64)`
- **Workspace Filesystem**: `xfs`
- **Toolchains**: `go version go1.27.5 linux/amd64`, `node v24.24.0`, `python 3.11.2`, `git version 2.39.5`

## 2. Pinned Target Manifest

- **Relay (`relay`)**: Go, observed `relay 3.0.0-dev`, pinned `ceb26412241f5a3328d4df97a8001d871da4bc24`, runtime `none`, storage engine: ext/store (append-only JSONL branch log + O(tail) compaction tail reader).

## 3. Canonical Workload Construction

All session-scaling fixtures are deterministically generated from `benchmarks/corpus/generate.py` using `SplitMix64(seed=20261219)` with base timestamp `1797638400000` ms and a repeating 4-event turn cycle (user prompt, assistant tool call, tool result, assistant response). We measure both **compacted** histories (tail `50` active events) and **uncompacted worst-case** histories, plus both **warm OS page cache** and **`posix_fadvise(POSIX_FADV_DONTNEED)` evicted** cold opens.

- **N = 100**: avg logical event `178.9 B`, compaction at index `50`, active tail `50`, boundary SHA-256 `edf1541aed1ae288...`
- **N = 10,000**: avg logical event `180.2 B`, compaction at index `9950`, active tail `50`, boundary SHA-256 `ff99b8b6d2602d31...`
- **N = 100,000**: avg logical event `180.8 B`, compaction at index `99950`, active tail `50`, boundary SHA-256 `160f6d815349c68c...`
- **N = 1,000,000**: avg logical event `181.4 B`, compaction at index `999950`, active tail `50`, boundary SHA-256 `514863f46212f749...`

## 4. Delivery Footprint & Measured Binary Linkage

- **Relay (`single_static_binary`)**: installed closure 7.69 MiB (8,061,088 B) across `1` files; runtime binary 0.00 MiB (0 B); total with runtime 7.69 MiB (8,061,088 B); `0` direct deps / `0` transitive packages.
  - Layer 0 pure deterministic kernel: `1,209` SLOC (zero OS/network/time/rand imports).

## 5. CLI Process Startup Latency & Peak RSS

Measured with `os.wait4()` (`ru_maxrss` in KiB) and `time.perf_counter_ns()` after 2 warmup runs on warm OS page cache.

### Relay (`relay 3.0.0-dev`)
- `--version`: p50 1.938 ms (min 1.678, p95 2.082, iqr 0.153, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)
- `--help`: p50 1.929 ms (min 1.549, p95 2.332, iqr 0.278, n=15), Peak RSS p50 9.62 MiB (max 9.62 MiB)

## 6. Session Storage & Scaling ($N = 10^2 \dots 10^6$)

### Relay — ext/store (append-only JSONL branch log + O(tail) compaction tail reader)
- Append durability semantics: durably synced (`fdatasync`/`fsync`).
- **Compacted (active tail = 50)**:
  - **N = 100** (log 0.02 MiB (23,612 B), projected `49` msgs): Cold Open (warm cache) p50 0.191 ms (min 0.173, p95 0.226, iqr 0.018, n=10); Cold Open (`fadvise` evicted) p50 0.253 ms (min 0.220, p95 0.412, iqr 0.033, n=10); Project p50 0.020 ms (min 0.011, p95 0.137, iqr 0.019, n=15); Durable Append p50 1.901 ms (min 1.693, p95 2.090, iqr 0.171, n=15); HeapAlloc `0.33 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,283 B), projected `49` msgs): Cold Open (warm cache) p50 0.175 ms (min 0.155, p95 0.628, iqr 0.079, n=10); Cold Open (`fadvise` evicted) p50 0.251 ms (min 0.180, p95 0.422, iqr 0.034, n=10); Project p50 0.012 ms (min 0.007, p95 0.026, iqr 0.012, n=15); Durable Append p50 1.895 ms (min 1.755, p95 2.262, iqr 0.306, n=15); HeapAlloc `9.53 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,842 B), projected `49` msgs): Cold Open (warm cache) p50 0.170 ms (min 0.156, p95 0.186, iqr 0.015, n=5); Cold Open (`fadvise` evicted) p50 0.290 ms (min 0.185, p95 0.513, iqr 0.311, n=5); Project p50 0.008 ms (min 0.007, p95 0.086, iqr 0.004, n=15); Durable Append p50 1.910 ms (min 1.736, p95 2.394, iqr 0.092, n=15); HeapAlloc `1.85 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,689 B), projected `49` msgs): Cold Open (warm cache) p50 0.150 ms (min 0.141, p95 0.170, iqr 0.002, n=5); Cold Open (`fadvise` evicted) p50 0.162 ms (min 0.139, p95 0.454, iqr 0.019, n=5); Project p50 0.007 ms (min 0.006, p95 0.015, iqr 0.002, n=15); Durable Append p50 2.332 ms (min 2.135, p95 2.655, iqr 0.204, n=15); HeapAlloc `2.77 MiB`.
- **Uncompacted Worst-Case (full history replay, no compaction record)**:
  - **N = 100** (log 0.02 MiB (23,678 B), projected `100` msgs): Cold Open (warm cache) p50 0.202 ms (min 0.183, p95 0.217, iqr 0.012, n=10); Cold Open (`fadvise` evicted) p50 0.258 ms (min 0.232, p95 0.482, iqr 0.022, n=10); Project p50 0.066 ms (min 0.030, p95 0.199, iqr 0.047, n=15); HeapAlloc `0.64 MiB`.
  - **N = 10,000** (log 2.26 MiB (2,372,347 B), projected `10000` msgs): Cold Open (warm cache) p50 37.304 ms (min 36.480, p95 39.378, iqr 1.681, n=10); Cold Open (`fadvise` evicted) p50 41.363 ms (min 37.879, p95 42.338, iqr 0.849, n=10); Project p50 5.601 ms (min 2.353, p95 11.550, iqr 3.415, n=15); HeapAlloc `11.70 MiB`.
  - **N = 100,000** (log 22.65 MiB (23,747,905 B), projected `100000` msgs): Cold Open (warm cache) p50 221.887 ms (min 220.530, p95 247.671, iqr 5.838, n=5); Cold Open (`fadvise` evicted) p50 257.837 ms (min 212.981, p95 271.580, iqr 34.235, n=5); Project p50 51.291 ms (min 31.585, p95 147.286, iqr 19.484, n=15); HeapAlloc `114.00 MiB`.
  - **N = 1,000,000** (log 226.72 MiB (237,729,751 B), projected `1000000` msgs): Cold Open (warm cache) p50 2255.757 ms (min 2011.000, p95 2511.256, iqr 314.977, n=5); Cold Open (`fadvise` evicted) p50 2470.948 ms (min 2019.358, p95 3160.951, iqr 141.569, n=5); Project p50 496.878 ms (min 365.283, p95 1502.519, iqr 223.861, n=15); HeapAlloc `1674.09 MiB`.

## 7. Branch & Fork Scaling ($N = 10^2 \dots 10^6$)

### Relay — Zero-Copy In-Session Branch (`Checkout` + `Append`)
- **N = 100**: `12.484 ms`, disk delta `335 B`.
- **N = 10,000**: `9.398 ms`, disk delta `335 B`.
- **N = 100,000**: `16.480 ms`, disk delta `335 B`.
- **N = 1,000,000**: `199.970 ms`, disk delta `335 B`.

## 8. Large Payload Append (128 KiB) & Torn-Tail Crash Recovery (N = 10,000)

- **Relay 128 KiB append**: `3.227 ms`, log delta `131,262 B`, total disk delta `131,262 B`.
- **Relay torn-tail crash recovery**: status `auto_repaired_and_appended`, recovery `44.940263 ms`, entries after reopen `10001` / expected `10001`.

## 9. Methodological Notes & Threats to Validity

- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`.
- **OS page-cache eviction**: Evicted cold opens call `posix_fadvise(POSIX_FADV_DONTNEED)` on the session log files outside the timed window before every iteration; warm-cache numbers are reported side by side for transparency.
- **Compacted vs. uncompacted control**: Reporting both compacted (active tail = 50) and uncompacted full-history runs eliminates cherry-picking and exposes each engine's true $O(\text{tail})$ fast path alongside its $O(N)$ worst-case slope.
- **dsh event envelope**: To satisfy `dsh` v4's strict turn/step lifecycle validator without inflating event counts beyond $N$ with extra `turn/start`/`step/start` wrapper rows, `dsh` fixtures emit $N$ identified `user/message` events carrying the exact canonical text payloads.

