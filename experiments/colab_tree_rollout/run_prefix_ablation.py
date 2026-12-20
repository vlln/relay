#!/usr/bin/env python3
"""Stage 2: three-way prefix-weighting LoRA ablation on frozen Relay DAG exports.

Three matched adapters are trained from the SAME frozen node set (relay_dag_dedup.jsonl),
differing only in how shared prefixes are weighted:

  flat   : weight = leaf_count              (implicit duplication of shared prefixes)
  treerl : weight = norm_reward = R/√|L|    (TreeRL sqrt-normalized process reward)
  relay  : weight = 1                       (deduplicated node-level DAG, uniform)

Everything else (model, seed, LoRA rank/alpha, LR, epochs, eval set) is identical.
Pass@1 is measured on held-out mbpp test tasks with greedy decoding and real Python tests.
"""

import argparse
import json
import os
import random
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any, Dict, List, Tuple

import torch
import torch.nn.functional as F
from torch.utils.data import Dataset
from transformers import AutoModelForCausalLM, AutoTokenizer, Trainer, TrainingArguments
from peft import LoraConfig, get_peft_model


def extract_python_code(text: str) -> str:
    if "```python" in text:
        return text.split("```python", 1)[1].split("```", 1)[0].strip()
    if "```" in text:
        return text.split("```", 1)[1].split("```", 1)[0].strip()
    return text.strip()


def run_python_tests(code: str, tests: str, timeout_s: float = 5.0) -> bool:
    script = f"{code}\n\n{tests}\nprint('ALL_TESTS_PASSED')\n"
    with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tf:
        tf.write(script)
        path = tf.name
    try:
        proc = subprocess.run(
            [sys.executable, path], capture_output=True, text=True, timeout=timeout_s
        )
        return proc.returncode == 0 and "ALL_TESTS_PASSED" in proc.stdout
    except subprocess.TimeoutExpired:
        return False
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass


