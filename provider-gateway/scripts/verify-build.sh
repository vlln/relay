#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

go test ./...
go vet ./...
go build -o relay-provider-gateway ./cmd/relay-provider-gateway

config_file="$(mktemp)"
trap 'rm -f "$config_file"' EXIT

cat >"$config_file" <<'JSON'
{
  "models": {
    "fake-model": {
      "routes": [
        {
          "channel": "fake"
        }
      ]
    }
  },
  "channels": {
    "fake": {
      "driver": "fake"
    }
  }
}
JSON

./relay-provider-gateway validate-config --config "$config_file" >/dev/null

printf 'verified relay-provider-gateway build\n'
