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

# 9. platform-test: the template for the rehearsal comes out with 23 importable resources, by rule
PT="$FX/platform-test"
eq() { # eq "name" want got
  if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi
}
tpl() { # tpl <outdir> <inventory> [extra args]: runs the template command, keeps its output in <outdir>.log
  local out="$1" inv="$2"; shift 2
  bash "$SCRIPT" template --service platform-test --dir "$out" --sls-template "${SLS:-$PT/sls-template.json}" --inventory "$inv" "$@" >"$out.log" 2>&1
}
tpl "$TMP/pt" "$PT/inventory.json" || { cat "$TMP/pt.log"; bad "platform-test template ran"; }
PI="$TMP/pt/resources-to-import.json"; PTPL="$TMP/pt/import-template.json"; PR="$TMP/pt/template-report.txt"
check "platform-test: 23 importable resources" jq -e 'length==23' "$PI"
check "platform-test: the template has the same 23 resources" jq -e '(.Resources|length)==23' "$PTPL"
check "platform-test: no dangling references (exit 0, empty section)" bash -c "sed -n '/^Dangling references/,\$p' '$PR' | grep -c -- '->' | grep -qx 0"
# shellcheck disable=SC2016  # the filter is jq, not shell
check "platform-test: integrations imported are the ones of the first route by RouteKey" jq -e '
  (map({(.LogicalResourceId): .ResourceIdentifier})|add) as $m
  | $m.HttpApiIntegrationTracehttp=={ApiId:"apitest001",IntegrationId:"etprjh0"}
  and $m.HttpApiIntegrationValkeyload=={ApiId:"apitest001",IntegrationId:"28g420v"}' "$PI"
# shellcheck disable=SC2016  # the filter is jq, not shell
check "platform-test: permissions imported are the Serverless statements" jq -e '
  (map({(.LogicalResourceId): .ResourceIdentifier})|add) as $m
  | ($m.TracehttpLambdaPermissionHttpApi.FunctionName=="platform-test-dev-tracehttp:live")
  and ($m.TracehttpLambdaPermissionHttpApi.Id|test("LambdaPermissionHttpApi-"))
  and ($m.ValkeyloadLambdaPermissionHttpApi.Id|test("LambdaPermissionHttpApi-"))
  and ([.[]|select(.ResourceType=="AWS::Lambda::Permission")|.ResourceIdentifier.Id|startswith("draft-deploy-")]|any|not)' "$PI"
check "platform-test: routes keep their Ref to the template integration" jq -e '.Resources.HttpApiRouteGetTraceErrorCodeVar.Properties.Target=={"Fn::Join":["/",["integrations",{Ref:"HttpApiIntegrationTracehttp"}]]}' "$PTPL"
check "platform-test: report has 'Resolved by rule' with the criterion" grep -q "Resolved by rule (4)" "$PR"
check "platform-test: report says which integration was chosen and why" grep -q "imported integration etprjh0 of platform-test-dev-tracehttp: targeted by the route GET /trace, first by RouteKey among 2 live integrations; left live, unmanaged: j68sqxb" "$PR"
check "platform-test: report lists the draft-deploy permissions as left live" grep -q "AWS::Lambda::Permission  platform-test-dev-tracehttp:live draft-deploy-httpapi-apitest001" "$PR"
check "platform-test: report lists the other integrations as left live and unmanaged" bash -c "sed -n '/^Left live and unmanaged/,/^Live resources/p' '$PR' | grep -q 'ff5j3hm' && sed -n '/^Left live and unmanaged/,/^Live resources/p' '$PR' | grep -q 'j68sqxb'"
check "platform-test: the template command reminds to scrub" grep -q "the work dir holds resolved values: run scrub when the rehearsal is over" "$TMP/pt.log"

