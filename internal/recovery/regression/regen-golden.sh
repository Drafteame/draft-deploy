#!/usr/bin/env bash
# Regenerates testdata/golden from a commit of origin/main.
#
#   internal/recovery/regression/regen-golden.sh <main-sha>
#
# It checks <main-sha> out in a throwaway detached worktree, copies in ONLY the
# harness and the Lambda fake (lambda.go, lambda_policy.go, validate.go, invoke.go, doc.go) as untracked files, runs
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

# The harness and the Lambda fake only. go.mod/go.sum are main's own, untouched:
# the golden must be "main's code with main's AWS SDK", so a wire change caused by
# an SDK bump in the branch shows up as a diff instead of being baked in.
fakes_src="$root/internal/recovery/testkit/fakes"
fake_files=(lambda.go lambda_policy.go validate.go invoke.go doc.go)
for f in "${fake_files[@]}"; do
  if grep -n 'Drafteame/draft-deploy' "$fakes_src/$f" >/dev/null; then
    echo "refusing: fakes/$f imports packages of this repo; it cannot run on a main worktree unchanged" >&2
    exit 1
  fi
done
mkdir -p "$wt/internal/recovery/regression" "$wt/internal/recovery/testkit/fakes"
cp "$here"/doc.go "$here"/harness_test.go "$here"/scenarios_test.go "$here"/scenarios_more_test.go "$here"/regression_test.go "$wt/internal/recovery/regression/"
for f in "${fake_files[@]}"; do cp "$fakes_src/$f" "$wt/internal/recovery/testkit/fakes/"; done

(cd "$wt" && REG1_GOLDEN_OUT="$out" go test -tags=regression -count=1 ./internal/recovery/regression/ -run 'TestNoFlagsDeployMatchesMain')

dest="$here/testdata/golden"
rm -rf "$dest"; mkdir -p "$dest"
cp "$out"/*.json "$dest/"
echo "$sha" > "$dest/MAIN_SHA"
echo "golden regenerated from origin/main $sha into $dest"
