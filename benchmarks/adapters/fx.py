"""Vercel fx benchmark adapter."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
from pathlib import Path
from typing import Any, Dict, List

from .base import BenchmarkAdapter, benchmark_cli_command, measure_dir_footprint


def _write_private_json(path: Path, value: object) -> None:
    path.write_text(json.dumps(value, separators=(",", ":")) + "\n", encoding="utf-8")
    path.chmod(0o600)


def _create_fx_projected_fixture(home: Path, workspace: Path, log_size_bytes: int, event_count: int) -> None:
    """Create a schema-v3 projected fx session fixture (matching fx/benchmarks/session_list_fixture.py)."""
    sessions_root = home / ".fx" / "sessions"
    sessions_root.mkdir(parents=True, mode=0o700, exist_ok=True)
    (home / ".fx").chmod(0o700)
    sessions_root.chmod(0o700)

    session_id = "benchmark-session-00"
    authority_id = f"{1:032x}"
    generation = f"{101:032x}"
    session_dir = sessions_root / session_id
    session_dir.mkdir(mode=0o700, exist_ok=True)

    for lock_name in ("session.lock", "commit.lock"):
        lock = session_dir / lock_name
        lock.touch(mode=0o600)
        lock.chmod(0o600)

    event_log = session_dir / "events.jsonl"
    with event_log.open("wb") as f:
        f.truncate(log_size_bytes)
    event_log.chmod(0o600)

    _write_private_json(
        session_dir / "authority.json",
        {
            "schema_version": 1,
            "session_id": session_id,
            "authority_id": authority_id,
            "storage_format": "event_log_v1",
            "source": "native_create",
        },
    )
    _write_private_json(
        session_dir / f"commit.{generation}.json",
        {
            "schema_version": 1,
            "session_id": session_id,
            "log_generation": generation,
            "through_seq": event_count,
            "through_event_id": f"{201:032x}",
            "through_event_log_bytes": log_size_bytes,
        },
    )
    _write_private_json(
        session_dir / "session.json",
        {
            "schema_version": 3,
            "storage_format": "event_log_v1",
            "id": session_id,
            "authority_id": authority_id,
            "log_generation": generation,
            "created_at_ms": 1797638400000,
            "updated_at_ms": 1797638500000,
            "origin_workspace_root": str(workspace),
            "workspace_root": str(workspace),
            "conversation_language": "en",
            "history_len": event_count,
            "total_input_tokens": 0,
            "total_output_tokens": 0,
            "last_event_seq": event_count,
            "event_log_bytes": log_size_bytes,
            "event_log_stat_fingerprint": "00" * 32,
            "generation_base_seq": 1,
            "generation_base_bytes": log_size_bytes,
            "checkpoint_seq": None,
            "checkpoint_sha256": None,
            "preferences": {
                "model": "anthropic/claude-opus-4.7",
                "effort": "auto",
                "fast_mode": False,
            },
        },
    )
    _write_private_json(
        session_dir / "display.json",
        {
            "schema_version": 1,
            "title": "Benchmark session 00",
            "preview": f"Benchmark session with {event_count} events",
            "origin_workspace_root": str(workspace),
        },
    )


class FxAdapter(BenchmarkAdapter):
    def _binary_path(self) -> Path:
        return (self.env_dir / self.config["binary_relpath"]).resolve()

    def inspect_version(self) -> Dict[str, Any]:
        bin_path = self._binary_path()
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
            "pinned_ref": self.config["pinned_ref"],
            "repo_url": self.config["repo_url"],
            "download_url": self.config.get("download_url"),
            "runtime": self.config["runtime"],
            "session_engine": self.config["session_engine"],
        }

    def measure_footprint(self) -> Dict[str, Any]:
        bin_path = self._binary_path()
        fp = measure_dir_footprint(bin_path)
        return {
            "delivery_model": "single_native_binary",
            "binary_bytes": fp["apparent_bytes"],
            "installed_closure_bytes": fp["apparent_bytes"],
            "installed_file_count": 1,
            "runtime_binary_bytes": 0,
            "total_with_runtime_bytes": fp["apparent_bytes"],
            "direct_dependencies": 0,
            "transitive_packages": 0,
        }

    def measure_cli_startup(self, runs: int) -> Dict[str, Any]:
        bin_path = self._binary_path()
        return {
            "version": benchmark_cli_command([str(bin_path), *self.config["cli_version_args"]], runs=runs),
            "help": benchmark_cli_command([str(bin_path), *self.config["cli_help_args"]], runs=runs),
        }

    def measure_session_scaling(self, scales: List[int], work_dir: Path, seed: int, tail: int) -> Dict[str, Any]:
        bin_path = self._binary_path()
        results: Dict[str, Any] = {}
        # Approximate canonical byte size (~240 bytes/event) for sparse projected log fixture.
        for n in scales:
            scale_dir = work_dir / f"fx_n{n}"
            if scale_dir.exists():
                shutil.rmtree(scale_dir)
            home_dir = scale_dir / "home"
            ws_dir = scale_dir / "workspace"
            home_dir.mkdir(parents=True, exist_ok=True)
            ws_dir.mkdir(parents=True, exist_ok=True)
            log_size = n * 240
            _create_fx_projected_fixture(home_dir, ws_dir, log_size, n)
            env = os.environ.copy()
            env["HOME"] = str(home_dir)
            cli_res = benchmark_cli_command([str(bin_path), "sessions"], runs=7, warmup=2, cwd=ws_dir, env=env)
            results[str(n)] = {
                "status": cli_res.get("status"),
                "event_count": n,
                "sparse_log_bytes": log_size,
                "cli_sessions_list": cli_res,
                "in_process_open_project_append": {
                    "status": "unsupported",
                    "reason": "fx is shipped as a standalone CLI binary without a public embeddable library API for raw Open/Project/Append microbenchmarks; CLI `fx sessions` over native schema-v3 projected sessions is measured instead.",
                },
            }
            shutil.rmtree(scale_dir, ignore_errors=True)
        return {
            "engine": self.config["session_engine"],
            "compaction_supported": True,
            "scales": results,
        }
