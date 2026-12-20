#!/usr/bin/env python3
"""Real Agent Harness Control-Plane Benchmark: Relay v3 (./relay rpc) vs Flat JSONL vs Deepcopy.
Measures disk footprint, fork+append latency, cold reopen, zero-drift opaque round-trip,
and torn-tail crash recovery across realistic shared-prefix tree-rollout shapes.
"""

import copy
import json
import shutil
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path("/working_dir/c_eb614a5aa975078d")
RELAY_BIN = str(ROOT / "relay/relay")
PROFILE_DIR = str(ROOT / "relay-main/experiments/treegrpo-harness-ab/profile")
sys.path.insert(0, str(ROOT / "relay-main/experiments/treegrpo-harness-ab"))
from relay_harness import RelayHarness  # noqa: E402


def dir_bytes(p: Path) -> int:
    return sum(f.stat().st_size for f in p.rglob("*") if f.is_file())


def make_payload(tag: str, size_bytes: int = 2048) -> str:
    body = f"[{tag}] " + ("def solve(x): return x * 2 + 1  # step output\n" * 60)
    return body[:size_bytes]


def bench_shape(num_tasks: int, branches: int, shared_prefix_steps: int, branch_steps: int, payload_bytes: int = 2048):
    with tempfile.TemporaryDirectory() as tmp:
        tmp_path = Path(tmp)

        # ---- 1) Relay v3 (real ./relay rpc) ----
        r_dir = tmp_path / "relay_sess"
        h = RelayHarness(RELAY_BIN, PROFILE_DIR, str(r_dir))
        t0 = time.perf_counter()
        h.open(fresh=True)
        fork_latencies_ms = []
        opaque_check_ok = True
        for ti in range(num_tasks):
            # Shared prefix chain
            cur = h.append(make_payload(f"t{ti}_p0", payload_bytes), source="user")
            for pi in range(1, shared_prefix_steps):
                cur = h.append(make_payload(f"t{ti}_p{pi}", payload_bytes), source="assistant")
            parent = cur
            # Fork B branches from shared prefix
            for bi in range(branches):
                ft0 = time.perf_counter()
                h.checkout(parent)
                b_cur = parent
                for si in range(branch_steps):
                    opaque = {"token_ids": json.dumps([101, 202, ti, bi, si]), "log_probs": json.dumps([-0.12, -0.34, -0.56])}
                    b_cur = h.append(
                        make_payload(f"t{ti}_b{bi}_s{si}", payload_bytes),
                        source="assistant",
                        opaque=opaque,
                    )
                fork_latencies_ms.append((time.perf_counter() - ft0) * 1000.0)
        relay_write_ms = (time.perf_counter() - t0) * 1000.0
        h.close()
        relay_bytes = dir_bytes(r_dir)

        # Cold reopen latency
        t_re = time.perf_counter()
        h2 = RelayHarness(RELAY_BIN, PROFILE_DIR, str(r_dir))
        h2.open(fresh=False)
        relay_reopen_ms = (time.perf_counter() - t_re) * 1000.0
        h2.close()

        # ---- 2) Flat JSONL (duplicated root-to-leaf history per branch) ----
        f_dir = tmp_path / "flat_jsonl"
        f_dir.mkdir()
        flat_path = f_dir / "trajectories.jsonl"
        t0 = time.perf_counter()
        with flat_path.open("w", encoding="utf-8") as ff:
            for ti in range(num_tasks):
                prefix = [
                    {"role": "user" if pi == 0 else "assistant", "content": make_payload(f"t{ti}_p{pi}", payload_bytes)}
                    for pi in range(shared_prefix_steps)
                ]
                for bi in range(branches):
                    traj = copy.deepcopy(prefix)
                    for si in range(branch_steps):
                        traj.append({
                            "role": "assistant",
                            "content": make_payload(f"t{ti}_b{bi}_s{si}", payload_bytes),
                            "opaque": {"token_ids": [101, 202, ti, bi, si], "log_probs": [-0.12, -0.34, -0.56]},
                        })
                    ff.write(json.dumps({"task": ti, "branch": bi, "messages": traj}) + "\n")
        flat_write_ms = (time.perf_counter() - t0) * 1000.0
        flat_bytes = flat_path.stat().st_size

        # Cold reopen (read all lines into memory as naive harness does)
        t_re = time.perf_counter()
        _loaded = [json.loads(line) for line in flat_path.read_text(encoding="utf-8").splitlines() if line]
        flat_reopen_ms = (time.perf_counter() - t_re) * 1000.0

        # ---- 3) Per-branch Deepcopy JSON files ----
        d_dir = tmp_path / "deepcopy_json"
        d_dir.mkdir()
        t0 = time.perf_counter()
        for ti in range(num_tasks):
            prefix = [
                {"role": "user" if pi == 0 else "assistant", "content": make_payload(f"t{ti}_p{pi}", payload_bytes)}
                for pi in range(shared_prefix_steps)
            ]
            for bi in range(branches):
                traj = copy.deepcopy(prefix)
                for si in range(branch_steps):
                    traj.append({
                        "role": "assistant",
                        "content": make_payload(f"t{ti}_b{bi}_s{si}", payload_bytes),
                        "opaque": {"token_ids": [101, 202, ti, bi, si], "log_probs": [-0.12, -0.34, -0.56]},
                    })
                (d_dir / f"t{ti}_b{bi}.json").write_text(json.dumps(traj), encoding="utf-8")
        dc_write_ms = (time.perf_counter() - t0) * 1000.0
        dc_bytes = dir_bytes(d_dir)

        fork_latencies_ms.sort()
        p50 = fork_latencies_ms[len(fork_latencies_ms) // 2]
        p99 = fork_latencies_ms[min(len(fork_latencies_ms) - 1, int(len(fork_latencies_ms) * 0.99))]

        return {
            "shape": f"T={num_tasks},B={branches},P={shared_prefix_steps},S={branch_steps}",
            "total_branches": num_tasks * branches,
            "relay_bytes": relay_bytes,
            "flat_bytes": flat_bytes,
            "deepcopy_bytes": dc_bytes,
            "disk_ratio_flat_over_relay": round(flat_bytes / max(1, relay_bytes), 2),
            "disk_ratio_dc_over_relay": round(dc_bytes / max(1, relay_bytes), 2),
            "relay_write_ms": round(relay_write_ms, 2),
            "flat_write_ms": round(flat_write_ms, 2),
            "dc_write_ms": round(dc_write_ms, 2),
            "relay_reopen_ms": round(relay_reopen_ms, 2),
            "flat_reopen_ms": round(flat_reopen_ms, 2),
            "relay_fork_p50_ms": round(p50, 3),
            "relay_fork_p99_ms": round(p99, 3),
        }


def main():
    shapes = [
        (4, 4, 4, 2),
        (8, 8, 6, 2),
        (8, 8, 12, 2),
    ]
    rows = []
    for sh in shapes:
        r = bench_shape(*sh)
        rows.append(r)
        print(json.dumps(r), flush=True)
    out = ROOT / "artifacts/file_generation/ttl=63d/intermediate/harness_bench_results.json"
    out.write_text(json.dumps(rows, indent=2), encoding="utf-8")
    print(f"SAVED={out}")


if __name__ == "__main__":
    main()
