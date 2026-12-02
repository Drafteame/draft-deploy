#!/usr/bin/env bash
# Tests of docs/recovery/exit-to-serverless.sh: jq filters against the fixtures in tests/fixtures, the guards, and the
# refusals. A fake `aws` on PATH fails the test if the script ever reaches AWS. Run: bash docs/recovery/tests/exit-to-serverless_test.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$HERE/../exit-to-serverless.sh"
FX="$HERE/fixtures"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/exit-test.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/bin"
printf '#!/bin/sh\necho "aws called: $*" >> "%s/aws-calls.txt"\nexit 99\n' "$TMP" >"$TMP/bin/aws"
chmod +x "$TMP/bin/aws"
export PATH="$TMP/bin:$PATH"

PASS=0; FAILN=0
ok() { PASS=$((PASS + 1)); echo "ok   $1"; }
bad() { FAILN=$((FAILN + 1)); echo "FAIL $1"; }
check() { # check "name" command...   (passes when the command succeeds)
  local name="$1"; shift
  if "$@" >/dev/null 2>&1; then ok "$name"; else bad "$name"; fi
}
refuse() { # refuse "name" command... (passes when the command FAILS)
  local name="$1"; shift
  if "$@" >/dev/null 2>&1; then bad "$name"; else ok "$name"; fi
}

# shellcheck source=/dev/null
source "$SCRIPT"
# shellcheck disable=SC2034  # read by the sourced script
SERVICE=platform-test
# shellcheck disable=SC2034
STAGE=dev
# shellcheck disable=SC2034
REGION=us-east-2

# 1. inventory from raw AWS answers
build_inventory "$FX/raw" >"$TMP/inventory.json"
check "inventory: 2 functions, 2 live aliases" jq -e '(.functions|length)==2 and (.aliases|map(.version)|sort)==["4","7"]' "$TMP/inventory.json"
check "inventory: permission parsed from the policy string" jq -e '.permissions|length==1 and .[0].principal=="apigateway.amazonaws.com" and .[0].qualifier=="live" and .[0].sid=="HttpApiInvoke"' "$TMP/inventory.json"
check "inventory: only the service's event source mapping, with qualifier and queue" jq -e '.eventSourceMappings|length==1 and .[0].qualifier=="live" and .[0].queueName=="platform-test-trace-consumer-dev"' "$TMP/inventory.json"
check "inventory: api, integration function and route" jq -e '.api.id=="abc123" and .api.integrations[0].function=="platform-test-dev-tracehttp" and .api.integrations[0].qualifier=="live" and .api.routes[0].key=="GET /trace"' "$TMP/inventory.json"
check "inventory: bucket filtered by prefix, role and layer derived" jq -e '(.buckets|length)==1 and .roles[0].name=="PlatformTestLambdaRole-dev" and .layers[0].version=="3" and .queues[0].name=="platform-test-trace-consumer-dev"' "$TMP/inventory.json"

