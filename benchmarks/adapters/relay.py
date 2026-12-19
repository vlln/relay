"""Relay benchmark adapter."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
from pathlib import Path
from typing import Any, Dict, List

from .base import BenchmarkAdapter, benchmark_cli_command, measure_dir_footprint


class RelayAdapter(BenchmarkAdapter):
    def _go_bin(self) -> str:
        return shutil.which("go") or "/home/spark/.local/go/bin/go"

    def _binary_path(self) -> Path:
        return (self.repo_root / "benchmarks" / self.config["binary_relpath"]).resolve()

    def _ensure_built(self) -> Path:
        bin_path = self._binary_path()
        if not bin_path.exists():
            env = os.environ.copy()
            env["PATH"] = f"/home/spark/.local/go/bin:{env.get('PATH', '')}"
            subprocess.run(["make", "build"], cwd=str(self.repo_root), env=env, check=True)
        return bin_path

    def inspect_version(self) -> Dict[str, Any]:
        bin_path = self._ensure_built()
        git_sha = subprocess.run(
            ["git", "rev-parse", "HEAD"],
            cwd=str(self.repo_root),
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip()
        git_dirty = bool(
            subprocess.run(
                ["git", "status", "--porcelain"],
                cwd=str(self.repo_root),
                capture_output=True,
                text=True,
            ).stdout.strip()
        )
        ver_out = subprocess.run(
            [str(bin_path), *self.config["cli_version_args"]],
            capture_output=True,
            text=True,
        ).stdout.strip()
        return {
            "id": self.target_id,
            "name": self.config["name"],
            "language": self.config["language"],
            "pinned_version": self.config["pinned_version"],
            "observed_version": ver_out,
            "git_sha": git_sha,
            "git_dirty": git_dirty,
            "runtime": self.config["runtime"],
            "session_engine": self.config["session_engine"],
        }

    def measure_footprint(self) -> Dict[str, Any]:
        bin_path = self._ensure_built()
        fp = measure_dir_footprint(bin_path)
        l0_files = list((self.repo_root / "internal").rglob("*.go")) + list((self.repo_root / "pkg").rglob("*.go"))
        l0_sloc = 0
        for f in l0_files:
            for line in f.read_text(encoding="utf-8").splitlines():
                s = line.strip()
                if s and not s.startswith("//"):
                    l0_sloc += 1
        return {
            "delivery_model": "single_static_binary",
            "binary_bytes": fp["apparent_bytes"],
            "installed_closure_bytes": fp["apparent_bytes"],
            "installed_file_count": 1,
            "runtime_binary_bytes": 0,
            "total_with_runtime_bytes": fp["apparent_bytes"],
            "direct_dependencies": 0,
            "transitive_packages": 0,
            "layer0_core_sloc": l0_sloc,
        }

    def measure_cli_startup(self, runs: int) -> Dict[str, Any]:
        bin_path = self._ensure_built()
        return {
            "version": benchmark_cli_command([str(bin_path), *self.config["cli_version_args"]], runs=runs),
            "help": benchmark_cli_command([str(bin_path), *self.config["cli_help_args"]], runs=runs),
        }

    def measure_session_scaling(self, scales: List[int], work_dir: Path, seed: int, tail: int) -> Dict[str, Any]:
        helper = self.repo_root / "benchmarks" / "adapters" / "helpers" / "relay_bench.go"
        # Pre-compile helper binary once so Go build time is excluded from measurements.
        helper_bin = work_dir / "relay_bench_helper"
        env = os.environ.copy()
        env["PATH"] = f"/home/spark/.local/go/bin:{env.get('PATH', '')}"
        subprocess.run(
            [self._go_bin(), "build", "-o", str(helper_bin), str(helper)],
            cwd=str(self.repo_root),
            env=env,
            check=True,
        )
        results: Dict[str, Any] = {}
        for n in scales:
            scale_dir = work_dir / f"relay_n{n}"
            if scale_dir.exists():
                shutil.rmtree(scale_dir)
            scale_dir.mkdir(parents=True, exist_ok=True)
            open_runs = 5 if n >= 100000 else 10
            try:
                proc = subprocess.run(
                    [
                        str(helper_bin),
                        "--n", str(n),
                        "--seed", str(seed),
                        "--tail", str(tail),
                        "--dir", str(scale_dir),
                        "--open-runs", str(open_runs),
                        "--proj-runs", "20",
                        "--append-runs", "20",
                    ],
                    capture_output=True,
                    text=True,
                    timeout=90,
                )
                if proc.returncode == 0:
                    results[str(n)] = json.loads(proc.stdout)
                else:
                    results[str(n)] = {
                        "status": "error",
                        "exit_code": proc.returncode,
                        "stderr": proc.stderr.strip()[-500:],
                    }
            except subprocess.TimeoutExpired:
                results[str(n)] = {"status": "timeout", "timeout_s": 90}
            finally:
                shutil.rmtree(scale_dir, ignore_errors=True)
        return {
            "engine": self.config["session_engine"],
            "compaction_supported": True,
            "durable_append_fsync": True,
            "scales": results,
        }
