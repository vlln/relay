#!/usr/bin/env python3
"""
Relay Stage-1 Tree-Rollout Controller for Colab (Single-GPU vLLM + Real Tool Verification).

Features:
- Real OpenAI-compatible vLLM calls (--base-url, default http://127.0.0.1:8000/v1)
- Real Python code execution verifier (subprocess with timeout) returning real tracebacks
- Durable causal-DAG session persistence with torn-tail recovery & resume across Colab disconnects
- Optional fault injection (--inject-fault-every N) to measure real saved tokens/wall-clock vs flat restart
- Exports 3 matched datasets from the exact same frozen DAG:
    1) flat_expanded.jsonl      (leaf trajectories; implicit shared-prefix duplication)
    2) treerl_sqrt_norm.jsonl   (R(s_n) / sqrt(|L(s_n)|) heuristic normalization)
    3) relay_dag_dedup.jsonl    (unique node-level records with explicit parent_id & prefix counts)
"""

import argparse
import concurrent.futures
import hashlib
import json
import math
import os
import re
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple


FALLBACK_TASKS = [
    {
        "task_id": "smoke_1",
        "prompt": "Write a Python function `second_largest(nums)` that returns the second largest distinct integer in a list, or None if fewer than 2 distinct integers exist.",
        "tests": "assert second_largest([3, 1, 4, 4, 2]) == 3\nassert second_largest([5, 5]) is None\nassert second_largest([-1, -5, -2]) == -2",
    },
    {
        "task_id": "smoke_2",
        "prompt": "Write a Python function `compress_runs(s)` that performs run-length encoding like 'aaabbc' -> 'a3b2c1', and returns '' for empty input.",
        "tests": "assert compress_runs('aaabbc') == 'a3b2c1'\nassert compress_runs('') == ''\nassert compress_runs('a') == 'a1'",
    },
]


def _expected_fn(tests: str) -> str:
    """mbpp test_list uses the reference function name; inject it into the prompt."""
    m = re.search(r"assert\s+(\w+)\s*\(", tests)
    return m.group(1) if m else ""


def extract_python_code(text: str) -> str:
    if "```python" in text:
        return text.split("```python", 1)[1].split("```", 1)[0].strip()
    if "```" in text:
        return text.split("```", 1)[1].split("```", 1)[0].strip()
    return text.strip()


def _messages_for_path(nodes: Dict[str, Dict[str, Any]], parent_id: str) -> List[Dict[str, str]]:
    """Build a root-to-parent message list from a node-id -> record mapping."""
    path: List[Dict[str, Any]] = []
    cur = parent_id
    seen = set()
    while cur and cur in nodes and cur not in seen:
        seen.add(cur)
        n = nodes[cur]
        path.append(n)
        cur = n.get("parent_id", "")
    path.reverse()
    msgs: List[Dict[str, str]] = []
    for n in path:
        msgs.append({"role": n["role"], "content": n["content"]})
        if n.get("role") == "assistant" and n.get("feedback"):
            msgs.append({
                "role": "user",
                "content": (
                    f"Tests failed with:\n{n['feedback']}\n"
                    "Fix the code and return a single ```python``` block."
                ),
            })
    return msgs


def run_python_tests(code: str, tests: str, timeout_s: float = 5.0) -> Tuple[bool, str]:
    script = f"{code}\n\n{tests}\nprint('ALL_TESTS_PASSED')\n"
    with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tf:
        tf.write(script)
        path = tf.name
    try:
        proc = subprocess.run(
            [sys.executable, path],
            capture_output=True,
            text=True,
            timeout=timeout_s,
        )
        if proc.returncode == 0 and "ALL_TESTS_PASSED" in proc.stdout:
            return True, "ALL_TESTS_PASSED"
        out = (proc.stderr or proc.stdout).strip()
        return False, out[-1200:] if out else f"exit_code={proc.returncode}"
    except subprocess.TimeoutExpired:
        return False, f"TimeoutExpired after {timeout_s}s"
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass


