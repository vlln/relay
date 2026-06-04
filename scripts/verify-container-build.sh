#!/usr/bin/env bash
set -euo pipefail

IMAGE_TAG="${IMAGE_TAG:-relay-go:local}"
SKIP_BUILD="${SKIP_BUILD:-0}"

if [ "$SKIP_BUILD" = "1" ]; then
  if ! docker image inspect "$IMAGE_TAG" >/dev/null 2>&1; then
    printf 'image %s does not exist; unset SKIP_BUILD or build it first\n' "$IMAGE_TAG" >&2
    exit 1
  fi
else
  docker build -t "$IMAGE_TAG" .
fi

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