# determinism: same result whatever the order of the inventory arrays
sig() { jq -c 'sort_by(.LogicalResourceId)' "$1"; }
BASE_SIG="$(sig "$PI")"
n=0; same=0
for filt in \
  '.api.integrations|=reverse' \
  '.api.routes|=reverse | .permissions|=reverse' \
  '.api.integrations|=(.[2:]+.[:2]) | .api.routes|=(.[1:]+.[:1]) | .permissions|=(.[1:]+.[:1]) | .functions|=reverse' \
  '.api.integrations|=sort_by(.id) | .api.routes|=sort_by(.id)|.aliases|=reverse|.eventSourceMappings|=reverse'; do
  n=$((n + 1))
  jq "$filt" "$PT/inventory.json" >"$TMP/shuf$n.json"
  tpl "$TMP/shuf$n" "$TMP/shuf$n.json" || true
  if [ "$(sig "$TMP/shuf$n/resources-to-import.json")" = "$BASE_SIG" ]; then same=$((same + 1)); fi
done
eq "determinism: $n shuffled inventories give the same resources to import" "$n" "$same"
tpl "$TMP/pt2" "$PT/inventory.json" || true
eq "determinism: two runs give the same template" "$(jq -S -c . "$PTPL")" "$(jq -S -c . "$TMP/pt2/import-template.json")"
# an integration no route uses never wins, even with the lowest id
jq '.api.integrations += [{id:"aaa0000",uri:.api.integrations[1].uri,function:"platform-test-dev-tracehttp",qualifier:"live"}]' "$PT/inventory.json" >"$TMP/unref.json"
tpl "$TMP/unref" "$TMP/unref.json" || true
check "criterion: an unreferenced integration with the lowest id does not win" jq -e '[.[]|select(.LogicalResourceId=="HttpApiIntegrationTracehttp")|.ResourceIdentifier.IntegrationId]==["etprjh0"]' "$TMP/unref/resources-to-import.json"
check "criterion: it is reported as left live" grep -q "aaa0000" "$TMP/unref/template-report.txt"
# functions without a template resource are reported as left live
jq '.functions += [{name:"platform-test-dev-deploytest",arn:"arn:aws:lambda:us-east-2:111111111111:function:platform-test-dev-deploytest",role:"r",roleName:"PlatformTestLambdaRole-dev",layers:[]}]' "$PT/inventory.json" >"$TMP/extra.json"
tpl "$TMP/extra" "$TMP/extra.json" || true
check "left live: a function with no template resource is listed" bash -c "sed -n '/^Left live and unmanaged/,/^Live resources/p' '$TMP/extra/template-report.txt' | grep -q 'AWS::Lambda::Function  platform-test-dev-deploytest'"
check "left live: it does not change what is imported" jq -e 'length==23' "$TMP/extra/resources-to-import.json"

# negative: two Serverless statements for the same function stay ambiguous; nothing else is widened
jq '.permissions += [(.permissions[]|select(.function=="platform-test-dev-tracehttp" and (.sid|startswith("draft-deploy-")|not))|.sid="platform-test-dev-TracehttpLambdaPermissionHttpApi-zzzzzzzzzzzz")]' "$PT/inventory.json" >"$TMP/amb2.json"
refuse "ambiguous: two Serverless permissions for one function exit non-zero with --strict" tpl "$TMP/amb2" "$TMP/amb2.json" --strict
check "ambiguous: the permission is reported as ambiguous (2 live candidates)" grep -q "AWS::Lambda::Permission  TracehttpLambdaPermissionHttpApi  ambiguous (2 live candidates)" "$TMP/amb2/template-report.txt"
check "ambiguous: it is not imported and not in 'Resolved by rule'" bash -c "! jq -e 'any(.[]; .LogicalResourceId==\"TracehttpLambdaPermissionHttpApi\")' '$TMP/amb2/resources-to-import.json' && ! grep -q '^  TracehttpLambdaPermissionHttpApi  imported' '$TMP/amb2/template-report.txt'"
check "ambiguous: the other function is still resolved by rule" grep -q "ValkeyloadLambdaPermissionHttpApi  imported statement" "$TMP/amb2/template-report.txt"
jq '.roles += .roles' "$PT/inventory.json" >"$TMP/amb3.json"
refuse "ambiguous: an unrelated ambiguous resource (two roles) still stops" tpl "$TMP/amb3" "$TMP/amb3.json"
check "ambiguous: same message as before for the unrelated case" bash -c "grep -q 'AWS::IAM::Role  PlatformTestLambdaRole  ambiguous (2 live candidates)' '$TMP/amb3/template-report.txt' && grep -q 'dangling references: the import template would not validate' '$TMP/amb3.log'"
jq '.functions += [.functions[0]]' "$PT/inventory.json" >"$TMP/amb4.json"
refuse "ambiguous: two live functions with the same name still stop" tpl "$TMP/amb4" "$TMP/amb4.json"

