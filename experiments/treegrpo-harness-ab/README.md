# Tree-GRPO Harness A/B — Phase 0 (topology semantics)

This directory runs the Phase-0 gate from
[`docs/experiments/tree-grpo-harness-replacement.md`](../../docs/experiments/tree-grpo-harness-replacement.md):
it verifies that a Relay v3 harness can reproduce Tree-GRPO's rollout tree-state
semantics, before any vLLM/training work.

Scope: **topology only** (Phase 0). Tensor/`token_ids`/`log_probs` byte-identity
is Phase 1; end-to-end training A/B is Phase 2.

## What it compares

The same deterministic tree-operation sequence drives two harnesses:

- **baseline** (`baseline_tree.py`): a faithful pure-Python port of Tree-GRPO's
  `TreeNode` tree algorithm (`AMAP-ML/Tree-GRPO`, Apache-2.0, read-only). Only
  tensor fields are dropped; `add_child` / `get_subtree_nodes` /
  `get_expand_node` / `sample_leaf` / `_prune_subtree` / score backprop are
  reproduced verbatim.
- **candidate** (`relay_harness.py`): a thin adapter over `relay rpc`
  (NDJSON stdin/stdout). Writes go through `append` / `checkout` verbs; the tree
  topology is read back **purely from Relay's own on-disk source of truth**
  (`branches.jsonl` + `records/*.jsonl`), with no adapter-side bookkeeping.

## Gates

| Gate | What it checks | Result |
|---|---|---|
| G1 | node set + parent lineage + leaf flags | PASS |
| G2 | root-to-leaf active path | PASS |
| G3 | `sample_leaf(k)` under the same seed (same leaves, same pruning) | PASS |
| G4 | score backprop determinism | PASS |

10 nodes, 9 branches, seed 1234. Run:

```bash
make build   # produce ./relay at repo root
python3 experiments/treegrpo-harness-ab/ab_driver.py
```

Paths are configurable via `RELAY_BIN`, `RELAY_PROFILE`, `RELAY_SESSION`.

## Caveats for later gates

- **Gate 3 (crash recovery)**: construct the harness with `fresh=False` — the
  default `open(fresh=True)` calls `shutil.rmtree()` on the session dir, which
  would delete the very state the recovery test needs to inspect.
- **Gate 2 (latency/fork A/B)**: this adapter maintains an incremental in-memory
  index, so `path_to_root()` is O(path length), not an O(total nodes) full scan.
  Even so, any latency measured through this Python adapter includes adapter
  overhead. To measure **Relay's real** checkout/path latency, call the Go
  `ext/store.Log.PathToRoot()` directly (it has a `byID` index + lazy branch
  loading) rather than timing the Python adapter.
- The `relay rpc` append ack carries no `entry_id` (`rpc.go:129`); the adapter
  reads the `trace` event emitted in the same exchange and guards against
  reusing a stale id from a previous append. If a future `queued` append defers
  its `trace` event past the ack, the RPC protocol should be extended to return
  `entry_id` in the ack.

## Why this matters

G1–G4 passing means the **control-plane half** of Tree-GRPO's `TreeNode` —
tree topology, branching, checkout, leaf sampling, score propagation — is
1:1 reproducible from Relay's branch-based DAG. This is the precondition for
claiming "Relay can replace the Tree-GRPO harness". It does **not** yet cover
the tensor state (`input_ids`/`responses`/`log_probs`), which Phase 1 verifies
by storing them verbatim in `Block.Opaque` and checking byte-identity.

## Note on the failed earlier approach

An earlier attempt used a self-written rollout controller
(`experiments/colab_tree_rollout/`) with a Python-reimplemented DAG store. That
cannot support the "atomic harness replacement" claim — the rollout logic
itself was invented, so it proved nothing about Relay's compatibility with the
real harness. This A/B uses Tree-GRPO's actual tree algorithm as the baseline.
