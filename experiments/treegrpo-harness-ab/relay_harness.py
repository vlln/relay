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
from typing import Any, Dict, List, Optional, Tuple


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
        self._events: List[Dict[str, Any]] = []       # bounded tail (debug only)
        self._seen_record_ids: set = set()            # guard against stale trace reuse
        self._ready: Optional[Dict[str, Any]] = None
        # Incremental read-side index: avoids O(total nodes) full-directory scan
        # on every path_to_root call (which would pollute latency A/B gates).
        self._index_stamp: Optional[Tuple] = None
        self._rec_to_branch: Dict[str, str] = {}
        self._branch_entries: Dict[str, List[Dict[str, Any]]] = {}
        self._branches_cache: Dict[str, Dict[str, Any]] = {}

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
    def _send(self, frame: Dict[str, Any]) -> Tuple[Dict[str, Any], List[Dict[str, Any]]]:
        """Send one frame, return (ack, events received during THIS call only).

        The RPC append ack carries no entry_id (rpc.go:129), so callers must read
        the trace event emitted in the same exchange. Returning only this call's
        events avoids silently reusing a stale trace from an earlier append.
        """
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

    def _record(self, ev: Dict[str, Any]) -> None:
        self._events.append(ev)
        if len(self._events) > 200:
            del self._events[:len(self._events) - 200]

    def _read_until_type(self, typ: str) -> Dict[str, Any]:
        while True:
            ev = self._readline()
            self._record(ev)
            if ev.get("type") == typ:
                return ev

    def _read_ack(self, fid: str) -> Tuple[Dict[str, Any], List[Dict[str, Any]]]:
        call_events: List[Dict[str, Any]] = []
        while True:
            ev = self._readline()
            self._record(ev)
            call_events.append(ev)
            if ev.get("id") == fid and ev.get("type") in ("ack", "error"):
                if ev.get("type") == "error":
                    raise RuntimeError(f"relay rpc error: {ev}")
                return ev, call_events

    # ---- harness verbs ----
    def append(self, text: str, opaque: Optional[Dict[str, str]] = None, source: str = "user") -> str:
        content: Any = text
        if opaque:
            content = [{"type": "text", "text": text, "opaque": opaque}]
        ack, call_events = self._send(
            {"type": "append", "kind": "observation", "source": source, "content": content}
        )
        # Only look at trace events received during THIS call (never global _events).
        for ev in call_events:
            if ev.get("type") == "trace" and "entry" in ev:
                rid = ev["entry"]["id"]
                if rid in self._seen_record_ids:
                    raise RuntimeError(f"relay rpc returned a reused record id {rid}")
                self._seen_record_ids.add(rid)
                return rid
        raise RuntimeError(f"no trace event for append ack={ack} (queued append needs RPC ack to carry entry_id)")

    def checkout(self, target_id: Optional[str]) -> Dict[str, Any]:
        ack, _ = self._send({"type": "checkout", "target_id": target_id})
        return ack

    # ---- read-side topology (from Relay's own on-disk source of truth) ----
    def _index_stamp_of_dir(self) -> Tuple:
        """Cheap stamp: (file count, sum of sizes, max mtime) of records + branches."""
        files = list((self.session_dir / "records").glob("*.jsonl"))
        bf = self.session_dir / "branches.jsonl"
        if bf.exists():
            files.append(bf)
        return (len(files), sum(p.stat().st_size for p in files),
                max((p.stat().st_mtime_ns for p in files), default=0))

    def _refresh_index(self) -> None:
        """Rebuild the in-memory index only when the on-disk log changed."""
        stamp = self._index_stamp_of_dir()
        if stamp == self._index_stamp:
            return
        self._rec_to_branch = {}
        self._branch_entries = {}
        for p in sorted((self.session_dir / "records").glob("*.jsonl")):
            ents = [json.loads(l) for l in p.read_text(encoding="utf-8").splitlines() if l.strip()]
            self._branch_entries[p.stem] = ents
            for e in ents:
                self._rec_to_branch[e["id"]] = p.stem
        self._branches_cache = {}
        bp = self.session_dir / "branches.jsonl"
        if bp.exists():
            for line in bp.read_text(encoding="utf-8").splitlines():
                if line.strip():
                    r = json.loads(line)
                    self._branches_cache[r["name"]] = r
        self._index_stamp = stamp

    def branches(self) -> Dict[str, Dict[str, Any]]:
        self._refresh_index()
        return dict(self._branches_cache)

    def entries(self) -> List[Dict[str, Any]]:
        self._refresh_index()
        out: List[Dict[str, Any]] = []
        for ents in self._branch_entries.values():
            out.extend(ents)
        return out

    def path_to_root(self, node_id: str) -> List[Dict[str, Any]]:
        """Walk parent_branch/parent_record_id lineage, O(path length) via cached index."""
        self._refresh_index()
        if node_id not in self._rec_to_branch:
            return []
        chain: List[Dict[str, Any]] = []
        cur = node_id
        seen = set()
        while cur and cur not in seen:
            seen.add(cur)
            br = self._rec_to_branch[cur]
            br_entries = self._branch_entries[br]
            idx_cur = next((i for i, e in enumerate(br_entries) if e["id"] == cur), -1)
            seg = br_entries[:idx_cur + 1]   # already [root -> cur] in order
            chain = seg + chain              # parent segments prepend; do NOT reverse
            meta = self._branches_cache.get(br, {})
            parent_rec = meta.get("parent_record_id")
            if not parent_rec:
                break
            cur = parent_rec
        return chain
