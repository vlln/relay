#!/usr/bin/env python3
"""Orchestrator for the Relay 4-way empirical benchmark suite.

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
    return f"p50 {stats['p50']:.3f} ms (min {stats['min']:.3f}, p95 {stats['p95']:.3f}, max {stats['max']:.3f}, n={stats['n']})"


def _fmt_kib(stats: Dict[str, Any] | None) -> str:
    if not stats:
        return "n/a"
    return f"p50 {stats['p50'] / 1024:.2f} MiB (max {stats['max'] / 1024:.2f} MiB)"


def render_report(evidence: Dict[str, Any]) -> str:
    host = evidence["host"]
    corpus = evidence["corpus"]
    targets = evidence["targets"]
    order = [t for t in ("relay", "fx", "pi", "dsh") if t in targets]

    lines: List[str] = []
    lines.append("# Empirical Cross-Harness Benchmark Report")
    lines.append("")
    lines.append(
        "> Auto-generated from `benchmarks/evidence/latest.json` by `benchmarks/run.py`. "
        "Every number below is measured directly on the same host with zero manual transcription."
    )
    lines.append("")

    # 1. Environment & Methodology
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
        lines.append(
            f"- **{v['name']} (`{tid}`)**: {v['language']}, observed `{v['observed_version']}`, "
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
        f"For $N \\ge 100$, engines that support compaction place a compaction boundary keeping the final "
        f"`{corpus['compaction_tail_events']}` active events."
    )
    lines.append("")
    for scale_str, meta in corpus["scales"].items():
        lines.append(
            f"- **N = {int(scale_str):,}**: avg logical event `{meta['avg_logical_event_bytes']} B`, "
            f"compaction at index `{meta['compaction_at_index']}`, active tail `{meta['active_tail_events']}`, "
            f"boundary SHA-256 `{meta['boundary_sha256'][:16]}...`"
        )
    lines.append("")

    # 4. Delivery Footprint & Supply-Chain Closure
    lines.append("## 4. Delivery Footprint & Runtime Closure")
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

    # 5. CLI Cold-Start Latency & Peak RSS
    lines.append("## 5. CLI Process Startup Latency & Peak RSS")
    lines.append("")
    lines.append(
        "Measured with `os.wait4()` (`ru_maxrss` in KiB) and `time.perf_counter_ns()` after 2 warmup runs "
        "on warm OS page cache."
    )
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        cli = targets[tid]["cli_startup"]
        ver_m = cli.get("version", {})
        hlp_m = cli.get("help", {})
        obs = v.get("observed_version") or v.get("resolved_package_version") or v.get("pinned_version")
        lines.append(f"### {v['name']} (`{obs}`)")
        if ver_m.get("status") == "ok":
            lines.append(
                f"- `--version`: {_fmt_ms(ver_m['latency'])}, Peak RSS {_fmt_kib(ver_m['peak_rss_kib'])}"
            )
        if hlp_m.get("status") == "ok":
            lines.append(
                f"- `--help`: {_fmt_ms(hlp_m['latency'])}, Peak RSS {_fmt_kib(hlp_m['peak_rss_kib'])}"
            )
        lines.append("")

    # 6. Session Engine Scaling
    lines.append("## 6. Session Storage & Scaling ($N = 10^2 \\dots 10^6$)")
    lines.append("")
    for tid in order:
        v = targets[tid]["version"]
        sess = targets[tid]["session_scaling"]
        lines.append(f"### {v['name']} — {sess['engine']}")
        if "durable_append_fsync" in sess:
            dur = "durably synced (`fdatasync`/`fsync`)" if sess["durable_append_fsync"] else "buffered OS write (no `fsync` per append)"
            lines.append(f"- Append durability semantics: {dur}.")
        for scale_str, res in sess["scales"].items():
            n_val = int(scale_str)
            st = res.get("status")
            if st != "ok":
                if res.get("timeout_s"):
                    reason = f"exceeded {res['timeout_s']}s timeout"
                else:
                    err_txt = (res.get("stderr_head") or res.get("stderr") or st).splitlines()
                    first_line = next((ln.strip() for ln in err_txt if ln.strip()), st)
                    reason = f"exit_code={res.get('exit_code')}: {first_line}"
                lines.append(f"- **N = {n_val:,}**: `{st}` ({reason})")
                continue
            if tid == "relay":
                lines.append(
                    f"- **N = {n_val:,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                    f"Cold Open {_fmt_ms(res['cold_open'])}; "
                    f"Compacted Project {_fmt_ms(res['project'])}; "
                    f"Durable Append {_fmt_ms(res['append_durable'])}; "
                    f"Go HeapAlloc `{res['go_heap_alloc_kib'] / 1024:.2f} MiB`."
                )
            elif tid == "pi":
                lines.append(
                    f"- **N = {n_val:,}** (log {_fmt_mib(res['fixture_bytes'])}, projected `{res['projected_messages']}` msgs): "
                    f"Cold Open {_fmt_ms(res['cold_open'])}; "
                    f"Project (`buildSessionContext`) {_fmt_ms(res['project'])}; "
                    f"Append (no fsync) {_fmt_ms(res['append'])}; "
                    f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                )
            elif tid == "dsh":
                lines.append(
                    f"- **N = {n_val:,}** ({res['compression']} log {_fmt_mib(res['fixture_bytes'])}, loaded `{res['loaded_events']:,}` events): "
                    f"Cold Open+Read {_fmt_ms(res['cold_open_read'])}; "
                    f"Durable Append {_fmt_ms(res['append_durable'])}; "
                    f"Node RSS `{res['node_rss_kib'] / 1024:.2f} MiB`."
                )
            elif tid == "fx":
                cli_res = res["cli_sessions_list"]
                lines.append(
                    f"- **N = {n_val:,}** (sparse `events.jsonl` {_fmt_mib(res['sparse_log_bytes'])}): "
                    f"`fx sessions` (projected schema-v3) {_fmt_ms(cli_res['latency'])}, "
                    f"Peak RSS {_fmt_kib(cli_res['peak_rss_kib'])}."
                )
        if tid == "fx":
            lines.append(
                "- Note: `fx` ships as a standalone native CLI binary without a public embeddable library API "
                "for in-process `Open`/`Project`/`Append` microbenchmarks; accordingly, only its real CLI "
                "`fx sessions` projected-open path is reported above."
            )
        lines.append("")

    # 7. Threats to Validity
    lines.append("## 7. Methodological Notes & Threats to Validity")
    lines.append("")
    lines.append(
        "- **Append durability asymmetry**: `relay` and `dsh` issue durable storage flushes (`fdatasync`/atomic frame flush) "
        "on each append, whereas `pi`'s `SessionManager.appendMessage()` writes via `fs.appendFileSync` without `fsync`. "
        "Append latencies reflect this real architectural difference and must be interpreted alongside crash-recovery guarantees."
    )
    lines.append(
        "- **Compaction semantics**: `relay` and `pi` place a compaction boundary keeping the final 50 active events; "
        "`relay` reads only the compacted tail on cold open ($O(\\text{tail})$), whereas `pi` parses the full JSONL file "
        "into its in-memory entry map on `SessionManager.open()` ($O(N)$) before slicing the compacted tail in `buildSessionContext()`. "
        "`dsh`'s `JsonlSessionPersistence` stores full validated generations in checksummed Zstandard frames and replays/validates "
        "the generation on cold open ($O(N)$) while achieving high on-disk compression."
    )
    lines.append(
        "- **fx projected listing**: `fx sessions` reads `session.json` + `display.json` rather than scanning `events.jsonl`, "
        "so its latency remains flat across sparse log sizes; full-log cold replay inside `fx` requires an interactive/model-backed "
        "resume path and is intentionally not extrapolated."
    )
    lines.append("")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description="Run Relay 4-way empirical benchmark suite.")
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
    work_dir = env_dir / ".tmp" / "bench-run"
    if work_dir.exists():
        shutil.rmtree(work_dir)
    work_dir.mkdir(parents=True, exist_ok=True)

    evidence: Dict[str, Any] = {
        "schema_version": manifest["schema_version"],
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
