# Relay Colab Tree-Rollout Experiment (400 CCU Plan)

This directory contains a turnkey Google Colab workflow to run real **Agent-step Tree-Rollout** experiments with:
- **Primary model (paper-aligned):** `Qwen/Qwen2.5-3B-Instruct` (matches `Tree-GRPO` / `TreeRL` model family)
- **Optional generalization model:** `Qwen/Qwen3-4B`
- **Inference backend:** Single-GPU `vLLM` with `--enable-prefix-caching`
- **Task verifier:** Real Python execution (`mbpp` sanitized test split)
- **Persistence:** Google Drive-backed append-only causal DAG with torn-tail recovery and resume across Colab disconnects

## Quick Start on Colab
1. Upload `relay_tree_rollout_colab.ipynb` to Google Colab.
2. Select **Runtime → Change runtime type → A100 GPU**.
3. Run cells top-to-bottom (`Run All`).
4. If Colab disconnects, simply re-run Cells 2–5 — `run_tree_rollout.py` resumes from the exact persisted DAG node in Google Drive.

## Expected Outputs (saved to Google Drive)
- `relay_tree_session/` — append-only causal DAG (`manifest.json`, `nodes.jsonl`)
- `tree_rollout_out/flat_expanded.jsonl` — expanded leaf trajectories
- `tree_rollout_out/treerl_sqrt_norm.jsonl` — `R(s_n) / sqrt(|L(s_n)|)` normalized process signals
- `tree_rollout_out/relay_dag_dedup.jsonl` — deduplicated DAG node-level export
- `tree_rollout_out/summary.json` — token usage, disk footprint, fault-recovery & saved-token accounting
