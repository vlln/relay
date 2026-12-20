#!/usr/bin/env python3
"""Orchestrator for the Relay 4-way empirical benchmark suite (v2).

Usage:
  python3 benchmarks/run.py
  python3 benchmarks/run.py --targets relay,fx,pi,dsh --scales 100,10000,100000,1000000 --runs 15

Outputs:
  - benchmarks/evidence/latest.json   (complete machine-readable evidence)
  - benchmarks/evidence/REPORT.md     (auto-generated empirical report; zero hand-typed numbers)
"""

from __future__ import annotations

import argparse
import json
import shutil
import sys
from pathlib import Path
from typing import Any, Dict, List

BENCH_DIR = Path(__file__).resolve().parent
REPO_ROOT = BENCH_DIR.parent
sys.path.insert(0, str(BENCH_DIR))

from adapters.base import collect_host_metadata
from adapters.dsh import DshAdapter
from adapters.fx import FxAdapter
from adapters.pi import PiAdapter
from adapters.relay import RelayAdapter
from corpus.generate import corpus_manifest


ADAPTER_REGISTRY = {
    "relay": RelayAdapter,
    "fx": FxAdapter,
    "pi": PiAdapter,
    "dsh": DshAdapter,
}


def _fmt_mib(num_bytes: int | None) -> str:
    if num_bytes is None:
        return "n/a"
    return f"{num_bytes / (1024 * 1024):.2f} MiB ({num_bytes:,} B)"


def _fmt_ms(stats: Dict[str, Any] | None) -> str:
    if not stats:
        return "n/a"
    iqr = f", iqr {stats['iqr']:.3f}" if "iqr" in stats else ""
    return f"p50 {stats['p50']:.3f} ms (min {stats['min']:.3f}, p95 {stats['p95']:.3f}{iqr}, n={stats['n']})"


def _fmt_kib(stats: Dict[str, Any] | None) -> str:
    if not stats:
        return "n/a"
    return f"p50 {stats['p50'] / 1024:.2f} MiB (max {stats['max'] / 1024:.2f} MiB)"


def _fmt_err(res: Dict[str, Any]) -> str:
    if res.get("timeout_s"):
        return f"exceeded {res['timeout_s']}s timeout"
    if res.get("summary"):
        return str(res["summary"])
    err_txt = (res.get("stderr_head") or res.get("stderr") or res.get("status", "error")).splitlines()
    first = next((ln.strip() for ln in err_txt if ln.strip()), "error")
    return f"exit_code={res.get('exit_code')}: {first}"


