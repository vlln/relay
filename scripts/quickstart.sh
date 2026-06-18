#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
relay_home="$(mktemp -d)"

mkdir -p "$relay_home/agents" "$relay_home/provider-gateway"
cp -R "$repo_root/agents/." "$relay_home/agents/"

cat >"$relay_home/provider-gateway/config.json" <<'JSON'
{
  "models": {
    "reasoning-large": {
      "routes": [{"channel": "fake", "providerModel": "fake-model"}]
    }
  },
  "channels": {
    "fake": {"driver": "fake"}
  }
}
JSON

cat >"$relay_home/config.json" <<JSON
{
  "providerGateway": {
    "type": "stdio",
    "command": "$repo_root/provider-gateway/relay-provider-gateway",
    "args": ["serve", "--stdio", "--config", "$relay_home/provider-gateway/config.json"],
    "timeoutSec": 30
  }
}
JSON

printf 'Using temporary RELAY_HOME=%s\n' "$relay_home" >&2
RELAY_HOME="$relay_home" "$repo_root/relay" --kernel "$repo_root/relay-kernel" --agent base --mode print "hello relay"
