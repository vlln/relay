#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
relay_home="$(mktemp -d)"
server_log="$relay_home/fake-model.log"

mkdir -p "$relay_home/agents" "$relay_home/models"
cp -R "$repo_root/agents/." "$relay_home/agents/"

python3 - "$relay_home/fake-model.port" >"$server_log" 2>&1 <<'PY' &
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        length = int(self.headers.get("content-length", "0"))
        if length:
            self.rfile.read(length)
        if self.path != "/v1/responses":
            self.send_response(404)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.end_headers()
        events = [
            {"type": "response.created", "response": {"id": "resp_quickstart", "model": "fake-model"}},
            {"type": "response.output_text.delta", "delta": "You said: hello relay"},
            {"type": "response.completed", "response": {"id": "resp_quickstart", "model": "fake-model", "status": "completed", "usage": {"input_tokens": 1, "output_tokens": 5}}},
        ]
        for event in events:
            self.wfile.write(b"data: " + json.dumps(event).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")

    def log_message(self, format, *args):
        return

server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(sys.argv[1], "w") as f:
    f.write(str(server.server_port))
server.serve_forever()
PY
server_pid=$!
trap 'kill "$server_pid" >/dev/null 2>&1 || true' EXIT

for _ in $(seq 1 50); do
  if [[ -s "$relay_home/fake-model.port" ]]; then
    break
  fi
  sleep 0.1
done
if [[ ! -s "$relay_home/fake-model.port" ]]; then
  printf 'fake model server did not start; log follows:\n' >&2
  cat "$server_log" >&2 || true
  exit 1
fi
port="$(cat "$relay_home/fake-model.port")"

cat >"$relay_home/models/registry.json" <<JSON
{
  "models": {
    "reasoning-large": {
      "protocol": "openai-responses",
      "baseURL": "http://127.0.0.1:$port/v1",
      "model": "fake-model",
      "apiKeyEnv": "RELAY_QUICKSTART_API_KEY",
      "timeoutMs": 30000,
      "capabilities": {
        "tools": true,
        "reasoning": true,
        "vision": false,
        "promptCache": false
      },
      "limits": {
        "contextWindow": 128000,
        "maxOutputTokens": 4096
      }
    }
  }
}
JSON

printf 'Using temporary RELAY_HOME=%s\n' "$relay_home" >&2
RELAY_HOME="$relay_home" RELAY_QUICKSTART_API_KEY="quickstart" "$repo_root/relay" --agent base --mode print "hello relay"