def render_report(evidence: Dict[str, Any]) -> str:
    host = evidence["host"]
    corpus = evidence["corpus"]
    targets = evidence["targets"]
    order = [t for t in ("relay", "fx", "pi", "dsh") if t in targets]

    lines: List[str] = []
    lines.append("# Empirical Cross-Harness Benchmark Report (v2)")
    lines.append("")
    lines.append(
        "> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. "
        "Every number below is measured directly on the same host with zero manual transcription."
    )
    lines.append("")

    # 1. Environment
    lines.append("## 1. Measurement Host & Toolchains")
    lines.append("")
    lines.append(f"- **Captured (UTC)**: `{host['captured_at_utc']}`")
    lines.append(f"- **CPU**: `{host['cpu_model']}` ({host['cpu_logical_cores']} logical cores)")
    lines.append(f"- **Memory**: `{host['memory_total_gib']} GiB`")
    lines.append(f"- **OS / Kernel**: `{host['os']} {host['os_release']} ({host['arch']})`")
    lines.append(f"- **Workspace Filesystem**: `{host['workdir_filesystem']}`")
    lines.append(
        f"- **Toolchains**: `{host['toolchains']['go']}`, `node {host['toolchains']['node']}`, "
        f"`python {host['toolchains']['python']}`, `{host['toolchains']['git']}`"
    )
    lines.append("")

    # 2. Pinned Targets
    lines.append("## 2. Pinned Target Manifest")
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        ref = v.get("git_sha") or v.get("pinned_ref") or v.get("resolved_package_version") or v.get("pinned_version")
        dirty = " (working tree dirty)" if v.get("git_dirty") else ""
        obs = v.get("observed_version") or v.get("resolved_package_version") or v.get("pinned_version")
        lines.append(
            f"- **{v['name']} (`{tid}`)**: {v['language']}, observed `{obs}`, "
            f"pinned `{ref}`{dirty}, runtime `{v['runtime']}`, storage engine: {v['session_engine']}."
        )
    lines.append("")

    # 3. Canonical Workload Construction
    lines.append("## 3. Canonical Workload Construction")
    lines.append("")
    lines.append(
        f"All session-scaling fixtures are deterministically generated from `{corpus['generator']}` "
        f"using `{corpus['prng']}(seed={corpus['seed']})` with base timestamp `{corpus['base_timestamp_ms']}` ms "
        f"and a repeating 4-event turn cycle (user prompt, assistant tool call, tool result, assistant response). "
        f"We measure both **compacted** histories (tail `{corpus['compaction_tail_events']}` active events) and "
        f"**uncompacted worst-case** histories, plus both **warm OS page cache** and **`posix_fadvise(POSIX_FADV_DONTNEED)` evicted** cold opens."
    )
    lines.append("")
    for scale_str, meta in corpus["scales"].items():
        lines.append(
            f"- **N = {int(scale_str):,}**: avg logical event `{meta['avg_logical_event_bytes']} B`, "
            f"compaction at index `{meta['compaction_at_index']}`, active tail `{meta['active_tail_events']}`, "
            f"boundary SHA-256 `{meta['boundary_sha256'][:16]}...`"
        )
    lines.append("")

    # 4. Delivery Footprint
    lines.append("## 4. Delivery Footprint & Measured Binary Linkage")
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        fp = targets[tid]["footprint"]
        lines.append(
            f"- **{v['name']} (`{fp['delivery_model']}`)**: "
            f"installed closure {_fmt_mib(fp['installed_closure_bytes'])} across `{fp['installed_file_count']:,}` files; "
            f"runtime binary {_fmt_mib(fp['runtime_binary_bytes'])}; "
            f"total with runtime {_fmt_mib(fp['total_with_runtime_bytes'])}; "
            f"`{fp['direct_dependencies']}` direct deps / `{fp['transitive_packages']}` transitive packages."
        )
        if "layer0_core_sloc" in fp:
            lines.append(f"  - Layer 0 pure deterministic kernel: `{fp['layer0_core_sloc']:,}` SLOC (zero OS/network/time/rand imports).")
    lines.append("")

    # 5. CLI Startup
    lines.append("## 5. CLI Process Startup Latency & Peak RSS")
    lines.append("")
    lines.append(
        "Measured with `os.wait4()` (`ru_maxrss` in KiB) and `time.perf_counter_ns()` after 2 warmup runs on warm OS page cache."
    )
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        cli = targets[tid]["cli_startup"]
        obs = v.get("observed_version") or v.get("resolved_package_version") or v.get("pinned_version")
        lines.append(f"### {v['name']} (`{obs}`)")
        for flag_name, key in (("--version", "version"), ("--help", "help")):
            m = cli.get(key, {})
            if m.get("status") == "ok":
                lines.append(
                    f"- `{flag_name}`: {_fmt_ms(m['latency'])}, Peak RSS {_fmt_kib(m['peak_rss_kib'])}"
                )
        lines.append("")

    # 6. Session Scaling (Compacted + Uncompacted + Ablation)
    lines.append("## 6. Session Storage & Scaling ($N = 10^2 \\dots 10^6$)")
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        sess = targets[tid]["session_scaling"]
        lines.append(f"### {v['name']} — {sess['engine']}")
        if "durable_append_fsync" in sess:
            dur = "durably synced (`fdatasync`/`fsync`)" if sess["durable_append_fsync"] else "buffered OS write (no `fsync` per append)"
            lines.append(f"- Append durability semantics: {dur}.")

        if tid == "relay":
            lines.append("- **Compacted (active tail = 50)**:")
            for s, res in sess["scales"].items():
                if res.get("status") != "ok":
                    lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                    continue
                lines.append(
                    f"  - **N = {int(s):,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                    f"Cold Open (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                    f"Cold Open (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                    f"Project {_fmt_ms(res['project'])}; "
                    f"Durable Append {_fmt_ms(res['append_durable'])}; "
                    f"HeapAlloc `{res['go_heap_alloc_kib'] / 1024:.2f} MiB`."
                )
            lines.append("- **Uncompacted Worst-Case (full history replay, no compaction record)**:")
            for s, res in sess.get("uncompacted_scales", {}).items():
                if res.get("status") != "ok":
                    lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                    continue
                lines.append(
                    f"  - **N = {int(s):,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                    f"Cold Open (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                    f"Cold Open (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                    f"Project {_fmt_ms(res['project'])}; "
                    f"HeapAlloc `{res['go_heap_alloc_kib'] / 1024:.2f} MiB`."
                )
        elif tid == "pi":
            lines.append("- **Compacted (active tail = 50)**:")
            for s, res in sess["scales"].items():
                if res.get("status") != "ok":
                    lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                    continue
                lines.append(
                    f"  - **N = {int(s):,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                    f"Cold Open (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                    f"Cold Open (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                    f"Project {_fmt_ms(res['project'])}; "
                    f"Append (no fsync) {_fmt_ms(res['append'])}; "
                    f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                )
            if sess.get("uncompacted_scales"):
                lines.append("- **Uncompacted Worst-Case (no compaction record)**:")
                for s, res in sess["uncompacted_scales"].items():
                    if res.get("status") != "ok":
                        lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                        continue
                    lines.append(
                        f"  - **N = {int(s):,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                        f"Cold Open (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                        f"Cold Open (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                        f"Project {_fmt_ms(res['project'])}; "
                        f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                    )
        elif tid == "dsh":
            lines.append("- **Shipped Default (`compression: zstd`)**:")
            for s, res in sess["scales"].items():
                if res.get("status") != "ok":
                    lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                    continue
                lines.append(
                    f"  - **N = {int(s):,}** (zstd log {_fmt_mib(res['fixture_bytes'])}, exact loaded `{res['loaded_events']:,}` events): "
                    f"Cold Open+Read (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                    f"Cold Open+Read (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                    f"Durable Append {_fmt_ms(res['append_durable'])}; "
                    f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                )
            if sess.get("uncompressed_ablation_scales"):
                lines.append("- **Uncompressed Ablation (`compression: none`)**:")
                for s, res in sess["uncompressed_ablation_scales"].items():
                    if res.get("status") != "ok":
                        lines.append(f"  - **N = {int(s):,}**: `{res.get('status')}` ({_fmt_err(res)})")
                        continue
                    lines.append(
                        f"  - **N = {int(s):,}** (raw JSONL {_fmt_mib(res['fixture_bytes'])}, exact loaded `{res['loaded_events']:,}` events): "
                        f"Cold Open+Read (warm cache) {_fmt_ms(res['cold_open_warm_cache'])}; "
                        f"Cold Open+Read (`fadvise` evicted) {_fmt_ms(res['cold_open_fadvise_evicted'])}; "
                        f"Durable Append {_fmt_ms(res['append_durable'])}; "
                        f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                    )
        elif tid == "fx":
            for s, res in sess["scales"].items():
                cli_res = res["cli_sessions_list"]
                lines.append(
                    f"- **N = {int(s):,}** (sparse `events.jsonl` {_fmt_mib(res['sparse_log_bytes'])}): "
                    f"`fx sessions` (projected schema-v3) {_fmt_ms(cli_res['latency'])}, "
                    f"Peak RSS {_fmt_kib(cli_res['peak_rss_kib'])}."
                )
            lines.append(
                "- Note: `fx` ships as a standalone CLI binary without a public embeddable library API for raw in-process Open/Project/Append/Fork microbenchmarks."
            )
        lines.append("")

    # 7. Branch / Fork Scaling
    lines.append("## 7. Branch & Fork Scaling ($N = 10^2 \\dots 10^6$)")
    lines.append("")
    if "relay" in targets:
        lines.append("### Relay — Zero-Copy In-Session Branch (`Checkout` + `Append`)")
        for s, res in targets["relay"]["session_scaling"]["scales"].items():
            if res.get("status") == "ok" and "branch_zero_copy" in res:
                b = res["branch_zero_copy"]
                lines.append(f"- **N = {int(s):,}**: `{b['elapsed_ms']:.3f} ms`, disk delta `{b['delta_bytes']:,} B`.")
        lines.append("")
    if "pi" in targets:
        lines.append("### Pi Coding Agent — In-File `branch()` vs Standalone `createBranchedSession()`")
        for s, res in targets["pi"]["session_scaling"]["scales"].items():
            if res.get("status") == "ok" and "branch_in_file" in res:
                b1 = res["branch_in_file"]
                b2 = res["fork_standalone_file"]
                lines.append(
                    f"- **N = {int(s):,}**: in-file `branch()+append` `{b1['elapsed_ms']:.3f} ms` (disk delta `{b1['delta_bytes']:,} B`); "
                    f"standalone `createBranchedSession` `{b2['elapsed_ms']:.3f} ms` (disk delta {_fmt_mib(b2['delta_bytes'])})."
                )
        lines.append("")

    # 8. Large Payload Append (128 KiB) & Torn-Tail Crash Recovery
    lines.append("## 8. Large Payload Append (128 KiB) & Torn-Tail Crash Recovery (N = 10,000)")
    lines.append("")
    for tid in ("relay", "pi", "dsh"):
        if tid not in targets:
            continue
        v = targets[tid]["version"]
        sess = targets[tid]["session_scaling"]
        sample = sess["scales"].get("10000") or next(iter(sess["scales"].values()), {})
        if sample.get("large_append_128k"):
            la = sample["large_append_128k"]
            extra_log = f", log delta `{la['delta_log_bytes']:,} B`" if "delta_log_bytes" in la else ""
            lines.append(
                f"- **{v['name']} 128 KiB append**: `{la['elapsed_ms']:.3f} ms`{extra_log}, total disk delta `{la['delta_total_bytes']:,} B`."
            )
        # Torn-tail recovery (for dsh, captured on uncompressed ablation run)
        tt = sample.get("torn_tail_recovery")
        if not tt and tid == "dsh":
            ab = sess.get("uncompressed_ablation_scales", {}).get("10000", {})
            tt = ab.get("torn_tail_recovery")
        if tt:
            lines.append(
                f"- **{v['name']} torn-tail crash recovery**: status `{tt['status']}`, "
                f"recovery `{tt.get('recovery_ms', 'n/a')} ms`, "
                f"entries after reopen `{tt.get('entries_after', tt.get('entries_after_reopen', 'n/a'))}` / expected `{tt.get('expected_count', 'n/a')}`."
            )
    lines.append("")

    # 9. Threats to Validity
    lines.append("## 9. Methodological Notes & Threats to Validity")
    lines.append("")
    lines.append(
        "- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) "
        "on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`."
    )
    lines.append(
        "- **OS page-cache eviction**: Evicted cold opens call `posix_fadvise(POSIX_FADV_DONTNEED)` on the session log files "
        "outside the timed window before every iteration; warm-cache numbers are reported side by side for transparency."
    )
    lines.append(
        "- **Compacted vs. uncompacted control**: Reporting both compacted (active tail = 50) and uncompacted full-history runs "
        "eliminates cherry-picking and exposes each engine's true $O(\\text{tail})$ fast path alongside its $O(N)$ worst-case slope."
    )
    lines.append(
        "- **dsh event envelope**: To satisfy `dsh` v4's strict turn/step lifecycle validator without inflating event counts beyond $N$ "
        "with extra `turn/start`/`step/start` wrapper rows, `dsh` fixtures emit $N$ identified `user/message` events carrying the exact canonical text payloads."
    )
    lines.append("")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description="Run Relay 4-way empirical benchmark suite (v2).")
    parser.add_argument("--targets", default="relay,fx,pi,dsh", help="Comma-separated targets")
    parser.add_argument("--scales", default="", help="Comma-separated event counts (defaults to targets.json)")
    parser.add_argument("--runs", type=int, default=15, help="CLI startup repetitions per command")
    parser.add_argument(
        "--env-dir",
        default=str((REPO_ROOT.parent / ".bench-env").resolve()),
        help="Directory holding downloaded benchmark target environments",
    )
    parser.add_argument(
        "--out",
        default=str(BENCH_DIR / "evidence" / "latest.json"),
        help="Path for machine-readable JSON evidence",
    )
    args = parser.parse_args()

    manifest = json.loads((BENCH_DIR / "targets.json").read_text(encoding="utf-8"))
    scales = (
        [int(x.strip()) for x in args.scales.split(",") if x.strip()]
        if args.scales
        else list(manifest["corpus"]["default_scales"])
    )
    seed = int(manifest["corpus"]["seed"])
    tail = int(manifest["corpus"]["compaction_tail_events"])
    target_ids = [t.strip() for t in args.targets.split(",") if t.strip()]
    env_dir = Path(args.env_dir).resolve()
    work_dir = env_dir / ".tmp" / "bench-run-v2"
    if work_dir.exists():
        shutil.rmtree(work_dir)
    work_dir.mkdir(parents=True, exist_ok=True)

    evidence: Dict[str, Any] = {
        "schema_version": 2,
        "host": collect_host_metadata(node_bin=env_dir / "node" / "bin" / "node"),
        "corpus": corpus_manifest(scales=scales, seed=seed, tail=tail),
        "targets": {},
    }

    for tid in target_ids:
        if tid not in ADAPTER_REGISTRY:
            raise SystemExit(f"Unknown target: {tid}")
        print(f"[bench] running target={tid} scales={scales} cli_runs={args.runs}", flush=True)
        adapter = ADAPTER_REGISTRY[tid](tid, manifest["targets"][tid], REPO_ROOT, env_dir)
        version_info = adapter.inspect_version()
        footprint = adapter.measure_footprint()
        cli_startup = adapter.measure_cli_startup(runs=args.runs)
        session_scaling = adapter.measure_session_scaling(scales=scales, work_dir=work_dir, seed=seed, tail=tail)
        evidence["targets"][tid] = {
            "version": version_info,
            "footprint": footprint,
            "cli_startup": cli_startup,
            "session_scaling": session_scaling,
        }

    out_path = Path(args.out).resolve()
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(evidence, indent=2) + "\n", encoding="utf-8")

    report_path = out_path.parent / "REPORT.md"
    report_path.write_text(render_report(evidence) + "\n", encoding="utf-8")
    shutil.rmtree(work_dir, ignore_errors=True)
    print(f"[bench] wrote evidence: {out_path}")
    print(f"[bench] wrote report:   {report_path}")


if __name__ == "__main__":
    main()