def load_nodes(path: Path) -> Dict[str, Dict[str, Any]]:
    nodes: Dict[str, Dict[str, Any]] = {}
    with path.open(encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                r = json.loads(line)
                nodes[r["node_id"]] = r
    return nodes


def path_to_root(nodes: Dict[str, Dict[str, Any]], node_id: str) -> List[Dict[str, Any]]:
    out: List[Dict[str, Any]] = []
    cur = node_id
    seen = set()
    while cur and cur in nodes and cur not in seen:
        seen.add(cur)
        n = nodes[cur]
        out.append(n)
        cur = n.get("parent_id", "")
    out.reverse()
    return out


def build_prompt(nodes: Dict[str, Dict[str, Any]], node: Dict[str, Any]) -> str:
    """Conversational prompt ending right before the target assistant node."""
    parent = node.get("parent_id", "")
    chain = path_to_root(nodes, parent) if parent else []
    parts: List[str] = []
    for n in chain:
        role = n.get("role")
        content = n.get("content", "")
        if role == "user":
            parts.append(f"### User:\n{content}\n")
        elif role == "assistant":
            parts.append(f"### Assistant:\n{content}\n")
            feedback = n.get("feedback")
            if feedback:
                parts.append(f"### Test feedback:\n{feedback}\n")
    parts.append("### Assistant:\n")
    return "\n".join(parts)


class WeightedSFTDataset(Dataset):
    def __init__(self, rows: List[Dict[str, Any]]):
        self.rows = rows

    def __len__(self) -> int:
        return len(self.rows)

    def __getitem__(self, idx: int) -> Dict[str, Any]:
        return self.rows[idx]


class Collator:
    def __init__(self, tokenizer, max_length: int):
        self.tokenizer = tokenizer
        self.max_length = max_length

    def __call__(self, features: List[Dict[str, Any]]) -> Dict[str, torch.Tensor]:
        input_ids: List[List[int]] = []
        labels: List[List[int]] = []
        weights: List[float] = []
        for f in features:
            p_ids = self.tokenizer(f["prompt"], add_special_tokens=False)["input_ids"]
            c_ids = self.tokenizer(f["completion"], add_special_tokens=False)["input_ids"]
            ids = p_ids + c_ids + [self.tokenizer.eos_token_id]
            lab = [-100] * len(p_ids) + c_ids + [self.tokenizer.eos_token_id]
            if len(ids) > self.max_length:
                ids = ids[-self.max_length:]
                lab = lab[-self.max_length:]
            input_ids.append(ids)
            labels.append(lab)
            weights.append(f["weight"])
        maxlen = max(len(x) for x in input_ids)
        pad = self.tokenizer.pad_token_id or self.tokenizer.eos_token_id
        padded_ids, padded_labels, attn = [], [], []
        for ids, lab in zip(input_ids, labels):
            diff = maxlen - len(ids)
            padded_ids.append(ids + [pad] * diff)
            padded_labels.append(lab + [-100] * diff)
            attn.append([1] * len(ids) + [0] * diff)
        return {
            "input_ids": torch.tensor(padded_ids, dtype=torch.long),
            "labels": torch.tensor(padded_labels, dtype=torch.long),
            "attention_mask": torch.tensor(attn, dtype=torch.long),
            "weight": torch.tensor(weights, dtype=torch.float),
        }


class WeightedTrainer(Trainer):
    def __init__(self, *args, mean_weight: float = 1.0, **kwargs):
        super().__init__(*args, **kwargs)
        self.mean_weight = max(float(mean_weight), 1e-6)

    def compute_loss(self, model, inputs, return_outputs=False, num_items_in_batch=None):
        weights = inputs.pop("weight")
        labels = inputs["labels"]
        outputs = model(**inputs)
        logits = outputs.logits[:, :-1, :]
        shift_labels = labels[:, 1:]
        loss = F.cross_entropy(
            logits.reshape(-1, logits.size(-1)),
            shift_labels.reshape(-1),
            reduction="none",
            ignore_index=-100,
        ).view(shift_labels.shape)
        mask = (shift_labels != -100).float()
        per_seq = (loss * mask).sum(-1) / mask.sum(-1).clamp(min=1)
        # Normalize by dataset-global mean_weight (NOT micro-batch weights.sum()),
        # otherwise per_device_train_batch_size=1 cancels every weight to 1.0.
        total = (per_seq * (weights.to(per_seq.device) / self.mean_weight)).mean()
        return (total, outputs) if return_outputs else total


def load_heldout(limit: int) -> List[Dict[str, str]]:
    # Stage 1 used the FIRST 100 tasks of the mbpp test split. Skip those so
    # evaluation is genuinely held-out (no train/eval leakage).
    from datasets import load_dataset
    ds = load_dataset("google-research-datasets/mbpp", "sanitized", split="test")
    out = []
    for r in ds.select(range(100, min(len(ds), 100 + limit))):
        if len(out) >= limit:
            break
        out.append({
            "task_id": str(r["task_id"]),
            "prompt": r["prompt"],
            "tests": "\n".join(r["test_list"]),
            "expected_fn": _expected_fn("\n".join(r["test_list"])) or "",
        })
    return out


def _expected_fn(tests: str) -> str:
    """mbpp test_list uses the reference function name; inject it into the prompt."""
    m = re.search(r"assert\s+(\w+)\s*\(", tests)
    return m.group(1) if m else ""


def evaluate(model, tokenizer, tasks: List[Dict[str, str]], max_new_tokens: int = 256) -> Dict[str, Any]:
    model.eval()
    passed = 0
    total_tokens = 0
    for t in tasks:
        prompt = (
            f"### User:\n{t['prompt']}\n"
            f"Implement a Python function named `{t.get('expected_fn', '')}`. "
            "Respond with a single ```python``` code block.\n"
            "### Assistant:\n"
        )
        enc = tokenizer(prompt, return_tensors="pt").to(model.device)
        with torch.no_grad():
            out = model.generate(
                **enc,
                max_new_tokens=max_new_tokens,
                do_sample=False,
                pad_token_id=tokenizer.pad_token_id or tokenizer.eos_token_id,
            )
        text = tokenizer.decode(out[0][enc["input_ids"].shape[1]:], skip_special_tokens=True)
        total_tokens += out.shape[1] - enc["input_ids"].shape[1]
        if run_python_tests(extract_python_code(text), t["tests"]):
            passed += 1
    return {"pass_at_1": passed / max(1, len(tasks)), "passed": passed, "total": len(tasks), "gen_tokens": total_tokens}


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--dag-jsonl", required=True, help="relay_dag_dedup.jsonl (frozen node set)")
    ap.add_argument("--variant", choices=["flat", "treerl", "relay", "relay_pos"], required=True)
    ap.add_argument("--model", default="Qwen/Qwen2.5-3B-Instruct")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--epochs", type=float, default=1.0)
    ap.add_argument("--lr", type=float, default=1e-4)
    ap.add_argument("--max-steps", type=int, default=-1)
    ap.add_argument("--eval-tasks", type=int, default=50)
    ap.add_argument("--max-length", type=int, default=1024)
    ap.add_argument("--seed", type=int, default=42)
    ap.add_argument("--progress-every", type=int, default=20)
    args = ap.parse_args()

    random.seed(args.seed)
    torch.manual_seed(args.seed)

    nodes = load_nodes(Path(args.dag_jsonl))
    rows: List[Dict[str, Any]] = []
    for nid, n in nodes.items():
        if n.get("role") != "assistant" or not n.get("content"):
            continue
        lc = int(n.get("leaf_count", 1) or 1)
        if args.variant == "flat":
            w = float(lc)
        elif args.variant == "treerl":
            w = float(n.get("norm_reward", 0.0) or 0.0)
        elif args.variant == "relay_pos":
            # Same 69 positive nodes as treerl, but UNIFORM weight (no sqrt-norm).
            w = 1.0 if float(n.get("norm_reward", 0.0) or 0.0) > 0 else 0.0
        else:
            w = 1.0
        if w <= 0:
            continue
        rows.append({
            "prompt": build_prompt(nodes, n),
            "completion": n["content"],
            "weight": w,
        })
    print(f"[{args.variant}] training rows={len(rows)} total_weight={sum(r['weight'] for r in rows):.1f}", flush=True)

    tokenizer = AutoTokenizer.from_pretrained(args.model)
    if tokenizer.pad_token_id is None:
        tokenizer.pad_token = tokenizer.eos_token
    model = AutoModelForCausalLM.from_pretrained(
        args.model, torch_dtype=torch.bfloat16, device_map="auto"
    )
    model = get_peft_model(
        model,
        LoraConfig(
            r=16,
            lora_alpha=32,
            lora_dropout=0.05,
            bias="none",
            task_type="CAUSAL_LM",
            target_modules=["q_proj", "v_proj"],
        ),
    )
    if hasattr(model, "enable_input_require_grads"):
        model.enable_input_require_grads()
    model.print_trainable_parameters()

    targs = TrainingArguments(
        output_dir=args.out_dir,
        num_train_epochs=args.epochs,
        max_steps=args.max_steps,
        per_device_train_batch_size=1,
        gradient_accumulation_steps=8,
        learning_rate=args.lr,
        logging_steps=args.progress_every,
        save_strategy="no",
        report_to=[],
        seed=args.seed,
        bf16=True,
        gradient_checkpointing=True,
        gradient_checkpointing_kwargs={"use_reentrant": False},
        remove_unused_columns=False,
    )
    mean_weight = (sum(r["weight"] for r in rows) / max(1, len(rows))) if rows else 1.0
    print(f"[{args.variant}] global mean_weight={mean_weight:.4f}", flush=True)
    trainer = WeightedTrainer(
        model=model,
        args=targs,
        train_dataset=WeightedSFTDataset(rows),
        data_collator=Collator(tokenizer, args.max_length),
        mean_weight=mean_weight,
    )
    t0 = time.perf_counter()
    trainer.train()
    train_s = time.perf_counter() - t0

    heldout = load_heldout(args.eval_tasks)
    metrics = evaluate(model, tokenizer, heldout)
    metrics.update({
        "variant": args.variant,
        "model": args.model,
        "seed": args.seed,
        "train_rows": len(rows),
        "train_seconds": round(train_s, 1),
        "lr": args.lr,
        "epochs": args.epochs,
    })
    out = Path(args.out_dir)
    out.mkdir(parents=True, exist_ok=True)
    (out / "metrics.json").write_text(json.dumps(metrics, indent=2), encoding="utf-8")
    print(json.dumps(metrics, indent=2), flush=True)


if __name__ == "__main__":
    main()
