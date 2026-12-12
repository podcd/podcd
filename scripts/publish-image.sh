#!/usr/bin/env bash
# Build and push the multi-arch release image.

# usage: VERSION=1.2.3 scripts/publish-image.sh

set -euo pipefail

VERSION="${VERSION:?VERSION must be set, e.g. VERSION=1.2.3 scripts/publish-image.sh}"
IMAGE="${IMAGE:-ghcr.io/podcd/podcd}"

META="$(mktemp)"
trap 'rm -f "$META"' EXIT

docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --build-arg VERSION="$VERSION" \
  -f Containerfile \
  -t "$IMAGE:$VERSION" \
  -t "$IMAGE:latest" \
  --metadata-file "$META" \
  --push \
  .

DIGEST="$(jq -r '."containerimage.digest"' "$META")"
[[ "$DIGEST" == sha256:* ]] || { echo "no image digest in the build metadata" >&2; exit 1; }
echo "pushed $IMAGE:$VERSION and $IMAGE:latest at $DIGEST"
# The release workflow attests this digest.
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  echo "digest=$DIGEST" >> "$GITHUB_OUTPUT"
fi
