#!/usr/bin/env python3
"""Reproducible Linux benchmark comparing Relay and jcode v1.11.7 on:
  1. Installed footprint & CLI --version cold startup
  2. 1-session base PSS and per-additional-session PSS: (PSS_10 - PSS_1) / 9
     using identical daemon + ACP architecture on /proc/<pid>/smaps_rollup
  3. jcode session scaling (10^2, 10^4, 10^5, 10^6 cold disk open via session/resume)
  4. jcode native session/fork storage delta bytes & latency
"""
from __future__ import annotations

import json
import os
import shutil
import signal
import statistics
import subprocess
import tempfile
import time
from pathlib import Path

RELAY_BIN = Path("/working_dir/c_7979ef3cf81bd33d/downstream_tests/relay")
JCODE_BIN = Path("/tmp/bench_jcode/jcode-linux-x86_64.bin")
OUT_PATH = Path("/working_dir/c_7979ef3cf81bd33d/relay/benchmarks/evidence/jcode-and-pss-latest.json")


def read_pss_kib(pid: int) -> int:
    try:
        text = Path(f"/proc/{pid}/smaps_rollup").read_text()
        for line in text.splitlines():
            if line.startswith("Pss:"):
                return int(line.split()[1])
    except Exception:
        pass
    return 0


def child_pids(root_pid: int) -> list[int]:
    """Return root_pid and all descendant PIDs."""
    children: dict[int, list[int]] = {}
    for entry in os.listdir("/proc"):
        if not entry.isdigit():
            continue
        pid = int(entry)
        try:
            stat = Path(f"/proc/{pid}/stat").read_text()
            rp = stat.rfind(")")
            ppid = int(stat[rp + 2 :].split()[1])
            children.setdefault(ppid, []).append(pid)
        except Exception:
            continue
    out = []
    stack = [root_pid]
    seen = set()
    while stack:
        cur = stack.pop()
        if cur in seen:
            continue
        seen.add(cur)
        out.append(cur)
        stack.extend(children.get(cur, []))
    return out


def tree_pss_kib(pids: list[int]) -> int:
    all_pids: set[int] = set()
    for p in pids:
        if p > 0:
            all_pids.update(child_pids(p))
    return sum(read_pss_kib(p) for p in all_pids)