# 10. a fake `aws` that answers from the raw fixtures (read-only) and records every call
mkdir -p "$TMP/fakebin"
cat >"$TMP/fakebin/aws" <<'FAKE'
#!/bin/bash
echo "$*" >>"$FAKE_LOG"
A=("$@")
while [ "${A[0]:-}" = "--region" ] || [ "${A[0]:-}" = "--profile" ]; do A=("${A[@]:2}"); done
svc="${A[0]:-}"; cmd="${A[1]:-}"; R="$FAKE_RAW"
opt() { local i; for ((i = 0; i < ${#A[@]}; i++)); do if [ "${A[i]}" = "$1" ]; then echo "${A[i + 1]}"; return; fi; done; }
case "$svc $cmd" in
  "sts get-caller-identity")
    if [ "$(opt --query)" = "Account" ]; then echo "$FAKE_ACCOUNT"; else jq --arg a "$FAKE_ACCOUNT" '.Account=$a' "$R/identity.json"; fi ;;
  "lambda list-functions") cat "$R/functions.json" ;;
  "lambda list-event-source-mappings") cat "$R/esm.json" ;;
  "lambda list-aliases") jq -c --arg f "$(opt --function-name)" 'select(.function==$f)|.data' "$R/aliases.jsonl" ;;
  "lambda list-function-event-invoke-configs") jq -c --arg f "$(opt --function-name)" 'select(.function==$f)|.data' "$R/invokecfg.jsonl" ;;
  "lambda get-policy")
    out="$(jq -c --arg f "$(opt --function-name)" --arg q "$(opt --qualifier)" 'select(.function==$f and .qualifier==$q and (.data|length)>0)|.data' "$R/policies.jsonl")"
    if [ -z "$out" ]; then echo "An error occurred (ResourceNotFoundException) when calling GetPolicy" >&2; exit 254; fi
    echo "$out" ;;
  "sqs list-queues") cat "$R/queues.json" ;;
  "apigatewayv2 get-apis") cat "$R/apis.json" ;;
  "apigatewayv2 get-stages") jq -c --arg a "$(opt --api-id)" 'select(.apiId==$a)|.data' "$R/api-stages.jsonl" ;;
  "apigatewayv2 get-integrations") jq -c --arg a "$(opt --api-id)" 'select(.apiId==$a)|.data' "$R/api-integrations.jsonl" ;;
  "apigatewayv2 get-routes") jq -c --arg a "$(opt --api-id)" 'select(.apiId==$a)|.data' "$R/api-routes.jsonl" ;;
  "logs describe-log-groups") cat "$R/loggroups.json" ;;
  "s3api list-buckets") cat "$R/buckets.json" ;;
  "cloudformation describe-stacks") echo "$FAKE_STACK" ;;
  "apigatewayv2 delete-integration" | "lambda remove-permission") exit 0 ;;
  *) echo "fake aws: unexpected call: $*" >&2; exit 99 ;;
esac
FAKE
chmod +x "$TMP/fakebin/aws"
export FAKE_LOG="$TMP/fake-calls.txt"
fakerun() { # fakerun <rawdir> <account> <stack status> <command...>   (the fake aws first on PATH)
  local raw="$1" acct="$2" st="$3"; shift 3
  env PATH="$TMP/fakebin:$PATH" FAKE_RAW="$raw" FAKE_ACCOUNT="$acct" FAKE_STACK="$st" EXIT_ALLOW_PROD= bash "$SCRIPT" "$@"
}
calls() { grep -c -- "$1" "$FAKE_LOG" || true; }

