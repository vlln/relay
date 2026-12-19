"""Shared measurement primitives and adapter contract."""

from __future__ import annotations

import math
import os
import platform
import shutil
import statistics
import subprocess
import time
from abc import ABC, abstractmethod
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Dict, List, Optional, Sequence


def percentile(values: Sequence[float], pct: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    if len(xs) == 1:
        return float(xs[0])
    k = (len(xs) - 1) * (pct / 100.0)
    f = math.floor(k)
    c = math.ceil(k)
    if f == c:
        return float(xs[int(k)])
    return float(xs[f] + (xs[c] - xs[f]) * (k - f))


def summarize_samples(values: Sequence[float], unit: str) -> Dict[str, Any]:
    xs = [float(v) for v in values]
    return {
        "n": len(xs),
        "unit": unit,
        "min": round(min(xs), 4),
        "p50": round(percentile(xs, 50), 4),
        "p95": round(percentile(xs, 95), 4),
        "p99": round(percentile(xs, 99), 4),
        "max": round(max(xs), 4),
        "mean": round(statistics.mean(xs), 4),
    }


def _read_first_line(path: str) -> str:
    try:
        return Path(path).read_text(encoding="utf-8").splitlines()[0].strip()
    except Exception:
        return ""


def _cmd_out(cmd: Sequence[str], env: Optional[Dict[str, str]] = None) -> str:
    try:
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=10, env=env)
        out = (res.stdout or res.stderr or "").strip()
        return out.splitlines()[0] if out else ""
    except Exception:
        return ""


def collect_host_metadata(node_bin: Optional[Path] = None, go_bin: Optional[str] = None) -> Dict[str, Any]:
    cpu_model = ""
    try:
        for line in Path("/proc/cpuinfo").read_text(encoding="utf-8").splitlines():
            if line.startswith("model name"):
                cpu_model = line.split(":", 1)[1].strip()
                break
    except Exception:
        cpu_model = platform.processor()

    mem_total_kib = 0
    try:
        for line in Path("/proc/meminfo").read_text(encoding="utf-8").splitlines():
            if line.startswith("MemTotal:"):
                mem_total_kib = int(line.split()[1])
                break
    except Exception:
        pass

    fs_type = _cmd_out(["df", "-T", str(Path.cwd())])
    try:
        df_lines = subprocess.run(["df", "-T", str(Path.cwd())], capture_output=True, text=True, timeout=5).stdout.splitlines()
        if len(df_lines) >= 2:
            fs_type = df_lines[1].split()[1]
    except Exception:
        pass

    go_cmd = go_bin or shutil.which("go") or "/home/spark/.local/go/bin/go"
    node_cmd = str(node_bin) if node_bin and node_bin.exists() else (shutil.which("node") or "node")

    return {
        "captured_at_utc": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "os": platform.system(),
        "os_release": platform.release(),
        "arch": platform.machine(),
        "cpu_model": cpu_model,
        "cpu_logical_cores": os.cpu_count(),
        "memory_total_gib": round(mem_total_kib / (1024 * 1024), 2) if mem_total_kib else None,
        "workdir_filesystem": fs_type,
        "toolchains": {
            "go": _cmd_out([go_cmd, "version"]),
            "node": _cmd_out([node_cmd, "--version"]),
            "python": platform.python_version(),
            "git": _cmd_out(["git", "--version"]),
        },
    }


def measure_dir_footprint(path: Path) -> Dict[str, int]:
    """Return exact apparent bytes, allocated disk bytes, and regular file count."""
    if not path.exists():
        return {"apparent_bytes": 0, "disk_bytes": 0, "file_count": 0}
    if path.is_file():
        st = path.stat()
        return {
            "apparent_bytes": st.st_size,
            "disk_bytes": st.st_blocks * 512,
            "file_count": 1,
        }
    apparent = 0
    disk = 0
    files = 0
    for root, _, filenames in os.walk(path):
        for fn in filenames:
            fp = os.path.join(root, fn)
            try:
                st = os.lstat(fp)
            except OSError:
                continue
            if not os.path.islink(fp):
                apparent += st.st_size
                disk += st.st_blocks * 512
                files += 1
    return {
        "apparent_bytes": apparent,
        "disk_bytes": disk,
        "file_count": files,
    }