def chat_completion(
    base_url: str,
    model: str,
    messages: List[Dict[str, str]],
    temperature: float = 0.7,
    max_tokens: int = 512,
    api_key: str = "EMPTY",
    timeout_s: float = 120.0,
) -> Tuple[str, Dict[str, int], float]:
    url = base_url.rstrip("/") + "/chat/completions"
    payload = {
        "model": model,
        "messages": messages,
        "temperature": temperature,
        "max_tokens": max_tokens,
    }
    data = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=data,
        headers={
            "Content-Type": "application/json",
            "Authorization": f"Bearer {api_key}",
        },
        method="POST",
    )
    t0 = time.perf_counter()
    with urllib.request.urlopen(req, timeout=timeout_s) as resp:
        body = json.loads(resp.read().decode("utf-8"))
    elapsed_ms = (time.perf_counter() - t0) * 1000.0
    content = body["choices"][0]["message"]["content"]
    usage = body.get("usage", {})
    tok = {
        "prompt_tokens": int(usage.get("prompt_tokens", 0)),
        "completion_tokens": int(usage.get("completion_tokens", 0)),
    }
    return content, tok, elapsed_ms


class DurableDAGStore:
    """Append-only, crash-safe JSONL DAG store matching Relay v3 node/parent semantics."""

    def __init__(self, root: Path, profile_fp: str):
        self.root = root
        self.root.mkdir(parents=True, exist_ok=True)
        self.manifest_path = root / "manifest.json"
        self.nodes_path = root / "nodes.jsonl"
        self.profile_fp = profile_fp
        self.nodes: Dict[str, Dict[str, Any]] = {}
        self.repaired_torn_lines = 0
        self._open()

    def _open(self) -> None:
        if not self.manifest_path.exists():
            manifest = {
                "schema": "relay-tree-rollout-v1",
                "profile_fingerprint": self.profile_fp,
                "created_at": time.time(),
            }
            self.manifest_path.write_text(json.dumps(manifest, indent=2), encoding="utf-8")
        if self.nodes_path.exists():
            raw_lines = self.nodes_path.read_bytes().splitlines(keepends=True)
            valid_bytes = bytearray()
            for raw in raw_lines:
                if not raw.endswith(b"\n"):
                    self.repaired_torn_lines += 1
                    continue
                try:
                    rec = json.loads(raw.decode("utf-8"))
                except Exception:
                    self.repaired_torn_lines += 1
                    continue
                self.nodes[rec["node_id"]] = rec
                valid_bytes.extend(raw)
            if self.repaired_torn_lines > 0:
                self.nodes_path.write_bytes(bytes(valid_bytes))

    def append_node(self, rec: Dict[str, Any]) -> None:
        line = (json.dumps(rec, ensure_ascii=False) + "\n").encode("utf-8")
        with self.nodes_path.open("ab") as f:
            f.write(line)
            f.flush()
            os.fsync(f.fileno())
        self.nodes[rec["node_id"]] = rec

    def path_to_root(self, node_id: str) -> List[Dict[str, Any]]:
        out = []
        cur = node_id
        while cur and cur in self.nodes:
            n = self.nodes[cur]
            out.append(n)
            cur = n.get("parent_id", "")
        out.reverse()
        return out

    def disk_bytes(self) -> int:
        return sum(p.stat().st_size for p in self.root.rglob("*") if p.is_file())


