#!/usr/bin/env bash
# Refuses a release version that is not the next patch, minor or major of the latest v* tag on the remote:
# no release reuses a tag, skips ahead, or goes back.
#
# usage: VERSION=1.2.3 scripts/check-release-version.sh

set -euo pipefail

VERSION="${VERSION:?VERSION must be set, e.g. VERSION=1.2.3 scripts/check-release-version.sh}"
REPO_URL="${REPO_URL:-https://github.com/${GITHUB_REPOSITORY:-podcd/podcd}.git}"

[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "release version $VERSION is not x.y.z" >&2; exit 1; }

last="$(git ls-remote --tags --refs "$REPO_URL" 'v*' | sed -n 's|.*refs/tags/v||p' |
  grep -E '^[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n1 || true)"
[[ -n "$last" ]] || { echo "no v* release tag at $REPO_URL" >&2; exit 1; }

IFS=. read -r major minor patch <<<"$last"
case "$VERSION" in
  "$major.$minor.$((patch + 1))" | "$major.$((minor + 1)).0" | "$((major + 1)).0.0") ;;
  *) echo "release version $VERSION does not follow the latest release v$last" >&2; exit 1 ;;
esac