def run_process_with_rusage(
    cmd: Sequence[str],
    cwd: Optional[Path] = None,
    env: Optional[Dict[str, str]] = None,
    timeout_s: float = 30.0,
) -> Dict[str, Any]:
    """Run one subprocess and measure wall-clock ms + child Peak RSS (KiB) via os.wait4."""
    t0 = time.perf_counter_ns()
    proc = subprocess.Popen(
        list(cmd),
        cwd=str(cwd) if cwd else None,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        # Poll with timeout, then reap via os.wait4 to capture exact child ru_maxrss.
        deadline = time.monotonic() + timeout_s
        while proc.poll() is None:
            if time.monotonic() > deadline:
                proc.kill()
                proc.wait()
                return {
                    "ok": False,
                    "timeout": True,
                    "elapsed_ms": round((time.perf_counter_ns() - t0) / 1e6, 4),
                    "peak_rss_kib": None,
                    "exit_code": -9,
                }
            # Avoid busy spin while keeping sub-ms polling precision for fast binaries.
            time.sleep(0.0005)
        elapsed_ms = (time.perf_counter_ns() - t0) / 1e6
        # Wait via wait4 is only possible before proc.poll() reaps the child;
        # so instead we use a dedicated wait4 path below!
    except Exception:
        proc.kill()
        proc.wait()
        raise
    stdout_b = proc.stdout.read() if proc.stdout else b""
    stderr_b = proc.stderr.read() if proc.stderr else b""
    return {
        "ok": proc.returncode == 0,
        "timeout": False,
        "elapsed_ms": round(elapsed_ms, 4),
        "peak_rss_kib": None,
        "exit_code": proc.returncode,
        "stdout": stdout_b.decode("utf-8", errors="replace"),
        "stderr": stderr_b.decode("utf-8", errors="replace"),
    }


def measure_process_wait4(
    cmd: Sequence[str],
    cwd: Optional[Path] = None,
    env: Optional[Dict[str, str]] = None,
) -> Dict[str, Any]:
    """Run one subprocess and collect exact wall-clock ms + child ru_maxrss via os.wait4."""
    t0 = time.perf_counter_ns()
    proc = subprocess.Popen(
        list(cmd),
        cwd=str(cwd) if cwd else None,
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    _, status, rusage = os.wait4(proc.pid, 0)
    elapsed_ms = (time.perf_counter_ns() - t0) / 1e6
    exit_code = os.waitstatus_to_exitcode(status)
    # Mark returncode so Popen.__del__ does not warn or re-wait.
    proc.returncode = exit_code
    return {
        "ok": exit_code == 0,
        "exit_code": exit_code,
        "elapsed_ms": elapsed_ms,
        "peak_rss_kib": int(rusage.ru_maxrss),  # Linux reports KiB
        "user_ms": round(rusage.ru_utime * 1000.0, 4),
        "sys_ms": round(rusage.ru_stime * 1000.0, 4),
    }


def benchmark_cli_command(
    cmd: Sequence[str],
    runs: int = 15,
    warmup: int = 2,
    cwd: Optional[Path] = None,
    env: Optional[Dict[str, str]] = None,
) -> Dict[str, Any]:
    for _ in range(warmup):
        res = measure_process_wait4(cmd, cwd=cwd, env=env)
        if not res["ok"]:
            return {
                "status": "error",
                "command": list(cmd),
                "exit_code": res["exit_code"],
            }
    latencies: List[float] = []
    rss_values: List[int] = []
    for _ in range(runs):
        res = measure_process_wait4(cmd, cwd=cwd, env=env)
        if not res["ok"]:
            return {
                "status": "error",
                "command": list(cmd),
                "exit_code": res["exit_code"],
            }
        latencies.append(res["elapsed_ms"])
        rss_values.append(res["peak_rss_kib"])
    return {
        "status": "ok",
        "command": list(cmd),
        "warmup_runs": warmup,
        "latency": summarize_samples(latencies, "ms"),
        "peak_rss_kib": summarize_samples(rss_values, "KiB"),
    }


class BenchmarkAdapter(ABC):
    def __init__(self, target_id: str, config: Dict[str, Any], repo_root: Path, env_dir: Path):
        self.target_id = target_id
        self.config = config
        self.repo_root = repo_root
        self.env_dir = env_dir

    @abstractmethod
    def inspect_version(self) -> Dict[str, Any]:
        ...

    @abstractmethod
    def measure_footprint(self) -> Dict[str, Any]:
        ...

    @abstractmethod
    def measure_cli_startup(self, runs: int) -> Dict[str, Any]:
        ...

    @abstractmethod
    def measure_session_scaling(self, scales: List[int], work_dir: Path, seed: int, tail: int) -> Dict[str, Any]:
        ...
