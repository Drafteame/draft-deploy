#!/usr/bin/env bash
#
# update-nix-hashes.sh <version> [release-dir]
#
# Points flake.nix at the GitHub release for <version> and records the SRI hash
# of the prebuilt archive for each supported OS/architecture.
#
# By default the release checksums and archives are downloaded from GitHub.
# Pass release-dir to use files that are already downloaded (it must contain
# checksums.txt and the four draft-deploy_<os>_<arch>_<version>.tar.gz files).
set -euo pipefail

log() { echo "[$(date '+%H:%M:%S')] $*"; }

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
  echo "usage: $0 <new-version> [release-dir]" >&2
  exit 1
fi

NEW_VERSION="$1"
RELEASE_DIR_ARG="${2:-}"

case "$NEW_VERSION" in
  ''|*[!0-9A-Za-z.+-]*)
    echo "invalid version: $NEW_VERSION" >&2
    exit 1
    ;;
esac

for cmd in awk curl nix perl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "required command not found: $cmd" >&2
    exit 1
  fi
done

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FLAKE="$ROOT/flake.nix"

if [ ! -f "$FLAKE" ]; then
  echo "flake.nix not found at $FLAKE" >&2
  exit 1
fi

PLATFORMS=(
  "aarch64-darwin darwin arm64"
  "x86_64-darwin darwin amd64"
  "aarch64-linux linux arm64"
  "x86_64-linux linux amd64"
)

TMP_DIR=""
RELEASE_DIR=""

if [ -n "$RELEASE_DIR_ARG" ]; then
  RELEASE_DIR="$RELEASE_DIR_ARG"
  if [ ! -d "$RELEASE_DIR" ]; then
    echo "release directory not found: $RELEASE_DIR" >&2
    exit 1
  fi
else
  TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/draft-deploy-hashes.XXXXXX")"
  RELEASE_DIR="$TMP_DIR"
  trap 'rm -rf "$TMP_DIR"' EXIT
  RELEASE_URL="https://github.com/Drafteame/draft-deploy/releases/download/v${NEW_VERSION}"

  log "downloading checksums for $NEW_VERSION"
  curl -fsSL --retry 3 --retry-delay 2 \
    "$RELEASE_URL/checksums.txt" \
    -o "$RELEASE_DIR/checksums.txt"

  for platform in "${PLATFORMS[@]}"; do
    read -r _ os arch <<<"$platform"
    asset="draft-deploy_${os}_${arch}_${NEW_VERSION}.tar.gz"
    log "downloading $asset"
    curl -fsSL --retry 3 --retry-delay 2 \
      "$RELEASE_URL/$asset" \
      -o "$RELEASE_DIR/$asset"
  done
fi

CHECKSUMS="$RELEASE_DIR/checksums.txt"
if [ ! -f "$CHECKSUMS" ]; then
  echo "checksums.txt not found in $RELEASE_DIR" >&2
  exit 1
fi

cp "$FLAKE" "$FLAKE.bak"

# Any failure after this point must leave flake.nix exactly as it was found,
# instead of half updated.
restore_on_failure() {
  status=$?
  if [ "$status" -ne 0 ] && [ -f "$FLAKE.bak" ]; then
    mv -f "$FLAKE.bak" "$FLAKE"
    git -C "$ROOT" add "$FLAKE" || true
    log "failed with status $status; restored the original $FLAKE"
  fi
  rm -f "$FLAKE.bak"
  if [ -n "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap restore_on_failure EXIT

log "setting draftDeployVersion = $NEW_VERSION"
NEW_VERSION="$NEW_VERSION" perl -pi -e 's/draftDeployVersion = "[^"]*"/draftDeployVersion = "$ENV{NEW_VERSION}"/' "$FLAKE"
if ! grep -F "draftDeployVersion = \"$NEW_VERSION\"" "$FLAKE" >/dev/null; then
  echo "could not update draftDeployVersion in $FLAKE" >&2
  exit 1
fi

for platform in "${PLATFORMS[@]}"; do
  read -r system os arch <<<"$platform"
  asset="draft-deploy_${os}_${arch}_${NEW_VERSION}.tar.gz"

  if [ ! -f "$RELEASE_DIR/$asset" ]; then
    echo "release archive not found: $RELEASE_DIR/$asset" >&2
    exit 1
  fi

  # Verify the downloaded archive against the release checksum before using
  # that checksum as the fixed-output hash in Nix.
  checksum_line="$(awk -v asset="$asset" '$2 == asset { print $1 "  " $2 }' "$CHECKSUMS")"
  if [ -z "$checksum_line" ]; then
    echo "no checksum for $asset in $CHECKSUMS" >&2
    exit 1
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s\n' "$checksum_line" | (cd "$RELEASE_DIR" && sha256sum -c -)
  elif command -v shasum >/dev/null 2>&1; then
    printf '%s\n' "$checksum_line" | (cd "$RELEASE_DIR" && shasum -a 256 -c -)
  else
    echo "neither sha256sum nor shasum is available" >&2
    exit 1
  fi

  hex="$(printf '%s\n' "$checksum_line" | awk '{print $1}')"
  hash="$(nix hash convert --hash-algo sha256 --to sri "$hex")"

  log "$system ($os/$arch): $hash"
  export SYSTEM="$system" HASH="$hash" FLAKE
  perl -0pi -e 's{("\Q$ENV{SYSTEM}\E"\s*=\s*\{\s*suffix\s*=\s*"[^"]+";\s*hash\s*=\s*")[^"]*("\s*;\s*\};?)}{$1 . $ENV{HASH} . $2}e or die "could not update the $ENV{SYSTEM} hash in $ENV{FLAKE}\n"' "$FLAKE"
done

# nix must see the modified flake before building/evaluating it.
git -C "$ROOT" add "$FLAKE"

log "evaluating all supported packages"
for platform in "${PLATFORMS[@]}"; do
  read -r system _ _ <<<"$platform"
  nix eval --raw "$ROOT#packages.$system.default.outPath" >/dev/null
done

log "verifying the package builds on this system"
(cd "$ROOT" && nix build --no-link)

log "flake.nix updated: version $NEW_VERSION with per-platform binary hashes"