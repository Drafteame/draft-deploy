#!/usr/bin/env bash
# Regenerates testdata/golden from a commit of origin/main.
#
#   internal/recovery/regression/regen-golden.sh <main-sha>
#
# It checks <main-sha> out in a throwaway detached worktree, copies in ONLY the
# harness and what it needs (the B1 fakes, the awsapi contract they implement,
# go.mod/go.sum so the AWS SDK modules resolve) as untracked/modified files, runs
# the harness in write mode, copies the JSON back here and records the SHA.
# Nothing is committed or pushed from the throwaway worktree, which is removed.
set -euo pipefail

sha_in="${1:?usage: regen-golden.sh <main-sha>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"
sha="$(git -C "$root" rev-parse --verify "${sha_in}^{commit}")"

if ! git -C "$root" merge-base --is-ancestor "$sha" origin/main; then
  echo "refusing: $sha is not an ancestor of origin/main (run git fetch origin?)" >&2
  exit 1
fi

tmp="$(mktemp -d)"
wt="$tmp/main-golden"          # absolute path, outside every checkout
out="$tmp/golden"
cleanup() { git -C "$root" worktree remove --force "$wt" >/dev/null 2>&1 || true; rm -rf "$tmp"; }
trap cleanup EXIT

git -C "$root" worktree add --detach "$wt" "$sha" >/dev/null

mkdir -p "$wt/internal/recovery/regression" "$wt/internal/recovery/testkit/fakes" "$wt/internal/recovery/awsapi"
cp "$here"/doc.go "$here"/harness_test.go "$here"/scenarios_test.go "$here"/regression_test.go "$wt/internal/recovery/regression/"
cp "$root"/internal/recovery/awsapi/awsapi.go "$wt/internal/recovery/awsapi/"
for f in "$root"/internal/recovery/testkit/fakes/*.go; do
  case "$f" in *_test.go) ;; *) cp "$f" "$wt/internal/recovery/testkit/fakes/" ;; esac
done
cp "$root/go.mod" "$root/go.sum" "$wt/"

(cd "$wt" && REG1_GOLDEN_OUT="$out" go test -count=1 ./internal/recovery/regression/ -run 'TestNoFlagsDeployMatchesMain')

dest="$here/testdata/golden"
rm -rf "$dest"; mkdir -p "$dest"
cp "$out"/*.json "$dest/"
echo "$sha" > "$dest/MAIN_SHA"
echo "golden regenerated from origin/main $sha into $dest"
