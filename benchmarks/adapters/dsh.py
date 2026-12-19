"""DeepSeek Harness (dsh) benchmark adapter."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
from pathlib import Path
from typing import Any, Dict, List

from .base import (
    BenchmarkAdapter,
    benchmark_cli_command,
    extract_crash_summary,
    measure_dir_footprint,
)


class DshAdapter(BenchmarkAdapter):
    def _node_bin(self) -> Path:
        return (self.env_dir / "node" / "bin" / "node").resolve()

    def _bin_path(self) -> Path:
        return (self.env_dir / self.config["binary_relpath"]).resolve()

    def _env_with_node(self) -> Dict[str, str]:
        env = os.environ.copy()
        env["PATH"] = f"{self._node_bin().parent}:{env.get('PATH', '')}"
        return env

    def inspect_version(self) -> Dict[str, Any]:
        bin_path = self._bin_path()
        pkg_json = self.env_dir / "dsh" / "node_modules" / "@deepseek-ai" / "dsh" / "package.json"
        pkg = json.loads(pkg_json.read_text(encoding="utf-8"))
        ver_out = subprocess.run(
            [str(bin_path), *self.config["cli_version_args"]],
            capture_output=True,
            text=True,
            env=self._env_with_node(),
        ).stdout.strip()
        return {
            "id": self.target_id,
            "name": self.config["name"],
            "language": self.config["language"],
            "npm_package": self.config["npm_package"],
            "pinned_version": self.config["pinned_version"],
            "observed_version": ver_out,
            "resolved_package_version": pkg.get("version"),
            "repo_url": self.config["repo_url"],
            "runtime": f"node {subprocess.run([str(self._node_bin()), '--version'], capture_output=True, text=True).stdout.strip()}",
            "session_engine": self.config["session_engine"],
        }

    def measure_footprint(self) -> Dict[str, Any]:
        nm_dir = self.env_dir / "dsh" / "node_modules"
        fp = measure_dir_footprint(nm_dir)
        node_fp = measure_dir_footprint(self._node_bin())
        pkg_json = nm_dir / "@deepseek-ai" / "dsh" / "package.json"
        pkg = json.loads(pkg_json.read_text(encoding="utf-8"))
        direct_deps = len(pkg.get("dependencies", {}))
        lock_path = self.env_dir / "dsh" / "package-lock.json"
        transitive = 0
        if lock_path.exists():
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            transitive = max(0, len(lock.get("packages", {})) - 1)
        return {
            "delivery_model": "npm_package_tree_plus_node_runtime",
            "binary_bytes": None,
            "installed_closure_bytes": fp["apparent_bytes"],
            "installed_file_count": fp["file_count"],
            "runtime_binary_bytes": node_fp["apparent_bytes"],
            "total_with_runtime_bytes": fp["apparent_bytes"] + node_fp["apparent_bytes"],
            "direct_dependencies": direct_deps,
            "transitive_packages": transitive,
        }

    def measure_cli_startup(self, runs: int) -> Dict[str, Any]:
        bin_path = self._bin_path()
        env = self._env_with_node()
        return {
            "version": benchmark_cli_command([str(bin_path), *self.config["cli_version_args"]], runs=runs, env=env),
            "help": benchmark_cli_command([str(bin_path), *self.config["cli_help_args"]], runs=runs, env=env),
        }

    def _run_helper(
        self,
        helper: Path,
        dsh_root: Path,
        work_dir: Path,
        n: int,
        seed: int,
        compression: str,
        extra: bool,
    ) -> Dict[str, Any]:
        scale_dir = work_dir / f"dsh_{compression}_n{n}"
        if scale_dir.exists():
            shutil.rmtree(scale_dir)
        scale_dir.mkdir(parents=True, exist_ok=True)
        open_runs = 3 if n >= 1000000 else (5 if n >= 100000 else 10)
        timeout_s = 120 if n >= 1000000 else 60
        cmd = [
            str(self._node_bin()),
            str(helper),
            "--n", str(n),
            "--seed", str(seed),
            "--dir", str(scale_dir),
            "--dsh-root", str(dsh_root),
            "--compression", compression,
            "--open-runs", str(open_runs),
            "--append-runs", "15",
        ]
        if extra:
            cmd.append("--extra")
        try:
            proc = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s, env=self._env_with_node())
            if proc.returncode == 0:
                return json.loads(proc.stdout)
            return {
                "status": "error",
                "exit_code": proc.returncode,
                "summary": extract_crash_summary(proc.stderr, proc.returncode),
                "stderr_head": proc.stderr.strip()[:600],
            }
        except subprocess.TimeoutExpired:
            return {"status": "timeout", "timeout_s": timeout_s}
        finally:
            shutil.rmtree(scale_dir, ignore_errors=True)

    def measure_session_scaling(self, scales: List[int], work_dir: Path, seed: int, tail: int) -> Dict[str, Any]:
        helper = self.repo_root / "benchmarks" / "adapters" / "helpers" / "dsh_bench.mjs"
        dsh_root = self.env_dir / "dsh"
        zstd_res: Dict[str, Any] = {}
        none_res: Dict[str, Any] = {}
        extra_n = 10000 if 10000 in scales else scales[0]
        for n in scales:
            zstd_res[str(n)] = self._run_helper(
                helper, dsh_root, work_dir, n, seed, "zstd", extra=(n == extra_n)
            )
            if n <= 100000:
                none_res[str(n)] = self._run_helper(
                    helper, dsh_root, work_dir, n, seed, "none", extra=(n == extra_n)
                )
        return {
            "engine": self.config["session_engine"],
            "compression": "zstd (shipped default) + none (ablation)",
            "durable_append_fsync": True,
            "scales": zstd_res,
            "uncompressed_ablation_scales": none_res,
        }
