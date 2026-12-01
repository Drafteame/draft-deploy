#!/usr/bin/env bash
# Mutation check for EXEC-SEAM (DEV-893): breaks internal/actions/deploy on purpose,
# one change at a time, and requires the Exec-level tests to fail for each. The
# source files are restored after every mutation (and on exit).
#
#   internal/recovery/regression/exec-mutations.sh
#
# Exit status 0 only if every mutation was caught.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"
dep="$root/internal/actions/deploy"
backup="$(mktemp -d)"
cp "$dep/deploy.go" "$dep/function.go" "$backup/"
restore() { cp "$backup/deploy.go" "$backup/function.go" "$dep/"; }
trap 'restore; rm -rf "$backup"' EXIT

# mutate <file> <python-expression transforming s>
mutate() {
  python3 - "$dep/$1" "$2" <<'PY'
import sys
path, expr = sys.argv[1], sys.argv[2]
s = open(path).read()
ns = {"s": s}
ns["ns"] = ns
exec(expr, ns)
if ns["s"] == s:
    sys.exit("mutation did not change the file: " + expr)
open(path, "w").write(ns["s"])
PY
}

failed=0
check() { # check <name> <file> <expr>   (EXEC_MUTATION_FILTER=text runs only matching names)
  [[ -n "${EXEC_MUTATION_FILTER:-}" && "$1" != *"$EXEC_MUTATION_FILTER"* ]] && return
  restore
  if ! mutate "$2" "$3"; then echo "ERROR  $1: could not apply"; failed=1; return; fi
  if (cd "$root" && go test -tags=regression -count=1 ./internal/recovery/regression/ ./internal/actions/deploy -run 'TestNoFlagsExecMatchesMain|TestNoFlagsExecCreatesNoRecoveryClients|TestDefaultDepsAreTheProductionFunctions' >/dev/null 2>&1); then
    echo "SURVIVED  $1"; failed=1
  else
    echo "caught    $1"
  fi
}

check "default: rollout strategy gradual -> direct" deploy.go 'ns["s"]=s.replace("return deployer.RolloutStrategyGradual","return deployer.RolloutStrategyDirect")'
check "default: error-rate threshold 0.0075 -> 0.02 in the policy Exec builds" deploy.go 'ns["s"]=s.replace("policy := deployer.DefaultRolloutConfig()\n","policy := deployer.DefaultRolloutConfig()\n\tpolicy.ErrorRateThreshold = 0.02\n")'
check "default: rollout steps 10,50,100 -> 25,100" deploy.go 'ns["s"]=s.replace("policy := deployer.DefaultRolloutConfig()\n","policy := deployer.DefaultRolloutConfig()\n\tpolicy.Steps = []int{25, 100}\n")'
check "production dependency: DefaultDeps BuildAppConfig is a no-op" deploy.go 'ns["s"]=s.replace("BuildAppConfig:    build.AppConfig,","BuildAppConfig:    func(context.Context, string, string, string) error { return nil },")'
check "reorder: app config built before the role check" deploy.go '
a = s.index("\tfor _, key := range funcs {\n\t\tdesired, resolveErr")
b = s.index("\tpolicy, err := buildRolloutPolicy(opts)")
c = s.index("\tlog.Info(\"Building app config...\")")
d = s.index("\td := deployer.New(cfg)")
ns["s"] = s[:a] + s[c:d] + s[a:b] + s[b:c] + s[d:]'
check "skip: the role compatibility preflight" deploy.go 'ns["s"]=s.replace("for _, key := range funcs {\n\t\tdesired, resolveErr","for _, key := range funcs[:0] {\n\t\tdesired, resolveErr")'
check "skip: SSM/app-config step arguments (stage passed wrong to BuildAppConfig)" deploy.go 'ns["s"]=s.replace("deps.BuildAppConfig(ctx, serviceDir, opts.Stage, accountID)","deps.BuildAppConfig(ctx, serviceDir, \"prod\", accountID)")'
check "params: KeepVersions + 1" function.go 'ns["s"]=s.replace("KeepVersions:           opts.KeepVersions,","KeepVersions:           opts.KeepVersions + 1,")'
check "params: Timeout + 1" function.go 'ns["s"]=s.replace("Timeout:                resolved.Timeout,","Timeout:                resolved.Timeout + 1,")'
check "params: Tags dropped" function.go 'ns["s"]=s.replace("Tags:                   svcCfg.Tags,","Tags:                   nil,")'
check "params: architecture of the build (goarch ignored)" function.go 'ns["s"]=s.replace("deps.NewBuilder(sourceDir, resolved.BuildTags, goarch)","deps.NewBuilder(sourceDir, resolved.BuildTags, \"amd64\")")'
check "params: HealthEnabled forced true" function.go 'ns["s"]=s.replace("HealthEnabled:          healthEnabled,","HealthEnabled:          true,")'

restore
exit $failed
