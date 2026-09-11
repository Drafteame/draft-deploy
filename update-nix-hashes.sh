#!/usr/bin/env bash
#
# update-nix-hashes.sh <version>
#
# Points flake.nix at <version> and recomputes the Go vendorHash by letting
# `nix build` fail once with the expected hash. Run by the release workflow
# right before `cz bump`, so the tagged commit ships a buildable flake.
set -euo pipefail

log() { echo "[$(date '+%H:%M:%S')] $*"; }

if [ $# -ne 1 ]; then
  echo "usage: $0 <new-version>" >&2
  exit 1
fi

NEW_VERSION="$1"
FLAKE="flake.nix"

cp "$FLAKE" "$FLAKE.bak"

# Any failure after this point (hash extraction, verification build) must leave
# flake.nix exactly as it was found, instead of half updated.
restore_on_failure() {
  status=$?
  if [ "$status" -ne 0 ] && [ -f "$FLAKE.bak" ]; then
    mv -f "$FLAKE.bak" "$FLAKE"
    git add "$FLAKE" || true
    log "failed with status $status; restored the original $FLAKE"
  fi
  rm -f "$FLAKE.bak"
}
trap restore_on_failure EXIT

log "setting draftDeployVersion = $NEW_VERSION"
perl -pi -e "s/draftDeployVersion = \".*\"/draftDeployVersion = \"$NEW_VERSION\"/" "$FLAKE"

log "clearing vendorHash so nix reports the expected one"
perl -pi -e 's/vendorHash = ".*"/vendorHash = ""/' "$FLAKE"

# nix must see the modified flake: flakes in a git repo only read tracked files.
git add "$FLAKE"

log "running nix build to obtain the vendor hash"
BUILD_OUTPUT="$(nix build --no-link 2>&1 || true)"
NEW_HASH="$(printf '%s\n' "$BUILD_OUTPUT" | grep -oE 'got:[[:space:]]+sha256-[A-Za-z0-9+/=]+' | head -1 | awk '{print $2}')"

if [ -z "$NEW_HASH" ]; then
  echo "could not extract the vendor hash from nix build output:" >&2
  printf '%s\n' "$BUILD_OUTPUT" | tail -20 >&2
  exit 1
fi

log "vendorHash = $NEW_HASH"
perl -pi -e "s#vendorHash = \"\"#vendorHash = \"$NEW_HASH\"#" "$FLAKE"
git add "$FLAKE"

log "verifying the package builds with the new hash"
nix build --no-link

log "flake.nix updated: version $NEW_VERSION, vendorHash $NEW_HASH"
