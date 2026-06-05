#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE_TAG="${IMAGE_TAG:-relay-provider-gateway:local}"
SKIP_BUILD="${SKIP_BUILD:-0}"

if [ "$SKIP_BUILD" = "1" ]; then
  if ! docker image inspect "$IMAGE_TAG" >/dev/null 2>&1; then
    printf 'image %s does not exist; unset SKIP_BUILD or build it first\n' "$IMAGE_TAG" >&2
    exit 1
  fi
else
  docker build -t "$IMAGE_TAG" -f Dockerfile .
fi

config_file="$(mktemp)"
trap 'rm -f "$config_file"' EXIT
chmod 0644 "$config_file"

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

output="$(docker run --rm -v "$config_file:/config.json:ro" "$IMAGE_TAG" validate-config --config /config.json)"
if [ "$output" != "ok" ]; then
  printf 'unexpected relay-provider-gateway output:\n%s\n' "$output" >&2
  exit 1
fi

printf 'verified relay provider gateway image %s\n' "$IMAGE_TAG"
