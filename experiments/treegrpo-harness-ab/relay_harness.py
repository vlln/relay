#!/usr/bin/env python3
"""Relay-side harness adapter for the Tree-GRPO harness A/B (Phase 0).

Talks to `relay rpc` over NDJSON stdin/stdout. Read-side topology is obtained
by reading the append-only branches.jsonl + records/*.jsonl directly (read-only);
all writes go through the RPC verbs (append/checkout) so Relay remains the
source of truth.

This is a THIN derived-view layer: it stores raw token_ids/log_probs verbatim in
Block.Opaque and never re-tokenizes.
"""

import json
import os
import subprocess
import threading
from pathlib import Path
from typing import Any, Dict, List, Optional


class RelayHarness:
    """Minimal harness over a `relay rpc` subprocess.

    Models a Tree-GRPO-style tree as one Relay session: root = first observation,
    each expansion = checkout(parentID) then append(child). Branch topology is
    read from branches.jsonl (the same source Engine.Header().Branches uses).
    """

    def __init__(self, relay_bin: str, profile_dir: str, session_dir: str, session_id: str = "tree"):
        self.relay_bin = relay_bin
        self.profile_dir = profile_dir
        self.session_dir = Path(session_dir)
        self.session_id = session_id
        self._proc: Optional[subprocess.Popen] = None
        self._lock = threading.Lock()
        self._next_id = 1
        self._events: List[Dict[str, Any]] = []
        self._ready: Optional[Dict[str, Any]] = None

    # ---- lifecycle ----
    def open(self, fresh: bool = True):
        if fresh and self.session_dir.exists():
            import shutil
            shutil.rmtree(self.session_dir)
        self.session_dir.mkdir(parents=True, exist_ok=True)
        self._proc = subprocess.Popen(
            [self.relay_bin, "rpc", "--profile", self.profile_dir, "--session", str(self.session_dir)],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, bufsize=1,
        )
        self._ready = self._read_until_type("ready")

    def close(self):
        if self._proc:
            try:
                self._proc.stdin.close()
            except Exception:
                pass
            try:
                self._proc.wait(timeout=5)
            except Exception:
                self._proc.kill()
            self._proc = None

    # ---- NDJSON plumbing ----
    def _send(self, frame: Dict[str, Any]) -> Dict[str, Any]:
        with self._lock:
            fid = frame.get("id")
            if fid is None:
                fid = str(self._next_id)
                self._next_id += 1
                frame = dict(frame, id=fid)
            self._proc.stdin.write(json.dumps(frame) + "\n")
            self._proc.stdin.flush()
            return self._read_ack(str(fid))

    def _readline(self) -> Dict[str, Any]:
        line = self._proc.stdout.readline()
        if not line:
            raise RuntimeError(f"relay rpc EOF; stderr={self._proc.stderr.read()[:500]}")
        return json.loads(line)

    def _read_until_type(self, typ: str) -> Dict[str, Any]:
        while True:
            ev = self._readline()
            self._events.append(ev)
            if ev.get("type") == typ:
                return ev

    def _read_ack(self, fid: str) -> Dict[str, Any]:
        while True:
            ev = self._readline()
            self._events.append(ev)
            if ev.get("id") == fid and ev.get("type") in ("ack", "error"):
                if ev.get("type") == "error":
                    raise RuntimeError(f"relay rpc error: {ev}")
                return ev

    # ---- harness verbs ----
    def append(self, text: str, opaque: Optional[Dict[str, str]] = None, source: str = "user") -> str:
        content: Any = text
        if opaque:
            content = [{"type": "text", "text": text, "opaque": opaque}]
        ack = self._send({"type": "append", "kind": "observation", "source": source, "content": content})
        # The record ID is emitted in the accompanying `trace` event; find the last trace id.
        for ev in reversed(self._events):
            if ev.get("type") == "trace" and "entry" in ev:
                return ev["entry"]["id"]
        raise RuntimeError("no trace event for append")

    def checkout(self, target_id: Optional[str]) -> Dict[str, Any]:
        return self._send({"type": "checkout", "target_id": target_id})

    # ---- read-side topology (from Relay's own on-disk source of truth) ----
    def branches(self) -> Dict[str, Dict[str, Any]]:
        out: Dict[str, Dict[str, Any]] = {}
        p = self.session_dir / "branches.jsonl"
        if p.exists():
            for line in p.read_text(encoding="utf-8").splitlines():
                if line.strip():
                    r = json.loads(line)
                    out[r["name"]] = r
        return out

    def entries(self) -> List[Dict[str, Any]]:
        out: List[Dict[str, Any]] = []
        for p in sorted((self.session_dir / "records").glob("*.jsonl")):
            for line in p.read_text(encoding="utf-8").splitlines():
                if line.strip():
                    out.append(json.loads(line))
        return out

    def path_to_root(self, node_id: str) -> List[Dict[str, Any]]:
        """Walk parent_branch/parent_record_id lineage from any node to root."""
        branches = self.branches()
        # map record id -> the branch file it lives in
        rec_to_branch: Dict[str, str] = {}
        for p in sorted((self.session_dir / "records").glob("*.jsonl")):
            for line in p.read_text(encoding="utf-8").splitlines():
                if line.strip():
                    rec_to_branch[json.loads(line)["id"]] = p.stem
        if node_id not in rec_to_branch:
            return []
        chain: List[Dict[str, Any]] = []
        cur = node_id
        seen = set()
        while cur and cur not in seen:
            seen.add(cur)
            br = rec_to_branch[cur]
            p = self.session_dir / "records" / f"{br}.jsonl"
            br_entries = [json.loads(l) for l in p.read_text(encoding="utf-8").splitlines() if l.strip()]
            # collect entries in this branch from root up to and including cur
            idx_cur = next((i for i, e in enumerate(br_entries) if e["id"] == cur), -1)
            seg = br_entries[:idx_cur + 1]
            chain = list(reversed(seg)) + chain
            meta = branches.get(br, {})
            parent_rec = meta.get("parent_record_id")
            if not parent_rec:
                break
            cur = parent_rec
        return chain
