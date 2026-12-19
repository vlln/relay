#!/usr/bin/env python3
"""Verify wire-level parity between relay's pi profile and @mariozechner/pi-coding-agent.

Usage:
  python3 examples/profiles/pi/verify_parity.py \
    --relay ./relay \
    --node ../.bench-env/node/bin/node \
    --pi-pkg ../.bench-env/pi/node_modules/@mariozechner/pi-coding-agent
"""

import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


PI_EXTRACT_JS = r"""
import { pathToFileURL } from "node:url";
import path from "node:path";

const piPkg = process.argv[1];
const cwd = process.argv[2];
const load = (rel) => import(pathToFileURL(path.join(piPkg, rel)).href);

const { buildSystemPrompt } = await load("dist/core/system-prompt.js");
const { getDocsPath, getExamplesPath, getReadmePath } = await load("dist/config.js");
const { createReadToolDefinition } = await load("dist/core/tools/read.js");
const { createBashToolDefinition } = await load("dist/core/tools/bash.js");
const { createEditToolDefinition } = await load("dist/core/tools/edit.js");
const { createWriteToolDefinition } = await load("dist/core/tools/write.js");

const defs = [
  createReadToolDefinition(cwd),
  createBashToolDefinition(cwd),
  createEditToolDefinition(cwd),
  createWriteToolDefinition(cwd),
];
const toolSnippets = Object.fromEntries(
  defs.filter((d) => d.promptSnippet).map((d) => [d.name, d.promptSnippet]),
);
const promptGuidelines = defs.flatMap((d) => d.promptGuidelines ?? []);
const prompt = buildSystemPrompt({
  cwd,
  selectedTools: defs.map((d) => d.name),
  toolSnippets,
  promptGuidelines,
});
const tools = defs.map((d) => ({
  name: d.name,
  description: d.description,
  parameters: d.parameters,
}));
const now = new Date();
const date = `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, "0")}-${String(now.getDate()).padStart(2, "0")}`;

console.log(JSON.stringify({
  prompt,
  tools,
  readmePath: getReadmePath(),
  docsPath: getDocsPath(),
  examplesPath: getExamplesPath(),
  date,
}));
"""


def canonical_json(obj) -> str:
    return json.dumps(obj, sort_keys=True, ensure_ascii=False, separators=(",", ":"))


def sha256_prefix(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()[:16]


def start_mock_openai(captured: dict) -> HTTPServer:
    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            body = self.rfile.read(length)
            captured["path"] = self.path
            captured["body"] = json.loads(body.decode("utf-8"))
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            chunks = [
                {
                    "id": "chatcmpl-parity",
                    "object": "chat.completion.chunk",
                    "choices": [{"index": 0, "delta": {"role": "assistant", "content": "ok"}, "finish_reason": None}],
                },
                {
                    "id": "chatcmpl-parity",
                    "object": "chat.completion.chunk",
                    "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                },
            ]
            for c in chunks:
                self.wfile.write(f"data: {json.dumps(c)}\n\n".encode("utf-8"))
            self.wfile.write(b"data: [DONE]\n\n")

        def log_message(self, *args):
            pass

    srv = HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def main() -> int:
    profile_dir = Path(__file__).resolve().parent
    repo_root = profile_dir.parents[2]

    parser = argparse.ArgumentParser(description="Verify wire-level parity with pi coding agent.")
    parser.add_argument("--relay", default=str(repo_root / "relay"), help="Path to relay binary")
    parser.add_argument("--node", default="node", help="Path to Node.js binary (>=22)")
    parser.add_argument(
        "--pi-pkg",
        required=True,
        help="Path to @mariozechner/pi-coding-agent package root",
    )
    args = parser.parse_args()

    pi_pkg = Path(args.pi_pkg).resolve()
    relay_bin = Path(args.relay).resolve()
    if not pi_pkg.is_dir():
        print(f"error: pi package directory not found: {pi_pkg}", file=sys.stderr)
        return 2
    if not relay_bin.is_file():
        print(f"error: relay binary not found: {relay_bin}", file=sys.stderr)
        return 2

    tmp = Path(tempfile.mkdtemp(prefix="relay-pi-parity-"))
    srv = None
    try:
        cwd_dir = tmp / "cwd"
        src_dir = tmp / "src"
        out_dir = tmp / "profile"
        sess_dir = tmp / "sess"
        cwd_dir.mkdir()
        src_dir.mkdir()

        pi_out = subprocess.check_output(
            [args.node, "--input-type=module", "-e", PI_EXTRACT_JS, str(pi_pkg), str(cwd_dir)],
            text=True,
        )
        pi_data = json.loads(pi_out)

        captured: dict = {}
        srv = start_mock_openai(captured)
        port = srv.server_address[1]

        manifest = json.loads((profile_dir / "manifest.json").read_text(encoding="utf-8"))
        manifest["provider"]["base_url"] = f"http://127.0.0.1:{port}/v1"
        (src_dir / "manifest.json").write_text(json.dumps(manifest, indent=2), encoding="utf-8")

        sys_md = (profile_dir / "system.md").read_text(encoding="utf-8")
        sys_md = (
            sys_md.replace("{{PI_README_PATH}}", pi_data["readmePath"])
            .replace("{{PI_DOCS_PATH}}", pi_data["docsPath"])
            .replace("{{PI_EXAMPLES_PATH}}", pi_data["examplesPath"])
            .replace("{{DATE}}", pi_data["date"])
            .replace("{{CWD}}", str(cwd_dir))
        )
        (src_dir / "system.md").write_text(sys_md, encoding="utf-8")

        build_out = subprocess.check_output(
            [str(relay_bin), "build", "--src", str(src_dir), "--out", str(out_dir)],
            text=True,
        ).strip()

        env = os.environ.copy()
        env["OPENAI_API_KEY"] = "dummy-key"
        subprocess.check_output(
            [str(relay_bin), "chat", "--profile", str(out_dir), "--session", str(sess_dir), "-p", "hi"],
            env=env,
            text=True,
            stderr=subprocess.STDOUT,
        )

        req = captured["body"]
        relay_sys = req["messages"][0]["content"]
        relay_tools = [t["function"] for t in req["tools"]]
        pi_sys = pi_data["prompt"]
        pi_tools = pi_data["tools"]

        sys_match = relay_sys == pi_sys
        tools_match = canonical_json(relay_tools) == canonical_json(pi_tools)

        print(f"build: {build_out}")
        print(f"endpoint: {captured['path']}")
        print(
            f"system: match={sys_match} len={len(relay_sys)}/{len(pi_sys)} "
            f"sha256={sha256_prefix(relay_sys)}/{sha256_prefix(pi_sys)}"
        )
        print(
            f"tools: match={tools_match} count={len(relay_tools)}/{len(pi_tools)} "
            f"names={[t['name'] for t in relay_tools]} "
            f"sha256={sha256_prefix(canonical_json(relay_tools))}/{sha256_prefix(canonical_json(pi_tools))}"
        )
        if not sys_match or not tools_match:
            return 1
        print("PARITY_OK")
        return 0
    finally:
        if srv is not None:
            srv.shutdown()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