# 2. template (end to end, local only)
OUT="$TMP/out"
bash "$SCRIPT" template --service platform-test --dir "$OUT" --sls-template "$FX/sls-template.json" --inventory "$TMP/inventory.json" >"$TMP/template.log" 2>&1 || { cat "$TMP/template.log"; bad "template ran"; }
T="$OUT/import-template.json"; I="$OUT/resources-to-import.json"
check "template: no Version resources" jq -e '[.Resources[]|select(.Type=="AWS::Lambda::Version")]|length==0' "$T"
check "template: BucketPolicy dropped, Bucket kept" jq -e '(.Resources|has("ServerlessDeploymentBucketPolicy")|not) and (.Resources|has("ServerlessDeploymentBucket"))' "$T"
check "template: every resource has DeletionPolicy Retain" jq -e '[.Resources[]|.DeletionPolicy]|all(.=="Retain")' "$T"
check "template: alias FunctionVersion is the live literal" jq -e '.Resources.TracehttpLambdaAliasLive.Properties.FunctionVersion=="7" and .Resources.TraceconsumerLambdaAliasLive.Properties.FunctionVersion=="4"' "$T"
check "template: DependsOn on dropped resources removed, kept ones stay" jq -e '(.Resources.TracehttpLambdaFunction.DependsOn==["PlatformTestLambdaRole"]) and (.Resources.TraceconsumerLambdaFunction.DependsOn==["PlatformTestLambdaRole"])' "$T"
check "template: outputs on dropped resources removed" jq -e '(.Outputs|has("ServerlessDeploymentBucketName")) and (.Outputs|has("HttpApiUrl")) and (.Outputs|has("TracehttpLambdaFunctionQualifiedArn")|not)' "$T"
check "template: all 14 importable resources matched" jq -e 'length==14' "$I"
# shellcheck disable=SC2016  # the filter is jq, not shell
check "template: identifiers from the inventory" jq -e '
  (map({(.LogicalResourceId): .ResourceIdentifier})|add) as $m
  | $m.TracehttpLambdaFunction.FunctionName=="platform-test-dev-tracehttp"
  and ($m.TracehttpLambdaAliasLive.AliasArn|endswith(":function:platform-test-dev-tracehttp:live"))
  and $m.TraceconsumerEventSourceMappingSQS.Id=="uuid-1"
  and $m.HttpApiRouteGetTrace=={ApiId:"abc123",RouteId:"rt1"}
  and $m.HttpApiIntegrationTracehttp=={ApiId:"abc123",IntegrationId:"int1"}
  and $m.HttpApiStage=={ApiId:"abc123",StageName:"$default"}
  and $m.TracehttpLambdaPermissionHttpApi=={FunctionName:"platform-test-dev-tracehttp:live",Id:"HttpApiInvoke"}
  and $m.ServerlessDeploymentBucket.BucketName=="platform-test-dev-serverlessdeploymentbucket-abcd1234"
  and ($m.TraceConsumerQueue.QueueUrl|endswith("/platform-test-trace-consumer-dev"))' "$I"
check "template: the log group has no live twin (reported, not imported)" grep -q "AWS::Logs::LogGroup  TracehttpLogGroup  no live resource" "$OUT/template-report.txt"
check "template: a DependsOn on a dropped log group is cleaned, not reported as dangling" bash -c "! grep -q 'TracehttpLogGroup ->' '$OUT/template-report.txt'"
check "template: the invoke config and the other function's mapping are listed as live, not imported" grep -q "AWS::Lambda::EventInvokeConfig  platform-test-dev-tracehttp:live" "$OUT/template-report.txt"
check "template: timings file written" test -s "$OUT/timings.tsv"
refuse "template --strict fails when a resource is not matched" bash "$SCRIPT" template --service platform-test --dir "$TMP/strict" --sls-template "$FX/sls-template.json" --inventory "$TMP/inventory.json" --strict

# 3. dangling reference: no deployment bucket in the inventory
jq '.buckets=[]' "$TMP/inventory.json" >"$TMP/inventory-nobucket.json"
refuse "template fails on dangling references (functions point at a bucket that was not matched)" bash "$SCRIPT" template --service platform-test --dir "$TMP/dang" --sls-template "$FX/sls-template.json" --inventory "$TMP/inventory-nobucket.json"
check "template: the dangling resources are named in the report" grep -q "TracehttpLambdaFunction -> ServerlessDeploymentBucket" "$TMP/dang/template-report.txt"

# 4. change set check: every change must be an Import
check "changeset: all Import passes" jq -e '.ok' < <(run_jq jq_changeset_check -c --argjson expected 2 <"$FX/changeset-ok.json")
check "changeset: an Add fails" jq -e '.ok|not' < <(run_jq jq_changeset_check -c --argjson expected 2 <"$FX/changeset-bad.json")
check "changeset: names the offending change" jq -e '.notImport[0].action=="Add" and .notImport[0].logical=="B"' < <(run_jq jq_changeset_check -c --argjson expected 2 <"$FX/changeset-bad.json")
check "changeset: no changes fails" jq -e '.ok|not' < <(run_jq jq_changeset_check -c --argjson expected 2 <"$FX/changeset-empty.json")
check "changeset: a count different from resources-to-import fails" jq -e '.ok|not' < <(run_jq jq_changeset_check -c --argjson expected 3 <"$FX/changeset-ok.json")

