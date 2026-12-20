# Tree-GRPO Harness → Relay v3 Replacement Contract

## Goal

Orthogonally replace the **rollout harness** of Tree-GRPO with Relay v3, keeping
gradient computation (verl actor/log_prob/advantage) and training (optimizer /
FSDP) untouched. The only interface between the replaced harness and the rest is
a standard trajectory batch (`DataProto`).

## Three-plane decomposition

```
┌─────────────────────────────────────────────────────────────┐
│ Relay v3 (control plane / source of truth)                  │
│  - causal DAG topology (parent/child, branches)             │
│  - 4 verbs: append / run / abort / checkout                 │
│  - action & observation entries                             │
│  - crash self-heal (torn-tail), immutable profile fingerprint│
│  - Block.Opaque / BlobRef: store raw token_ids, log_probs,  │
│    masks verbatim (avoids re-tokenize drift)                 │
└───────────────────────────┬─────────────────────────────────┘
                            │ ActivePath() / ReadBlob() / Header()
┌───────────────────────────▼─────────────────────────────────┐
│ Python glue adapter (thin derived-view layer)               │
│  - read path from Relay -> deserialize token_ids/log_probs   │
│  - derive attention_mask, position_ids,                     │
│    responses_with_info_mask, turns_mask                     │
│  - pad_and_stack into DataProto                             │
└───────────────────────────┬─────────────────────────────────┘
                            │ DataProto (standard trajectory)
┌───────────────────────────▼─────────────────────────────────┐
│ vLLM / veRL (execution & training plane)                    │
│  - stateless generation (prompt in -> tokens out)           │
│  - gradient / advantage / token_level_scores                │
│  - parameter updates                                        │
└─────────────────────────────────────────────────────────────┘
```

## Field-level mapping: Tree-GRPO `TreeNode` -> Relay

Source: `AMAP-ML/Tree-GRPO` `search_r1/llm_agent/tree_node.py`,
`generation_ts.py` (read-only reference, Apache-2.0).

### A. State owned by Relay (control plane)

| TreeNode field | Relay representation | Notes |
|---|---|---|
| `tree_uid` | session `Header.ID` (one Relay session per tree) | or a `tree_uid` tag in Entry.Opaque |
| `node_uid` | `Entry.ID` | Relay's short hex ID |
| `parent_node` / `_child_node` | **NOT an Entry.parent field** — topology is branch-based: a child is created by `Checkout(parentID)` then `AppendObservation`; the parent is implicit in the checkout-then-append sequence. `SessionHeader.Head.Branch`, `ForkedFrom`, `ForkBoundary` carry branch lineage. | see §C `get_subtree_nodes` |
| `depth` | derived from path length | no need to store |
| `is_root` | first entry in branch | implicit |
| `is_leaf` / `is_active` | `Entry.Opaque["is_leaf"]`, `["is_active"]` | control-plane flags |
| `original_score`, `final_score`, `subtree_leaf_score` | read-only derived sidecar keyed by entry_id, or NEW appended score entries | these are computed in tree post-processing; do NOT mutate historical `Entry.Opaque` (append-only log) |
| `valid_action_stats`, `valid_search_stats` | `Entry.Opaque[...]` | counters |
| `reward_mode`, `margin` | Profile-level constants | not per-node |

### B. Raw tensors stored verbatim in opaque/blob (NO re-tokenization)

| TreeNode field | Relay representation | Why |
|---|---|---|
| `input_ids` | `Block.Opaque["token_ids_b64"]` or `BlobRef` | must match vLLM KV exactly |
| `responses` | `Block.Opaque["response_ids_b64"]` / BlobRef | token-level reward alignment |
| `attention_mask`, `position_ids` | derived by adapter from token_ids | deterministic, no drift |
| `responses_with_info_mask`, `turns_mask` | `Block.Opaque["info_mask_b64"]`, `["turns_mask_b64"]` | produced during rollout |
| `log_prob_node`, `log_prob_list` | `Block.Opaque["logprobs_b64"]` | gradient input, must be verbatim |