def load_tasks(dataset: str, limit: int) -> List[Dict[str, str]]:
    if dataset == "smoke":
        return FALLBACK_TASKS[:limit]
    try:
        from datasets import load_dataset
    except ImportError:
        print("[warn] `datasets` not installed; falling back to built-in smoke tasks.", file=sys.stderr)
        return FALLBACK_TASKS[:limit]

    if dataset == "mbpp":
        ds = load_dataset("google-research-datasets/mbpp", "sanitized", split="test")
        tasks = []
        for i, row in enumerate(ds):
            if i >= limit:
                break
            tests_str = "\n".join(row["test_list"])
            tasks.append({
                "task_id": f"mbpp_{row['task_id']}",
                "prompt": row["prompt"],
                "tests": tests_str,
                "expected_fn": _expected_fn(tests_str),
            })
        return tasks
    raise ValueError(f"Unsupported dataset: {dataset}")


def export_datasets(store: DurableDAGStore, out_dir: Path) -> Dict[str, Any]:
    out_dir.mkdir(parents=True, exist_ok=True)
    children: Dict[str, List[str]] = {}
    leaves: List[str] = []
    for nid, n in store.nodes.items():
        pid = n.get("parent_id", "")
        children.setdefault(pid, []).append(nid)
    for nid in store.nodes:
        if nid not in children:
            leaves.append(nid)

    # Backpropagate TreeRL normalized reward: R(s_n) / sqrt(|L(s_n)|)
    stats: Dict[str, Dict[str, Any]] = {}

    def agg(nid: str) -> Tuple[int, float]:
        if nid in stats:
            return stats[nid]["leaf_count"], stats[nid]["raw_reward"]
        n = store.nodes[nid]
        ch = children.get(nid, [])
        if not ch:
            r = 1.0 if n.get("passed", False) else 0.0
            stats[nid] = {"leaf_count": 1, "raw_reward": r, "norm_reward": r}
            return 1, r
        lc, rs = 0, 0.0
        for cid in ch:
            clc, crs = agg(cid)
            lc += clc
            rs += crs
        norm = rs / math.sqrt(lc) if lc > 0 else 0.0
        stats[nid] = {"leaf_count": lc, "raw_reward": rs, "norm_reward": norm}
        return lc, rs

    for nid in store.nodes:
        agg(nid)

    flat_path = out_dir / "flat_expanded.jsonl"
    treerl_path = out_dir / "treerl_sqrt_norm.jsonl"
    dedup_path = out_dir / "relay_dag_dedup.jsonl"

    flat_rows = 0
    with flat_path.open("w", encoding="utf-8") as ff, treerl_path.open("w", encoding="utf-8") as ft:
        for lid in leaves:
            path = store.path_to_root(lid)
            leaf_r = stats[lid]["raw_reward"]
            ff.write(json.dumps({"leaf_id": lid, "reward": leaf_r, "steps": path}, ensure_ascii=False) + "\n")
            ft.write(json.dumps({
                "leaf_id": lid,
                "reward": leaf_r,
                "steps": [{**s, **stats[s["node_id"]]} for s in path],
            }, ensure_ascii=False) + "\n")
            flat_rows += 1

    with dedup_path.open("w", encoding="utf-8") as fd:
        for nid, n in store.nodes.items():
            fd.write(json.dumps({**n, **stats[nid]}, ensure_ascii=False) + "\n")

    return {
        "leaves": len(leaves),
        "unique_nodes": len(store.nodes),
        "flat_expanded_bytes": flat_path.stat().st_size,
        "treerl_sqrt_norm_bytes": treerl_path.stat().st_size,
        "relay_dag_dedup_bytes": dedup_path.stat().st_size,
        "dag_disk_bytes": store.disk_bytes(),
        "flat_rows": flat_rows,
        "pass_leaves": sum(1 for lid in leaves if stats[lid]["raw_reward"] > 0.5),
    }


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default="http://127.0.0.1:8000/v1")
    ap.add_argument("--model", default="Qwen/Qwen2.5-3B-Instruct")
    ap.add_argument("--api-key", default="EMPTY")
    ap.add_argument("--dataset", choices=["mbpp", "smoke"], default="mbpp")
    ap.add_argument("--num-tasks", type=int, default=50)
    ap.add_argument("--branches", type=int, default=4, help="Branches forked from failed turn-1 attempt")
    ap.add_argument("--max-turns", type=int, default=3)
    ap.add_argument("--session-dir", default="./relay_tree_session")
    ap.add_argument("--out-dir", default="./tree_rollout_out")
    ap.add_argument("--inject-fault-every", type=int, default=0, help="Simulate torn write + resume check every N nodes")
    ap.add_argument("--workers", type=int, default=8, help="Parallel LLM workers (default: 8)")
    ap.add_argument("--progress-every", type=int, default=10,
                    help="Print a progress line every N LLM calls (0 to disable)")
    args = ap.parse_args()

    fp_raw = f"model={args.model}|dataset={args.dataset}|branches={args.branches}|max_turns={args.max_turns}"
    profile_fp = hashlib.sha256(fp_raw.encode("utf-8")).hexdigest()

    store = DurableDAGStore(Path(args.session_dir), profile_fp)
    tasks = load_tasks(args.dataset, args.num_tasks)
    nodes_view: Dict[str, Dict[str, Any]] = dict(store.nodes)

    total_prompt_tok = 0
    total_comp_tok = 0
    total_llm_ms = 0.0
    saved_tokens_if_flat_restart = 0
    faults_recovered = 0
    step_counter = 0
    t_start = time.perf_counter()
    expected_calls = len(tasks) * (1 + args.branches * max(0, args.max_turns - 1))

    workers = max(1, args.workers)

    def append(rec: Dict[str, Any]) -> None:
        # All DAG writes happen on the main thread; workers only do LLM + verifier calls.
        nonlocal store, saved_tokens_if_flat_restart, faults_recovered
        if args.inject_fault_every > 0 and step_counter > 0 and step_counter % args.inject_fault_every == 0:
            with store.nodes_path.open("ab") as f:
                f.write(b'{"node_id":"torn_line"')
            reopened = DurableDAGStore(Path(args.session_dir), profile_fp)
            prefix_tok = sum(
                n.get("prompt_tokens", 0) + n.get("completion_tokens", 0)
                for n in reopened.path_to_root(rec["parent_id"])
            )
            saved_tokens_if_flat_restart += prefix_tok
            faults_recovered += 1
            store = reopened
            nodes_view.clear()
            nodes_view.update(store.nodes)
        store.append_node(rec)
        nodes_view[rec["node_id"]] = rec

    def record_stats(rec: Dict[str, Any]) -> None:
        nonlocal total_prompt_tok, total_comp_tok, total_llm_ms, step_counter
        total_prompt_tok += rec["prompt_tokens"]
        total_comp_tok += rec["completion_tokens"]
        total_llm_ms += rec["llm_ms"]
        step_counter += 1
        if args.progress_every > 0 and (
            step_counter == 1 or step_counter % args.progress_every == 0
        ):
            elapsed = time.perf_counter() - t_start
            pct = 100.0 * step_counter / expected_calls if expected_calls else 0.0
            passed = sum(
                1 for n in nodes_view.values()
                if n.get("role") == "assistant" and n.get("passed")
            )
            print(
                f"[progress] {step_counter} calls (max {expected_calls}, {pct:.1f}%) | "
                f"nodes={len(nodes_view)} passed={passed} | "
                f"elapsed={elapsed:.1f}s",
                file=sys.stderr,
                flush=True,
            )

    # --- Phase A: root + turn-1 for every task (parallel across tasks) ---
    for t in tasks:
        root_id = f"{t['task_id']}:root"
        if root_id not in nodes_view:
            append({
                "node_id": root_id,
                "parent_id": "",
                "task_id": t["task_id"],
                "role": "user",
                "turn": 0,
                "content": (
                    f"{t['prompt']}\n"
                    + (f"Implement a Python function named `{t.get('expected_fn') or _expected_fn(t.get('tests', ''))}`. " if (t.get('expected_fn') or _expected_fn(t.get('tests', ''))) else "")
                    + "Respond with a single ```python``` code block implementing the function."
                ),
                "passed": False,
                "prompt_tokens": 0,
                "completion_tokens": 0,
                "llm_ms": 0.0,
            })

    def turn1_call(t: Dict[str, str]) -> Tuple[str, Dict[str, int], float]:
        root_id = f"{t['task_id']}:root"
        msgs = [{"role": "user", "content": nodes_view[root_id]["content"]}]
        return chat_completion(
            args.base_url, args.model, msgs, temperature=0.2, api_key=args.api_key
        )

    pending_t1 = [t for t in tasks if f"{t['task_id']}:t1" not in nodes_view]
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as ex:
        future_map = {ex.submit(turn1_call, t): t for t in pending_t1}
        for fut in concurrent.futures.as_completed(future_map):
            t = future_map[fut]
            content, tok, ms = fut.result()
            code = extract_python_code(content)
            passed, feedback = run_python_tests(code, t["tests"])
            rec = {
                "node_id": f"{t['task_id']}:t1",
                "parent_id": f"{t['task_id']}:root",
                "task_id": t["task_id"],
                "role": "assistant",
                "turn": 1,
                "content": content,
                "feedback": feedback,
                "passed": passed,
                **tok,
                "llm_ms": ms,
            }
            append(rec)
            record_stats(rec)

    # --- Phase B: recovery branches (parallel across task x branch) ---
    def branch_call(
        t: Dict[str, str], b: int, snapshot: Dict[str, Dict[str, Any]]
    ) -> List[Dict[str, Any]]:
        local = dict(snapshot)
        parent_id = f"{t['task_id']}:t1"
        produced: List[Dict[str, Any]] = []
        for turn in range(2, args.max_turns + 1):
            nid = f"{t['task_id']}:b{b}:t{turn}"
            if nid in local:
                parent_id = nid
                if local[nid]["passed"]:
                    break
                continue
            msgs = _messages_for_path(local, parent_id)
            content, tok, ms = chat_completion(
                args.base_url, args.model, msgs, temperature=0.8, api_key=args.api_key
            )
            code = extract_python_code(content)
            passed, feedback = run_python_tests(code, t["tests"])
            rec = {
                "node_id": nid,
                "parent_id": parent_id,
                "task_id": t["task_id"],
                "role": "assistant",
                "turn": turn,
                "content": content,
                "feedback": feedback,
                "passed": passed,
                **tok,
                "llm_ms": ms,
            }
            produced.append(rec)
            local[nid] = rec
            parent_id = nid
            if passed:
                break
        return produced

    branch_jobs = [
        (t, b)
        for t in tasks
        if nodes_view.get(f"{t['task_id']}:t1", {}).get("passed") is False
        for b in range(args.branches)
    ]
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as ex:
        future_map = {
            ex.submit(branch_call, t, b, dict(nodes_view)): (t, b)
            for t, b in branch_jobs
        }
        for fut in concurrent.futures.as_completed(future_map):
            for rec in fut.result():
                append(rec)
                record_stats(rec)

    export_stats = export_datasets(store, Path(args.out_dir))
    summary = {
        "profile_fingerprint": profile_fp,
        "model": args.model,
        "dataset": args.dataset,
        "num_tasks": len(tasks),
        "total_prompt_tokens": total_prompt_tok,
        "total_completion_tokens": total_comp_tok,
        "total_llm_ms": round(total_llm_ms, 2),
        "faults_recovered": faults_recovered,
        "saved_tokens_vs_flat_restart": saved_tokens_if_flat_restart,
        "repaired_torn_lines_on_open": store.repaired_torn_lines,
        **export_stats,
    }
    summary_path = Path(args.out_dir) / "summary.json"
    summary_path.write_text(json.dumps(summary, indent=2), encoding="utf-8")
    print(json.dumps(summary, indent=2))


if __name__ == "__main__":
    main()
