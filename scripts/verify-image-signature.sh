#!/usr/bin/env bash
set -euo pipefail

IMAGE_REF="${IMAGE_REF:-}"
SIGNING_REPOSITORY="${SIGNING_REPOSITORY:-}"
SIGNING_WORKFLOW="${SIGNING_WORKFLOW:-release-image.yml}"
COSIGN_BIN="${COSIGN_BIN:-cosign}"
OIDC_ISSUER="${OIDC_ISSUER:-https://token.actions.githubusercontent.com}"

usage() {
  cat >&2 <<'EOF'
usage:
  IMAGE_REF=ghcr.io/<owner>/relay-go:<tag> \
  SIGNING_REPOSITORY=<owner>/relay-go \
  ./scripts/verify-image-signature.sh

optional:
  SIGNING_WORKFLOW=release-image.yml
  COSIGN_BIN=cosign
  OIDC_ISSUER=https://token.actions.githubusercontent.com
EOF
}

if [[ -z "$IMAGE_REF" || -z "$SIGNING_REPOSITORY" ]]; then
  usage
  exit 2
fi

if ! command -v "$COSIGN_BIN" >/dev/null 2>&1; then
  printf 'cosign not found; install cosign before verifying image signatures\n' >&2
  exit 127
fi

identity_regexp="^https://github.com/${SIGNING_REPOSITORY}/.github/workflows/${SIGNING_WORKFLOW}@.*$"

"$COSIGN_BIN" verify \
  --certificate-identity-regexp "$identity_regexp" \
  --certificate-oidc-issuer "$OIDC_ISSUER" \
  "$IMAGE_REF" >/dev/null

printf 'verified image signature: %s\n' "$IMAGE_REF"