### C. Algorithm logic NOT replaced (stays in Python, operates on Relay queries)

- `get_subtree_nodes()` -> reconstruct the ENTIRE tree purely from Relay
  storage, no adapter-side topology bookkeeping required:
  `Engine.Header().Branches` is `map[string]BranchMeta` with each branch's
  `ParentBranch` + `ParentRecordID` (loaded from append-only `branches.jsonl` on
  open). `ext/store.Log.Entries()` returns all records across all branches;
  `PathToRoot(nodeID)` returns any node's ancestor chain. The adapter walks
  `Branches` lineage + `Entries()` to build the tree. Checkout works by record
  ID (`Checkout(targetID *string)`), not branch name — appending at an interior
  node auto-mints `records/b00N.jsonl` and updates topology, so the caller
  never needs to know the branch name. `pkg/relay.Engine.Header()` passes the
  full `SessionHeader` through verbatim. No new core API is needed; at most
  1-2 read-only passthroughs if accessing only `pkg/relay` (or read
  `Header().Branches` + `records/<branch>.jsonl` directly).
- `get_expand_node(n, mode)` -> sampling over Relay DAG nodes (keep Tree-GRPO heuristic).
- `sample_leaf(k)` + `_prune_subtree()` -> prune = checkout to selected leaves; Relay
  `Checkout(targetID)` gives O(1) branch switch with zero disk rewrite.
- `calculate_final_score_from_root()` -> DFS over Relay DAG (read-only). Relay
  `records/*.jsonl` is an **append-only immutable log**: historical nodes'
  `Entry.Opaque` cannot be rewritten in place. Emit scores as NEW appended
  score/reward entries (keyed by the target entry_id), or export a read-only
  derived sidecar `map[entry_id] -> score`. Never mutate history.
- `get_token_level_score_from_leaf()` -> adapter consumes Opaque masks + logprobs.
- `delete_tree_from_root()` -> Relay session close / store drop.

### D. The four verbs mapped to rollout operations

| Tree-GRPO operation | Relay verb |
|---|---|
| create root `TreeNode` | `Open(profile, store)` -> session |
| add action/observation step | `AppendObservation(source, blocks)` |
| expand a node (fork) | `Checkout(&nodeID)` then append; or `ext/store.Fork` for cross-session |
| abandon a branch | `Abort()` / `Checkout(nil)` (new root) |
| crash mid-turn (torn tail) | Relay self-heal on `Open()`; `repaired_torn_lines` counter |
| read current path for vLLM | `ActivePath()` + adapter derive tensors |

## Validation gates (Rollout A/B, before any training)

1. **Zero-drift check**: for the same seed & model, Tree-GRPO original harness and
   Relay harness must produce byte-identical `input_ids`, `responses`,
   `responses_with_info_mask`, `turns_mask`, `log_prob_list` for every sampled
   leaf. Any drift = re-tokenization bug; fix Opaque storage.
2. **Disk/fork A/B**: measure DAG disk bytes and `Checkout()` latency vs
   Tree-GRPO in-memory tree copy; expect O(1) lazy checkout.
3. **Crash-recovery A/B**: inject torn-tail at step N; both must recover identical
   committed entries; Relay reports `repaired_torn_lines`.
4. **Token-waste A/B**: simulate disconnect; measure tokens recomputed by
   re-rollout from scratch vs Relay resume.

Only after all 4 gates pass do we run the end-to-end training A/B (same tree data
into verl, compare reward curve).

## Scope discipline

- Do NOT touch verl / vLLM / reward_fn / model / sampling params during the
  harness replacement. The adapter's sole job is to reproduce the exact
  `DataProto` that Tree-GRPO's `TreeNode` path would have produced.
- Do NOT re-tokenize text. Always deserialize stored token_ids from Opaque/BlobRef.
- The 400-CCU Colab budget is for gates 1-4 (rollout only); training A/B is optional
  follow-up.
