#!/usr/bin/env python3
"""Deterministic canonical workload generator for Relay 4-way benchmarks.

Every adapter consumes the exact same logical event stream defined by:
  - PRNG: SplitMix64(seed=20261219)
  - Event pattern (repeating 4-event turn cycle):
      0: user prompt (~96 bytes logical text)
      1: assistant message + tool_call (~128 bytes logical text)
      2: tool_result (~144 bytes logical text)
      3: assistant final answer (~120 bytes logical text)
  - Compaction boundary: for N >= 100, a compaction record is placed at index
    (N - compaction_tail_events), keeping the final 50 events active.

Because all adapters implement the same deterministic formula (and verify the
SHA-256 manifest of the first/last 50 canonical payloads), N=1,000,000 fixtures
can be streamed in O(1) memory without storing a 200 MB intermediate file.
"""

from __future__ import annotations

import hashlib
import json
from typing import Dict, Iterator, List


DEFAULT_SEED = 20261219
DEFAULT_TAIL = 50
BASE_TS_MS = 1797638400000  # 2026-12-19T00:00:00Z


def _splitmix64(x: int) -> int:
    x = (x + 0x9E3779B97F4A7C15) & 0xFFFFFFFFFFFFFFFF
    z = x
    z = ((z ^ (z >> 30)) * 0xBF58476D1CE4E5B9) & 0xFFFFFFFFFFFFFFFF
    z = ((z ^ (z >> 27)) * 0x94D049BB133111EB) & 0xFFFFFFFFFFFFFFFF
    return z ^ (z >> 31)


def canonical_event(index: int, seed: int = DEFAULT_SEED) -> Dict[str, object]:
    """Return the deterministic canonical event at 0-based index."""
    h = _splitmix64(seed + index)
    token = f"{h:016x}"
    phase = index % 4
    ts_ms = BASE_TS_MS + index * 1000
    if phase == 0:
        return {
            "seq": index + 1,
            "kind": "user",
            "ts_ms": ts_ms,
            "text": (
                f"Turn {index // 4}: inspect module_{token[:6]}.go and verify "
                f"invariant check_{token[6:12]} against spec hash {token}."
            ),
        }
    if phase == 1:
        return {
            "seq": index + 1,
            "kind": "assistant_tool_call",
            "ts_ms": ts_ms,
            "tool_name": "read_file",
            "tool_call_id": f"call_{index:08d}",
            "text": (
                f"Reading module_{token[:6]}.go around offset {h % 4096} "
                f"to confirm guard_{token[6:12]} (trace={token})."
            ),
        }
    if phase == 2:
        return {
            "seq": index + 1,
            "kind": "tool_result",
            "ts_ms": ts_ms,
            "tool_call_id": f"call_{index - 1:08d}",
            "text": (
                f"ok: module_{token[:6]}.go lines {(h % 500) + 1}..{(h % 500) + 25} "
                f"digest={token} status=verified bytes={1024 + (h % 4096)}."
            ),
        }
    return {
        "seq": index + 1,
        "kind": "assistant",
        "ts_ms": ts_ms,
        "text": (
            f"Verified invariant check_{token[6:12]} in module_{token[:6]}.go; "
            f"no drift detected (digest={token})."
        ),
    }


def iter_canonical_events(n: int, seed: int = DEFAULT_SEED) -> Iterator[Dict[str, object]]:
    for i in range(n):
        yield canonical_event(i, seed=seed)


def corpus_manifest(scales: List[int], seed: int = DEFAULT_SEED, tail: int = DEFAULT_TAIL) -> Dict[str, object]:
    """Compute a reproducible SHA-256 manifest for the canonical corpus spec."""
    entries = {}
    for n in scales:
        h = hashlib.sha256()
        sample_indices = list(range(min(n, 50))) + list(range(max(50, n - 50), n))
        total_sample_bytes = 0
        for idx in sample_indices:
            raw = json.dumps(canonical_event(idx, seed=seed), separators=(",", ":"), sort_keys=True).encode("utf-8")
            h.update(raw)
            h.update(b"\n")
            total_sample_bytes += len(raw)
        entries[str(n)] = {
            "event_count": n,
            "compaction_at_index": max(0, n - tail) if n >= 100 else None,
            "active_tail_events": min(n, tail),
            "avg_logical_event_bytes": round(total_sample_bytes / max(1, len(sample_indices)), 1),
            "boundary_sha256": h.hexdigest(),
        }
    return {
        "generator": "benchmarks/corpus/generate.py",
        "prng": "SplitMix64",
        "seed": seed,
        "base_timestamp_ms": BASE_TS_MS,
        "compaction_tail_events": tail,
        "scales": entries,
    }


if __name__ == "__main__":
    print(json.dumps(corpus_manifest([100, 10000, 100000, 1000000]), indent=2))