def bench_cli_version(binary: Path, runs: int = 12, warmup: int = 3) -> dict:
    for _ in range(warmup):
        subprocess.run([str(binary), "--version"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
    durs = []
    for _ in range(runs):
        t0 = time.perf_counter()
        subprocess.run([str(binary), "--version"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
        durs.append((time.perf_counter() - t0) * 1000.0)
    durs.sort()
    return {
        "n": len(durs),
        "unit": "ms",
        "min": round(durs[0], 3),
        "p50": round(statistics.median(durs), 3),
        "p95": round(durs[int(0.95 * (len(durs) - 1))], 3),
        "max": round(durs[-1], 3),
    }


def rpc_call(proc: subprocess.Popen, req_id: int, method: str, params: dict, timeout: float = 60.0) -> dict | None:
    proc.stdin.write(json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}) + "\n")
    proc.stdin.flush()
    deadline = time.time() + timeout
    while time.time() < deadline:
        line = proc.stdout.readline()
        if not line:
            return None
        try:
            msg = json.loads(line)
        except Exception:
            continue
        if msg.get("id") == req_id:
            return msg
    return None


def bench_relay_pss(trials: int = 3) -> dict:
    base_list, ten_list, extra_list = [], [], []
    for _ in range(trials):
        tmp = Path(tempfile.mkdtemp(prefix="bench_relay_pss_"))
        try:
            work = tmp / "work"
            home = tmp / "home"
            sdir = tmp / "sessions"
            work.mkdir(); home.mkdir(); sdir.mkdir()
            sock = str(tmp / "relay.sock")
            env = os.environ.copy()
            env["RELAY_HOME"] = str(home)
            env["ANTHROPIC_API_KEY"] = "test-key"

            daemon = subprocess.Popen(
                [str(RELAY_BIN), "serve", "--socket", sock, "--idle-ttl", "10m"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=env
            )
            deadline = time.time() + 5
            while time.time() < deadline and not os.path.exists(sock):
                time.sleep(0.02)

            acp = subprocess.Popen(
                [str(RELAY_BIN), "acp", "--daemon", sock, "--tool-sets", "pi", "--sessions-dir", str(sdir), "--idle-ttl", "0"],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                text=True, env=env
            )
            rpc_call(acp, 1, "initialize", {"protocolVersion": 1})
            rpc_call(acp, 2, "session/new", {"cwd": str(work)})
            time.sleep(0.15)
            pss_1 = tree_pss_kib([daemon.pid, acp.pid])

            for i in range(9):
                rpc_call(acp, 3 + i, "session/new", {"cwd": str(work)})
            time.sleep(0.20)
            pss_10 = tree_pss_kib([daemon.pid, acp.pid])

            base_list.append(pss_1 / 1024.0)
            ten_list.append(pss_10 / 1024.0)
            extra_list.append((pss_10 - pss_1) / 9.0 / 1024.0)

            acp.stdin.close()
            acp.terminate(); daemon.terminate()
            for p in (acp, daemon):
                try:
                    p.wait(timeout=3)
                except Exception:
                    p.kill()
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    return {
        "trials": trials,
        "pss_1_session_mib": round(statistics.median(base_list), 3),
        "pss_10_sessions_mib": round(statistics.median(ten_list), 3),
        "pss_per_extra_session_mib": round(statistics.median(extra_list), 3),
    }


def bench_jcode_pss(trials: int = 3) -> dict:
    base_list, ten_list, extra_list = [], [], []
    for _ in range(trials):
        tmp = Path(tempfile.mkdtemp(prefix="bench_jcode_pss_"))
        daemon_pid = 0
        try:
            work = tmp / "work"
            jhome = tmp / "jhome"
            rdir = tmp / "run"
            work.mkdir(); jhome.mkdir(); rdir.mkdir()
            sock = str(rdir / "jcode.sock")
            env = os.environ.copy()
            env["JCODE_HOME"] = str(jhome)
            env["HOME"] = str(tmp)
            env["XDG_RUNTIME_DIR"] = str(rdir)
            env["ANTHROPIC_API_KEY"] = "test-key"

            acp = subprocess.Popen(
                [str(JCODE_BIN), "--no-update", "--no-selfdev", "--socket", sock, "acp"],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                text=True, env=env
            )
            rpc_call(acp, 1, "initialize", {"protocolVersion": 1})
            rpc_call(acp, 2, "session/new", {"cwd": str(work)})
            time.sleep(0.25)

            # Find auto-spawned jcode daemon PID from servers.json
            srv_json = jhome / "servers.json"
            if srv_json.exists():
                try:
                    sdata = json.loads(srv_json.read_text())
                    for v in sdata.values():
                        if isinstance(v, dict) and v.get("socket") == sock:
                            daemon_pid = int(v.get("pid", 0))
                except Exception:
                    pass

            pss_1 = tree_pss_kib([daemon_pid, acp.pid])

            for i in range(9):
                rpc_call(acp, 3 + i, "session/new", {"cwd": str(work)})
            time.sleep(0.30)
            pss_10 = tree_pss_kib([daemon_pid, acp.pid])

            base_list.append(pss_1 / 1024.0)
            ten_list.append(pss_10 / 1024.0)
            extra_list.append((pss_10 - pss_1) / 9.0 / 1024.0)

            acp.stdin.close()
            acp.terminate()
            try:
                acp.wait(timeout=3)
            except Exception:
                acp.kill()
            if daemon_pid > 0:
                try:
                    os.kill(daemon_pid, signal.SIGTERM)
                    time.sleep(0.1)
                    os.kill(daemon_pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    return {
        "trials": trials,
        "pss_1_session_mib": round(statistics.median(base_list), 3),
        "pss_10_sessions_mib": round(statistics.median(ten_list), 3),
        "pss_per_extra_session_mib": round(statistics.median(extra_list), 3),
    }


def write_jcode_fixture(path: Path, sess_id: str, cwd: str, n_events: int) -> int:
    """Write a canonical ~180-byte-per-message jcode session JSON fixture."""
    payload = "benchmark event payload line with deterministic content for session scaling test "
    with open(path, "w", encoding="utf-8") as f:
        f.write(
            f'{{"id":"{sess_id}","parent_id":null,"title":"bench-{n_events}",'
            f'"working_dir":{json.dumps(cwd)},'
            f'"created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:01Z","messages":['
        )
        for i in range(n_events):
            role = "user" if i % 2 == 0 else "assistant"
            if i > 0:
                f.write(",")
            f.write(
                f'{{"id":"msg_{i}","role":"{role}","content":[{{"type":"text","text":"{payload}{i:07d}"}}],"timestamp":"2026-12-19T00:00:00Z"}}'
            )
        f.write("]}")
    return path.stat().st_size


def evict_page_cache(path: Path) -> None:
    fd = os.open(str(path), os.O_RDONLY)
    try:
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
    finally:
        os.close(fd)


def bench_jcode_scaling_and_fork(scales: list[int]) -> dict:
    results = {}
    for n in scales:
        tmp = Path(tempfile.mkdtemp(prefix=f"bench_jcode_n{n}_"))
        daemon_pid = 0
        try:
            work = tmp / "work"
            jhome = tmp / "jhome"
            sdir = jhome / "sessions"
            rdir = tmp / "run"
            work.mkdir(); sdir.mkdir(parents=True); rdir.mkdir()
            sock = str(rdir / "jcode.sock")
            sess_id = f"session_bench_{n}"
            sess_file = sdir / f"{sess_id}.json"

            fixture_bytes = write_jcode_fixture(sess_file, sess_id, str(work), n)
            evict_page_cache(sess_file)

            env = os.environ.copy()
            env["JCODE_HOME"] = str(jhome)
            env["HOME"] = str(tmp)
            env["XDG_RUNTIME_DIR"] = str(rdir)
            env["ANTHROPIC_API_KEY"] = "test-key"

            acp = subprocess.Popen(
                [str(JCODE_BIN), "--no-update", "--no-selfdev", "--socket", sock, "acp"],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                text=True, env=env
            )
            rpc_call(acp, 1, "initialize", {"protocolVersion": 1}, timeout=15.0)

            # Cold disk open via session/resume
            t0 = time.perf_counter()
            res_open = rpc_call(acp, 2, "session/resume", {"sessionId": sess_id, "cwd": str(work)}, timeout=60.0)
            open_ms = (time.perf_counter() - t0) * 1000.0

            # Track daemon PID for cleanup
            srv_json = jhome / "servers.json"
            if srv_json.exists():
                try:
                    sdata = json.loads(srv_json.read_text())
                    for v in sdata.values():
                        if isinstance(v, dict) and v.get("socket") == sock:
                            daemon_pid = int(v.get("pid", 0))
                except Exception:
                    pass

            if not res_open or "error" in res_open:
                results[str(n)] = {
                    "status": "error" if res_open else "timeout",
                    "fixture_bytes": fixture_bytes,
                    "detail": res_open,
                }
            else:
                before_bytes = sum(f.stat().st_size for f in sdir.rglob("*") if f.is_file())
                t_fork = time.perf_counter()
                res_fork = rpc_call(acp, 3, "session/fork", {"sessionId": sess_id, "cwd": str(work)}, timeout=60.0)
                fork_ms = (time.perf_counter() - t_fork) * 1000.0
                after_bytes = sum(f.stat().st_size for f in sdir.rglob("*") if f.is_file())
                delta_bytes = after_bytes - before_bytes
                results[str(n)] = {
                    "status": "ok",
                    "event_count": n,
                    "fixture_bytes": fixture_bytes,
                    "cold_open_ms": round(open_ms, 3),
                    "fork_ok": bool(res_fork and "result" in res_fork),
                    "fork_ms": round(fork_ms, 3),
                    "fork_delta_bytes": delta_bytes,
                }

            acp.stdin.close()
            acp.terminate()
            try:
                acp.wait(timeout=3)
            except Exception:
                acp.kill()
            if daemon_pid > 0:
                try:
                    os.kill(daemon_pid, signal.SIGTERM)
                    time.sleep(0.1)
                    os.kill(daemon_pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
        finally:
            shutil.rmtree(tmp, ignore_errors=True)
    return results


def main() -> None:
    report = {
        "captured_at_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "relay": {
            "binary_bytes": RELAY_BIN.stat().st_size,
            "cli_version": bench_cli_version(RELAY_BIN),
            "daemon_acp_pss": bench_relay_pss(trials=3),
        },
        "jcode": {
            "version": "1.11.7",
            "git_ref": "632b29e76",
            "binary_bytes": JCODE_BIN.stat().st_size,
            "cli_version": bench_cli_version(JCODE_BIN),
            "daemon_acp_pss": bench_jcode_pss(trials=3),
            "scaling_and_fork": bench_jcode_scaling_and_fork([100, 10000, 100000, 1000000]),
        },
    }
    OUT_PATH.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