# 11. secrets: inventory never writes environment values; scrub removes what can hold them
: >"$FAKE_LOG"
fakerun "$PT/raw" 111111111111 NONE inventory --service platform-test --region us-east-2 --dir "$TMP/inv" >"$TMP/inv.log" 2>&1 || { cat "$TMP/inv.log"; bad "inventory ran against the fake aws"; }
check "inventory (fake aws): 4 functions, 4 permissions" jq -e '(.functions|length)==4 and (.permissions|length)==4' "$TMP/inv/inventory.json"
check "secrets: the raw fixture does hold an environment value" grep -q "ENVSECRET-do-not-leak" "$PT/raw/functions.json"
check "secrets: no environment value anywhere in the work dir after inventory" bash -c "! grep -rq 'ENVSECRET' '$TMP/inv' && ! grep -q 'ENVSECRET' '$TMP/inv.log'"
check "secrets: the variables are kept as keys with <redacted>" jq -e '.[0].Environment.Variables|(keys|length)==3 and (.[]=="<redacted>")' "$TMP/inv/raw/functions.json"
check "secrets: no write call was made by inventory" bash -c "! grep -qE ' (delete|remove|create|update|put)-' '$FAKE_LOG'"
jq '.Resources.TracehttpLambdaFunction.Properties.Environment.Variables.DD_API_KEY="ENVSECRET-template-value"' "$PT/sls-template.json" >"$TMP/sls-env.json"
SLS="$TMP/sls-env.json" tpl "$TMP/sc" "$TMP/inv/inventory.json" || { cat "$TMP/sc.log"; bad "template with an environment value ran"; }
check "secrets: template prints no environment value" bash -c "! grep -q 'ENVSECRET' '$TMP/sc.log' && ! grep -q 'ENVSECRET' '$TMP/sc/template-report.txt'"
check "secrets: the import template keeps the properties (it does hold the value)" grep -q "ENVSECRET-template-value" "$TMP/sc/import-template.json"
cp "$TMP/sc/import-template.json" "$TMP/sc/import-template.from-script.json"
cp "$TMP/sc/import-template.json" "$TMP/sc/cloudformation-template-update-stack.json"
mkdir -p "$TMP/sc/pkg"; cp "$TMP/sc/import-template.json" "$TMP/sc/pkg/cloudformation-template-update-stack.json"
echo '{"x":"ENVSECRET-state"}' >"$TMP/sc/serverless-state.json"
jq '.[0].Environment.Variables.DD_API_KEY="ENVSECRET-old-raw"' "$TMP/inv/raw/functions.json" >"$TMP/sc/raw-old.json"; cp "$TMP/sc/raw-old.json" "$TMP/sc/raw-functions.json"
mkdir -p "$TMP/sc/raw"; cp "$TMP/sc/raw-old.json" "$TMP/sc/raw/functions.json"; rm -f "$TMP/sc/raw-old.json" "$TMP/sc/raw-functions.json"
refuse "scrub: refuses without --yes" bash "$SCRIPT" scrub --service platform-test --dir "$TMP/sc"
check "scrub: nothing was deleted without --yes" test -f "$TMP/sc/import-template.json"
check "scrub: with --yes" bash "$SCRIPT" scrub --service platform-test --dir "$TMP/sc" --yes
check "scrub: no resolved value left in the work dir" bash -c "! grep -rq 'ENVSECRET' '$TMP/sc'"
check "scrub: import templates, packaged templates, state and result are gone" bash -c "! ls '$TMP/sc/import-template.json' '$TMP/sc/import-template.from-script.json' '$TMP/sc/cloudformation-template-update-stack.json' '$TMP/sc/pkg/cloudformation-template-update-stack.json' '$TMP/sc/serverless-state.json' '$TMP/sc/template-result.json' 2>/dev/null"
check "scrub: the report and the resources to import are kept" test -s "$TMP/sc/template-report.txt" -a -s "$TMP/sc/resources-to-import.json"
printf '%s\n' "s3://bucket/exit-to-serverless/x/import-template.json" >"$TMP/sc/template-s3.txt"
check "scrub: reminds to delete the uploaded template" bash -c "bash '$SCRIPT' scrub --service platform-test --dir '$TMP/sc' --yes | grep -q 's3://bucket/exit-to-serverless/x/import-template.json'"

