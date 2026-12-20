#!/usr/bin/env python3
"""Fetch a compact sample of real SWE-agent trajectories for offline trace/compact stress testing."""
import argparse
import json
import urllib.request

UA = "Mozilla/5.0 (compatible; Google-Agent; +https://developers.google.com/crawling/docs/crawlers-fetchers/google-agent)"


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--offset", type=int, default=0)
    ap.add_argument("--limit", type=int, default=25)
    ap.add_argument("--out", default="/tmp/swe_agent_sample.jsonl")
    args = ap.parse_args()

    url = (
        "https://datasets-server.huggingface.co/rows"
        f"?dataset=nebius%2FSWE-agent-trajectories&config=default&split=train"
        f"&offset={args.offset}&length={args.limit}"
    )
    req = urllib.request.Request(url, headers={"User-Agent": UA})
    with urllib.request.urlopen(req, timeout=30) as resp:
        rows = json.loads(resp.read().decode("utf-8")).get("rows", [])

    with open(args.out, "w", encoding="utf-8") as f:
        for r in rows:
            row = r.get("row", {})
            traj = row.get("trajectory", "[]")
            if isinstance(traj, str):
                traj = json.loads(traj)
            f.write(json.dumps({
                "instance_id": row.get("instance_id"),
                "model_name": row.get("model_name"),
                "target": row.get("target"),
                "exit_status": row.get("exit_status"),
                "trajectory": traj,
                "eval_logs": row.get("eval_logs", ""),
            }, ensure_ascii=False) + "\n")
    print(f"wrote {len(rows)} trajectories to {args.out}")


if __name__ == "__main__":
    main()
