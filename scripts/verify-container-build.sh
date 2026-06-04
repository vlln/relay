#!/usr/bin/env bash
set -euo pipefail

IMAGE_TAG="${IMAGE_TAG:-relay-go:local}"

docker build -t "$IMAGE_TAG" .

set +e
output="$(docker run --rm "$IMAGE_TAG" --agent missing -p "hello" 2>&1)"
status=$?
set -e

if [ "$status" -eq 0 ]; then
  printf 'expected relay-kernel to fail without an agent profile\n' >&2
  exit 1
fi

case "$output" in
  *"failed to load agent profile"* | *"--agent is required"*)
    ;;
  *)
    printf 'unexpected relay-kernel output:\n%s\n' "$output" >&2
    exit 1
    ;;
esac

printf 'verified relay kernel image %s\n' "$IMAGE_TAG"