# 12. cleanup (after the first sls deploy): only what is unused, with both confirmations
mkdir -p "$TMP/c1"; cp -R "$PT/raw" "$TMP/c1/raw"
# the state after the first sls deploy: every route points at the imported integration of its function
jq -c '.data.Items|=map(if .Target=="integrations/j68sqxb" then .Target="integrations/etprjh0" elif .Target=="integrations/ff5j3hm" then .Target="integrations/28g420v" else . end)' "$PT/raw/api-routes.jsonl" >"$TMP/c1/raw/api-routes.jsonl"
CL=(cleanup --service platform-test --region us-east-2)
: >"$FAKE_LOG"
refuse "cleanup: refuses without --yes and without --confirm" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o"
refuse "cleanup: refuses with --yes but without --confirm" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o" --yes
refuse "cleanup: refuses with --confirm only" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o" --confirm cleanup-platform-test-dev
refuse "cleanup: a typo in the confirmation refuses" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o" --yes --confirm cleanup-platform-test-prod
refuse "cleanup: another service's confirmation refuses" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o" --yes --confirm cleanup-platform-tests-dev
eq "cleanup: nothing deleted by the refusals (delete-integration)" 0 "$(calls delete-integration)"
eq "cleanup: nothing deleted by the refusals (remove-permission)" 0 "$(calls remove-permission)"
fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1o" >"$TMP/c1o.plan" 2>&1 || true
check "cleanup: the refusal still prints what it would delete" bash -c "grep -q 'integration j68sqxb' '$TMP/c1o.plan' && grep -q 'sid draft-deploy-httpapi-apitest001' '$TMP/c1o.plan'"
: >"$FAKE_LOG"
fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c1d" --yes --confirm cleanup-platform-test-dev >"$TMP/c1d.log" 2>&1 || { cat "$TMP/c1d.log"; bad "cleanup ran"; }
eq "cleanup: deletes exactly the 2 unreferenced integrations" 2 "$(calls 'apigatewayv2 delete-integration')"
check "cleanup: j68sqxb and ff5j3hm are the ones deleted" bash -c "grep -q 'delete-integration --api-id apitest001 --integration-id j68sqxb' '$FAKE_LOG' && grep -q 'delete-integration --api-id apitest001 --integration-id ff5j3hm' '$FAKE_LOG'"
check "cleanup: never deletes an integration a route references" bash -c "! grep -qE 'integration-id (etprjh0|28g420v)' '$FAKE_LOG'"
eq "cleanup: removes the 2 draft-deploy statements" 2 "$(calls 'lambda remove-permission')"
check "cleanup: remove-permission carries the qualifier" bash -c "grep -q 'remove-permission --function-name platform-test-dev-tracehttp --statement-id draft-deploy-httpapi-apitest001 --qualifier live' '$FAKE_LOG' && grep -q 'remove-permission --function-name platform-test-dev-valkeyload --statement-id draft-deploy-httpapi-apitest001 --qualifier live' '$FAKE_LOG'"
check "cleanup: does not touch a Serverless statement" bash -c "! grep -q 'LambdaPermissionHttpApi' <(grep remove-permission '$FAKE_LOG')"
check "cleanup: writes each step to the timings" bash -c "grep -q 'cleanup-delete-integration-j68sqxb' '$TMP/c1d/timings.tsv' && grep -q 'cleanup-delete-integration-ff5j3hm' '$TMP/c1d/timings.tsv' && grep -c 'cleanup-remove-permission' '$TMP/c1d/timings.tsv' | grep -qx 2"
check "cleanup: reads the routes again at execution time (get-routes after the plan)" bash -c "[ \"\$(grep -c 'apigatewayv2 get-routes' '$FAKE_LOG')\" -ge 2 ]"
# a route still references a draft-deploy integration: it is kept
mkdir -p "$TMP/c2"; cp -R "$TMP/c1/raw" "$TMP/c2/raw"
jq -c '.data.Items|=map(if .RouteKey=="GET /trace/error/{code}" then .Target="integrations/j68sqxb" else . end)' "$TMP/c1/raw/api-routes.jsonl" >"$TMP/c2/raw/api-routes.jsonl"
: >"$FAKE_LOG"
fakerun "$TMP/c2/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c2o" --yes --confirm cleanup-platform-test-dev >"$TMP/c2o.log" 2>&1 || { cat "$TMP/c2o.log"; bad "cleanup with a referenced integration ran"; }
check "cleanup: an integration a route still references is NOT deleted" bash -c "! grep -q 'integration-id j68sqxb' '$FAKE_LOG' && grep -q 'integration-id ff5j3hm' '$FAKE_LOG'"
check "cleanup: it says why it was kept" grep -q "integration j68sqxb .*a route still references it" "$TMP/c2o.log"
# the draft-deploy statement of a function without a Serverless one is kept
mkdir -p "$TMP/c3"; cp -R "$TMP/c1/raw" "$TMP/c3/raw"
jq -c 'if .function=="platform-test-dev-valkeyload" and (.data.Policy != null) then .data={Policy:(.data.Policy|fromjson|.Statement|=map(select(.Sid|startswith("draft-deploy-")))|tojson)} else . end' "$PT/raw/policies.jsonl" >"$TMP/c3/raw/policies.jsonl"
: >"$FAKE_LOG"
fakerun "$TMP/c3/raw" 111111111111 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c3o" --yes --confirm cleanup-platform-test-dev >"$TMP/c3o.log" 2>&1 || { cat "$TMP/c3o.log"; bad "cleanup without a Serverless statement ran"; }
check "cleanup: a draft-deploy statement with no Serverless twin is kept" bash -c "! grep -q 'remove-permission --function-name platform-test-dev-valkeyload' '$FAKE_LOG' && grep -q 'remove-permission --function-name platform-test-dev-tracehttp' '$FAKE_LOG'"
# guards
: >"$FAKE_LOG"
refuse "cleanup: refused on the prod account" fakerun "$TMP/c1/raw" 632258128187 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c4" --yes --confirm cleanup-platform-test-dev
refuse "cleanup: refused on the prod account even with --allow-stage dev" fakerun "$TMP/c1/raw" 632258128187 UPDATE_COMPLETE "${CL[@]}" --dir "$TMP/c4" --yes --confirm cleanup-platform-test-dev --allow-stage dev
refuse "cleanup: refused before the first sls deploy (stack IMPORT_COMPLETE)" fakerun "$TMP/c1/raw" 111111111111 IMPORT_COMPLETE "${CL[@]}" --dir "$TMP/c4" --yes --confirm cleanup-platform-test-dev
refuse "cleanup: stage prod refused" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE cleanup --service platform-test --region us-east-2 --stage prod --dir "$TMP/c4" --yes --confirm cleanup-platform-test-prod
refuse "cleanup: another stage needs --allow-stage" fakerun "$TMP/c1/raw" 111111111111 UPDATE_COMPLETE cleanup --service platform-test --region us-east-2 --stage feature --dir "$TMP/c4" --yes --confirm cleanup-platform-test-feature
eq "cleanup: no delete call in the guard tests" 0 "$(( $(calls delete-integration) + $(calls remove-permission) ))"

echo
echo "passed $PASS, failed $FAILN"
[ "$FAILN" = 0 ]