# 5. identifier keys against get-template-summary
check "identifiers: matching keys pass" jq -e 'length==0' < <(run_jq jq_identifier_check -c -n --slurpfile summary "$FX/summary-ok.json" --slurpfile imp "$FX/imp-two.json")
check "identifiers: a different key set is reported" jq -e 'length==1 and .[0].logical=="B"' < <(run_jq jq_identifier_check -c -n --slurpfile summary "$FX/summary-bad.json" --slurpfile imp "$FX/imp-two.json")

# 6. guards (run in subshells; the fake aws must never be reached)
STAGE=dev ALLOW_STAGE="" check "guard: dev passes" guard_stage
refuse "guard: stage prod refused without anything" bash -c "source '$SCRIPT'; STAGE=prod; ALLOW_STAGE=''; guard_stage"
refuse "guard: stage prod refused with --allow-stage only" bash -c "unset EXIT_ALLOW_PROD; source '$SCRIPT'; STAGE=prod; ALLOW_STAGE=prod; guard_stage"
refuse "guard: stage prod refused with EXIT_ALLOW_PROD only" bash -c "source '$SCRIPT'; STAGE=prod; ALLOW_STAGE=''; EXIT_ALLOW_PROD=1; guard_stage"
check "guard: prod passes only with both" bash -c "source '$SCRIPT'; STAGE=prod; ALLOW_STAGE=prod; EXIT_ALLOW_PROD=1; guard_stage"
refuse "guard: stage feature refused without --allow-stage" bash -c "source '$SCRIPT'; STAGE=feature; ALLOW_STAGE=''; guard_stage"
check "guard: stage feature passes with --allow-stage" bash -c "source '$SCRIPT'; STAGE=feature; ALLOW_STAGE=feature; guard_stage"
refuse "cli: inventory --stage prod is refused before any aws call" env -u EXIT_ALLOW_PROD bash "$SCRIPT" inventory --service s --region us-east-2 --stage prod --dir "$TMP/p1"
refuse "cli: inventory --stage prod --allow-stage prod is still refused without EXIT_ALLOW_PROD" env -u EXIT_ALLOW_PROD bash "$SCRIPT" inventory --service s --region us-east-2 --stage prod --allow-stage prod --dir "$TMP/p2"
check "no aws call happened in the guard tests" bash -c "! test -e '$TMP/aws-calls.txt'"

# 7. mutating commands refuse without --yes
refuse "require_yes: refuses without --yes" bash -c "source '$SCRIPT'; YES=0; require_yes 'do a thing'"
check "require_yes: passes with --yes" bash -c "source '$SCRIPT'; YES=1; require_yes 'do a thing'"
code=0; bash -c "source '$SCRIPT'; YES=0; require_yes 'do a thing'" >/dev/null 2>&1 || code=$?
if [ "$code" = 2 ]; then ok "require_yes: exit code 2"; else bad "require_yes: exit code 2 (got $code)"; fi

# 8. timings table
mkdir -p "$TMP/t"
printf 'P\tinventory\t100\t112\tok\nP\ttemplate\t120\t125\tok\nM\tcut-start\t90\nM\tcut-end\t400\n' >"$TMP/t/timings.tsv"
out="$(bash "$SCRIPT" timings --service platform-test --dir "$TMP/t")"
check "timings: phase durations" bash -c "echo '$out' | grep -q 'inventory *12s'"
check "timings: service cut" bash -c "echo '$out' | grep -q 'SERVICE CUT *310s'"
bash "$SCRIPT" cut-start --service platform-test --dir "$TMP/t2" >/dev/null; bash "$SCRIPT" cut-end --service platform-test --dir "$TMP/t2" >"$TMP/t2.out"
check "timings: cut-start and cut-end markers produce a cut" grep -q 'SERVICE CUT' "$TMP/t2.out"

echo
echo "passed $PASS, failed $FAILN"
[ "$FAILN" = 0 ]
