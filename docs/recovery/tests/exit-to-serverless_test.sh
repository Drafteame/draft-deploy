#!/usr/bin/env bash
# Tests of docs/recovery/exit-to-serverless.sh: jq filters against the fixtures in tests/fixtures, the guards, and the
# refusals. A fake `aws` on PATH fails the test if the script ever reaches AWS. Run: bash docs/recovery/tests/exit-to-serverless_test.sh
# shellcheck disable=SC2016  # the jq filters are single-quoted on purpose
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
check "template: no Outputs at all (an IMPORT change set cannot add them: real CloudFormation error)" jq -e 'has("Outputs")|not' "$T"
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
check "timings: the freeze window is measured (and says it is not a traffic downtime)" bash -c "echo '$out' | grep 'DEPLOY FREEZE WINDOW *310s' | grep -q 'NOT a traffic downtime'"
bash "$SCRIPT" freeze-start --service platform-test --dir "$TMP/t2" >/dev/null; bash "$SCRIPT" freeze-end --service platform-test --dir "$TMP/t2" >"$TMP/t2.out"
check "timings: freeze-start and freeze-end markers produce the freeze window" grep -q 'DEPLOY FREEZE WINDOW' "$TMP/t2.out"
bash "$SCRIPT" cut-start --service platform-test --dir "$TMP/t3" >/dev/null; bash "$SCRIPT" cut-end --service platform-test --dir "$TMP/t3" >"$TMP/t3.out"
check "timings: the old names cut-start and cut-end still work" grep -q 'DEPLOY FREEZE WINDOW' "$TMP/t3.out"
check "timings: the word downtime is not used for the freeze window" bash -c "! grep -qi 'SERVICE CUT' '$TMP/t2.out'"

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
  "events list-event-buses") if [ -f "$R/event-buses.json" ]; then cat "$R/event-buses.json"; else echo '{"EventBuses":[]}'; fi ;;
  "events list-rule-names-by-target")
    if [ -f "$R/events.jsonl" ]; then
      jq -c -n --arg b "$(opt --event-bus-name)" --arg a "$(opt --target-arn)" '{RuleNames: [inputs | select(.bus == $b and any(.targets.Targets[]?; .Arn == $a)) | .rule.Name]}' "$R/events.jsonl"
    else echo '{"RuleNames":[]}'; fi ;;
  "events describe-rule")
    if [ "$(opt --query)" = "State" ]; then jq -r --arg b "$(opt --event-bus-name)" --arg n "$(opt --name)" 'select(.bus == $b and .rule.Name == $n) | .rule.State' "$R/events.jsonl"
    else jq -c --arg b "$(opt --event-bus-name)" --arg n "$(opt --name)" 'select(.bus == $b and .rule.Name == $n) | .rule' "$R/events.jsonl"; fi ;;
  "events list-targets-by-rule") jq -c --arg b "$(opt --event-bus-name)" --arg n "$(opt --rule)" 'select(.bus == $b and .rule.Name == $n) | .targets' "$R/events.jsonl" ;;
  "cloudformation get-template-summary") cat "$FAKE_SUMMARY" ;;
  "cloudformation list-stack-resources") if [ -n "${FAKE_STACKRES:-}" ]; then cat "$FAKE_STACKRES"; else exit 255; fi ;;
  "lambda get-alias") echo "7" ;;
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

# 13. EventBridge (usertracking: rule + target + permission on a custom bus, redacted fixtures)
UT="$FX/usertracking"
RULE=usertracking-dev-track-event-rule-1
RARN=arn:aws:events:us-east-2:111111111111:rule/user-tracking-dev/$RULE
SSID=usertracking-dev-TrackDasheventEventBridgeLambdaPermission1-AbCdEfGhIjKl
: >"$FAKE_LOG"
fakerun "$UT/raw" 111111111111 NONE inventory --service usertracking --region us-east-2 --dir "$TMP/ut" >"$TMP/ut.log" 2>&1 || { cat "$TMP/ut.log"; bad "usertracking inventory ran against the fake aws"; }
UI="$TMP/ut/inventory.json"
check "events inventory: the rule on the custom bus with its state, pattern (as an object) and target alias" jq -e --arg arn "$RARN" '.eventRules|length==1 and .[0].name=="usertracking-dev-track-event-rule-1" and .[0].bus=="user-tracking-dev" and .[0].arn==$arn and .[0].state=="ENABLED" and .[0].eventPattern=={source:["user.tracking"]} and .[0].scheduleExpression==null and (.[0].targets|length)==1 and .[0].targets[0].function=="usertracking-dev-track-event" and .[0].targets[0].qualifier=="live" and (.[0].targets[0]|has("input")|not)' "$UI"
check "events inventory: every bus is asked (default and custom), per function and alias ARN" bash -c "grep -c 'events list-rule-names-by-target' '$FAKE_LOG' | grep -qx 8 && grep -q 'list-rule-names-by-target --target-arn arn:aws:lambda:us-east-2:111111111111:function:usertracking-dev-track-event:live --event-bus-name user-tracking-dev' '$FAKE_LOG' && grep -q -- '--event-bus-name default' '$FAKE_LOG'"
check "events inventory: describe-rule and list-targets-by-rule for the rule found" bash -c "grep -q 'events describe-rule --name $RULE --event-bus-name user-tracking-dev' '$FAKE_LOG' && grep -q 'events list-targets-by-rule --rule $RULE --event-bus-name user-tracking-dev' '$FAKE_LOG'"
check "events inventory: the Serverless permission of the rule is read with its source ARN" jq -e --arg sid "$SSID" --arg arn "$RARN" '[.permissions[]|select(.principal=="events.amazonaws.com")]|length==1 and .[0].sid==$sid and .[0].qualifier=="live" and .[0].sourceArn==$arn' "$UI"
check "events inventory: no write call, and the summary line counts the rule" bash -c "! grep -qE ' (delete|remove|create|update|put|enable|disable)-' '$FAKE_LOG' && grep -q 'event rules 1' '$TMP/ut.log'"
mkdir -p "$TMP/evraw"; cp -R "$UT/raw/." "$TMP/evraw/"
jq -c '.targets.Targets[0].Input="{\"k\":1}"' "$UT/raw/events.jsonl" >"$TMP/evraw/events.jsonl"
build_inventory "$TMP/evraw" >"$TMP/ev-input.json"
check "events inventory: a target Input is kept (it is not a secret by itself)" jq -e '.eventRules[0].targets[0].input=="{\"k\":1}"' "$TMP/ev-input.json"

utpl() { # utpl <outdir> <inventory> [extra args]
  local out="$1" inv="$2"; shift 2
  bash "$SCRIPT" template --service usertracking --dir "$out" --sls-template "${SLS:-$UT/sls-template.json}" --inventory "$inv" "$@" >"$out.log" 2>&1
}
utpl "$TMP/u1" "$UI" || { cat "$TMP/u1.log"; bad "usertracking template ran"; }
UIMP="$TMP/u1/resources-to-import.json"; UTPL="$TMP/u1/import-template.json"; UREP="$TMP/u1/template-report.txt"
check "events template: 11 importable resources (bucket, role, layer, 2 functions, 2 aliases, rule, permission, invoke config, mapping)" jq -e 'length==11' "$UIMP"
# shellcheck disable=SC2016  # the filter is jq, not shell
check "events template: the rule is imported by Name, bus and Arn, identifier {Arn, RuleName}" jq -e --arg arn "$RARN" '
  (map({(.LogicalResourceId): .}) | add) as $m
  | $m.Usertrackingdevtrackeventrule1EventBridgeRule.ResourceType=="AWS::Events::Rule"
  and $m.Usertrackingdevtrackeventrule1EventBridgeRule.ResourceIdentifier=={Arn:$arn,RuleName:"usertracking-dev-track-event-rule-1"}' "$UIMP"
# shellcheck disable=SC2016
check "events template: the rule keeps DeletionPolicy Retain and its properties as Serverless wrote them (targets inline)" jq -e '
  .Resources.Usertrackingdevtrackeventrule1EventBridgeRule as $r
  | $r.DeletionPolicy=="Retain" and $r.Properties.Name=="usertracking-dev-track-event-rule-1" and $r.Properties.State=="ENABLED"
  and $r.Properties.EventBusName=="arn:aws:events:us-east-2:111111111111:event-bus/user-tracking-dev"
  and $r.Properties.EventPattern=={source:["user.tracking"]}
  and $r.Properties.Targets==[{Id:"usertracking-dev-track-event-rule-1-target",Arn:{Ref:"TrackDasheventLambdaFunctionAliaslive"}}]' "$UTPL"
# shellcheck disable=SC2016
check "events template: the rule permission is imported with the alias in the function name (qualifier live) and its sid" jq -e --arg sid "$SSID" '
  (map({(.LogicalResourceId): .ResourceIdentifier}) | add).TrackDasheventEventBridgeLambdaPermission1=={FunctionName:"usertracking-dev-track-event:live",Id:$sid}' "$UIMP"
check "events template: the invoke config (queue not in the stack) is imported, the Version and bucket policy are dropped" jq -e '
  (map(.LogicalResourceId)|index("TrackDasheventLambdaEvConf")) != null and ((map(.LogicalResourceId)|map(startswith("TrackDasheventLambdaVersion")))|any|not)' "$UIMP"
check "events template: no dangling reference, rule no longer reported as dropped" bash -c "sed -n '/^Dangling references/,\$p' '$UREP' | grep -c -- '->' | grep -qx 0 && ! grep -q 'Usertrackingdevtrackeventrule1EventBridgeRule' <(sed -n '/^Dropped from/,/^Left live/p' '$UREP')"
check "events template: imported-rules.json lists the rule for verify" jq -e --arg arn "$RARN" '.==[{logical:"Usertrackingdevtrackeventrule1EventBridgeRule",arn:$arn,name:"usertracking-dev-track-event-rule-1"}]' "$TMP/u1/imported-rules.json"
check "events template: a template without events resources is unchanged (platform-test still 23)" jq -e 'length==23' "$PI"

# an eb- statement next to the Serverless one (draft-deploy added it): the Serverless sid is imported, the eb- one is left live
ebst() { jq --arg sid "$1" --arg arn "$RARN" '.permissions += [{function:"usertracking-dev-track-event",qualifier:"live",sid:$sid,principal:"events.amazonaws.com",action:"lambda:InvokeFunction",sourceArn:$arn}]' "$UI"; }
ebst "eb-$RULE" >"$TMP/ut-two.json"
utpl "$TMP/u2" "$TMP/ut-two.json" || { cat "$TMP/u2.log"; bad "two statements template ran"; }
check "events two statements: the Serverless sid is imported, not the eb- one" jq -e --arg sid "$SSID" '(map({(.LogicalResourceId): .ResourceIdentifier})|add).TrackDasheventEventBridgeLambdaPermission1.Id==$sid and ([.[]|select(.ResourceType=="AWS::Lambda::Permission")]|length)==1' "$TMP/u2/resources-to-import.json"
check "events two statements: reported under Resolved by rule" grep -q "TrackDasheventEventBridgeLambdaPermission1  imported statement $SSID.*left live, unmanaged: eb-$RULE" "$TMP/u2/template-report.txt"
check "events two statements: the eb- statement is listed as left live and unmanaged" bash -c "sed -n '/^Left live and unmanaged/,/^Live resources/p' '$TMP/u2/template-report.txt' | grep -q 'AWS::Lambda::Permission  usertracking-dev-track-event:live eb-$RULE'"
check "events two statements: the eb- statement is not in the live-but-not-imported list" bash -c "! sed -n '/^Live resources with NO/,/^Dangling/p' '$TMP/u2/template-report.txt' | grep -q 'eb-$RULE'"
# the only statement, whatever its sid
jq '.permissions|=map(if .principal=="events.amazonaws.com" then .sid="custom-sid-1" else . end)' "$UI" >"$TMP/ut-one.json"
utpl "$TMP/u3" "$TMP/ut-one.json" || { cat "$TMP/u3.log"; bad "one statement template ran"; }
check "events one statement: imported whatever its sid" jq -e '(map({(.LogicalResourceId): .ResourceIdentifier})|add).TrackDasheventEventBridgeLambdaPermission1.Id=="custom-sid-1"' "$TMP/u3/resources-to-import.json"
check "events one statement: not reported as resolved by rule" bash -c "! grep -q 'TrackDasheventEventBridgeLambdaPermission1  imported statement' '$TMP/u3/template-report.txt'"
# the only statement is draft-deploy's eb-: it is imported (nothing else exists) and reported
ebst "eb-$RULE" | jq '.permissions|=map(select(.sid!="'"$SSID"'"))' >"$TMP/ut-ebonly.json"
utpl "$TMP/u4" "$TMP/ut-ebonly.json" || { cat "$TMP/u4.log"; bad "eb only template ran"; }
check "events eb- only: imported as the only statement and said so in the report" bash -c "jq -e '(map({(.LogicalResourceId): .ResourceIdentifier})|add).TrackDasheventEventBridgeLambdaPermission1.Id==\"eb-$RULE\"' '$TMP/u4/resources-to-import.json' && grep -q 'imported statement eb-$RULE: the only statement' '$TMP/u4/template-report.txt'"
# several non-draft statements for the same rule stay ambiguous
ebst "usertracking-dev-TrackDasheventEventBridgeLambdaPermission1-zzzzzzzzzzzz" >"$TMP/ut-amb.json"
refuse "events ambiguous: two Serverless statements for the same rule exit non-zero with --strict" utpl "$TMP/u5" "$TMP/ut-amb.json" --strict
check "events ambiguous: reported with 2 live candidates and not imported" bash -c "grep -q 'AWS::Lambda::Permission  TrackDasheventEventBridgeLambdaPermission1  ambiguous (2 live candidates)' '$TMP/u5/template-report.txt' && ! jq -e 'any(.[]; .LogicalResourceId==\"TrackDasheventEventBridgeLambdaPermission1\")' '$TMP/u5/resources-to-import.json'"

# two rules on one function: each permission is matched to its own statement through the SourceArn
RULE2=usertracking-dev-track-event-rule-2
RARN2=arn:aws:events:us-east-2:111111111111:rule/user-tracking-dev/$RULE2
jq --arg r "$RULE2" --arg a "$RARN2" '
  .eventRules += [(.eventRules[0] | .name=$r | .arn=$a | .targets[0].id=($r+"-target"))]
  | .permissions += [{function:"usertracking-dev-track-event",qualifier:"live",sid:"usertracking-dev-TrackDasheventEventBridgeLambdaPermission2-QrStUvWxYzAb",principal:"events.amazonaws.com",action:"lambda:InvokeFunction",sourceArn:$a}]' "$UI" >"$TMP/ut-two-rules.json"
jq --arg r "$RULE2" '
  .Resources.Usertrackingdevtrackeventrule2EventBridgeRule=(.Resources.Usertrackingdevtrackeventrule1EventBridgeRule | .Properties.Name=$r | .Properties.Targets[0].Id=($r+"-target"))
  | .Resources.TrackDasheventEventBridgeLambdaPermission2=(.Resources.TrackDasheventEventBridgeLambdaPermission1 | .Properties.SourceArn={"Fn::GetAtt":["Usertrackingdevtrackeventrule2EventBridgeRule","Arn"]})' "$UT/sls-template.json" >"$TMP/sls-two-rules.json"
SLS="$TMP/sls-two-rules.json" utpl "$TMP/u6" "$TMP/ut-two-rules.json" || { cat "$TMP/u6.log"; bad "two rules template ran"; }
# shellcheck disable=SC2016
check "events two rules: each permission gets its own statement (by literal rule name and by reference to the rule)" jq -e '
  (map({(.LogicalResourceId): .ResourceIdentifier})|add) as $m
  | ($m.TrackDasheventEventBridgeLambdaPermission1.Id|test("Permission1-")) and ($m.TrackDasheventEventBridgeLambdaPermission2.Id|test("Permission2-"))
  and ($m.Usertrackingdevtrackeventrule2EventBridgeRule.RuleName=="usertracking-dev-track-event-rule-2")' "$TMP/u6/resources-to-import.json"

# a rule on another bus with the same name does not match when the template names the bus
jq '.eventRules += [(.eventRules[0] | .bus="default" | .arn="arn:aws:events:us-east-2:111111111111:rule/usertracking-dev-track-event-rule-1")]' "$UI" >"$TMP/ut-samename.json"
utpl "$TMP/u7" "$TMP/ut-samename.json" || { cat "$TMP/u7.log"; bad "same name template ran"; }
check "events bus: same rule name on the default bus does not make the match ambiguous" jq -e --arg arn "$RARN" '(map({(.LogicalResourceId): .ResourceIdentifier})|add).Usertrackingdevtrackeventrule1EventBridgeRule.Arn==$arn' "$TMP/u7/resources-to-import.json"
# the bus cannot be known (a Ref): the same name on two buses is ambiguous, and the permission that points at it dangles
jq '.Resources.Usertrackingdevtrackeventrule1EventBridgeRule.Properties.EventBusName={Ref:"BusParam"}
    | .Resources.TrackDasheventEventBridgeLambdaPermission1.Properties.SourceArn={"Fn::GetAtt":["Usertrackingdevtrackeventrule1EventBridgeRule","Arn"]}' "$UT/sls-template.json" >"$TMP/sls-busref.json"
SLS="$TMP/sls-busref.json" refuse "events ambiguous: a rule that matches two live rules stops the template (the permission that points at it would dangle)" utpl "$TMP/u8" "$TMP/ut-samename.json"
check "events ambiguous: the report names the rule and the reference" bash -c "grep -q 'AWS::Events::Rule  Usertrackingdevtrackeventrule1EventBridgeRule  ambiguous (2 live candidates)' '$TMP/u8/template-report.txt' && grep -q 'TrackDasheventEventBridgeLambdaPermission1 -> Usertrackingdevtrackeventrule1EventBridgeRule' '$TMP/u8/template-report.txt' && grep -q 'dangling references' '$TMP/u8.log'"

# a schedule rule without Name: matched by bus + schedule + target alias
SRULE=usertracking-dev-TrackDasheventEventsRuleSchedule1-1A2B3C4D5E6F
SARN=arn:aws:events:us-east-2:111111111111:rule/$SRULE
jq --arg r "$SRULE" --arg a "$SARN" '
  .eventRules += [{name:$r,bus:"default",arn:$a,state:"ENABLED",eventPattern:null,scheduleExpression:"rate(5 minutes)",targets:[{id:"usertracking-dev-track-event-schedule-target",arn:"arn:aws:lambda:us-east-2:111111111111:function:usertracking-dev-track-event:live",function:"usertracking-dev-track-event",qualifier:"live"}]}]
  | .permissions += [{function:"usertracking-dev-track-event",qualifier:"live",sid:"usertracking-dev-TrackDasheventEventsRuleSchedule1LambdaPermission-MnOpQrStUvWx",principal:"events.amazonaws.com",action:"lambda:InvokeFunction",sourceArn:$a}]' "$UI" >"$TMP/ut-sched.json"
jq '.Resources.TrackDasheventEventsRuleSchedule1=({Type:"AWS::Events::Rule",Properties:{ScheduleExpression:"rate(5 minutes)",State:"ENABLED",Targets:[{Id:"usertracking-dev-track-event-schedule-target",Arn:{Ref:"TrackDasheventLambdaFunctionAliaslive"}}]}})
    | .Resources.TrackDasheventEventsRuleSchedule1LambdaPermission=(.Resources.TrackDasheventEventBridgeLambdaPermission1 | .Properties.SourceArn={"Fn::GetAtt":["TrackDasheventEventsRuleSchedule1","Arn"]})' "$UT/sls-template.json" >"$TMP/sls-sched.json"
SLS="$TMP/sls-sched.json" utpl "$TMP/u9" "$TMP/ut-sched.json" || { cat "$TMP/u9.log"; bad "schedule template ran"; }
# shellcheck disable=SC2016
check "events schedule: a rule without Name is matched by schedule and target, on the default bus" jq -e --arg a "$SARN" '(map({(.LogicalResourceId): .ResourceIdentifier})|add) as $m | $m.TrackDasheventEventsRuleSchedule1=={Arn:$a,RuleName:"usertracking-dev-TrackDasheventEventsRuleSchedule1-1A2B3C4D5E6F"} and $m.Usertrackingdevtrackeventrule1EventBridgeRule.RuleName=="usertracking-dev-track-event-rule-1"' "$TMP/u9/resources-to-import.json"
check "events schedule: its permission (SourceArn is a GetAtt of a rule with no Name) gets the statement of the live rule it matched" jq -e '(map({(.LogicalResourceId): .ResourceIdentifier})|add).TrackDasheventEventsRuleSchedule1LambdaPermission.Id|test("Schedule1LambdaPermission-")' "$TMP/u9/resources-to-import.json"
check "events schedule: no dangling reference" bash -c "sed -n '/^Dangling references/,\$p' '$TMP/u9/template-report.txt' | grep -c -- '->' | grep -qx 0"
# another schedule: no live rule
jq '.eventRules|=map(if .scheduleExpression != null then .scheduleExpression="rate(10 minutes)" else . end)' "$TMP/ut-sched.json" >"$TMP/ut-sched2.json"
SLS="$TMP/sls-sched.json" utpl "$TMP/u10" "$TMP/ut-sched2.json" --strict >/dev/null 2>&1 || true
check "events schedule: another schedule expression does not match" grep -q "AWS::Events::Rule  TrackDasheventEventsRuleSchedule1  no live resource" "$TMP/u10/template-report.txt"
# another target alias: no match
jq '.eventRules|=map(if .scheduleExpression != null then .targets[0].qualifier="other" else . end)' "$TMP/ut-sched.json" >"$TMP/ut-sched3.json"
SLS="$TMP/sls-sched.json" utpl "$TMP/u11" "$TMP/ut-sched3.json" >/dev/null 2>&1 || true
check "events schedule: another target alias does not match" grep -q "AWS::Events::Rule  TrackDasheventEventsRuleSchedule1  no live resource" "$TMP/u11/template-report.txt"
# two live rules with the same bus, schedule and target: ambiguous, stop
jq --arg a "arn:aws:events:us-east-2:111111111111:rule/usertracking-dev-track-event-schedule-copy" '.eventRules += [(.eventRules[-1] | .name="usertracking-dev-track-event-schedule-copy" | .arn=$a)]' "$TMP/ut-sched.json" >"$TMP/ut-schedamb.json"
SLS="$TMP/sls-sched.json" refuse "events schedule: two candidates stop the template with --strict" utpl "$TMP/u12" "$TMP/ut-schedamb.json" --strict
check "events schedule: reported as ambiguous with 2 live candidates and not imported" bash -c "grep -q 'AWS::Events::Rule  TrackDasheventEventsRuleSchedule1  ambiguous (2 live candidates)' '$TMP/u12/template-report.txt' && ! jq -e 'any(.[]; .LogicalResourceId==\"TrackDasheventEventsRuleSchedule1\")' '$TMP/u12/resources-to-import.json'"
# a draft-deploy rule (-eb- / -schedule- in the name) next to a Serverless-managed one is reported, never imported
jq --arg a "arn:aws:events:us-east-2:111111111111:rule/user-tracking-dev/usertracking-dev-track-event-eb-1" '.eventRules += [(.eventRules[0] | .name="usertracking-dev-track-event-eb-1" | .arn=$a | .targets[0].id="eb-1")]' "$UI" >"$TMP/ut-dupr.json"
utpl "$TMP/u13" "$TMP/ut-dupr.json" || { cat "$TMP/u13.log"; bad "draft-deploy rule template ran"; }
check "events draft rule: left live and unmanaged, with the reason" bash -c "sed -n '/^Left live and unmanaged/,/^Live resources/p' '$TMP/u13/template-report.txt' | grep -q 'AWS::Events::Rule  user-tracking-dev/usertracking-dev-track-event-eb-1  (draft-deploy rule next to a Serverless-managed one'"
check "events draft rule: not imported and the Serverless rule is still the one imported" jq -e --arg arn "$RARN" 'length==11 and ((map({(.LogicalResourceId): .ResourceIdentifier})|add).Usertrackingdevtrackeventrule1EventBridgeRule.Arn==$arn)' "$TMP/u13/resources-to-import.json"
jq '.eventRules |= map(select(.name != "usertracking-dev-track-event-rule-1"))' "$TMP/ut-dupr.json" >"$TMP/ut-dupr2.json"
utpl "$TMP/u14" "$TMP/ut-dupr2.json" >/dev/null 2>&1 || true
check "events draft rule: with no Serverless rule next to it, it is only listed as a live resource with no template resource" bash -c "! sed -n '/^Left live and unmanaged/,/^Live resources/p' '$TMP/u14/template-report.txt' | grep -q 'AWS::Events::Rule' && sed -n '/^Live resources with NO/,/^Dangling/p' '$TMP/u14/template-report.txt' | grep -q 'AWS::Events::Rule  user-tracking-dev/usertracking-dev-track-event-eb-1'"

# identifier keys against get-template-summary (the format is UNVERIFIED against AWS: the keys come from the summary)
mksummary() { # mksummary <resources-to-import> <rule keys as a JSON array>
  jq --argjson rk "$2" '[.[] | {ResourceType, LogicalResourceIds: [.LogicalResourceId], ResourceIdentifiers: (if .ResourceType == "AWS::Events::Rule" then $rk else (.ResourceIdentifier | keys) end)}]' "$1"
}
chg() { # chg <name> <rule keys> : copies the template output of u1 and runs changeset without --yes against the fake get-template-summary
  mkdir -p "$TMP/$1"; cp "$TMP/u1/import-template.json" "$TMP/u1/resources-to-import.json" "$TMP/u1/imported-rules.json" "$TMP/$1/"
  mksummary "$TMP/$1/resources-to-import.json" "$2" >"$TMP/$1.summary.json"
  FAKE_SUMMARY="$TMP/$1.summary.json" fakerun "$UT/raw" 111111111111 NONE changeset --service usertracking --region us-east-2 --dir "$TMP/$1" >"$TMP/$1.log" 2>&1
}
: >"$FAKE_LOG"
refuse "identifiers: changeset without --yes stops before creating anything (keys Arn, RuleName)" chg k1 '["Arn","RuleName"]'
check "identifiers: Arn and RuleName are ALTERNATIVES (real AWS: Expected [Arn] or [RuleName]): only Arn is sent" jq -e '[.[]|select(.ResourceType=="AWS::Events::Rule")|.ResourceIdentifier|keys]==[["Arn"]]' "$TMP/k1/resources-to-import.json"
check "identifiers: the check passed (it got as far as asking for --yes)" grep -q "Refusing to run without --yes" "$TMP/k1.log"
refuse "identifiers: summary with only Arn (still stops at --yes)" chg k2 '["Arn"]'
check "identifiers: summary with only Arn: the identifier is cut down to Arn, filled from the live rule" jq -e --arg arn "$RARN" '[.[]|select(.ResourceType=="AWS::Events::Rule")|.ResourceIdentifier]==[{Arn:$arn}] and ([.[]|select(.ResourceType=="AWS::Lambda::Function")|.ResourceIdentifier|keys]|.[0]==["FunctionName"])' "$TMP/k2/resources-to-import.json"
check "identifiers: it passed the check after cutting it down, and says it did" bash -c "grep -q 'cut down to the keys CloudFormation expects' '$TMP/k2.log' && grep -q 'Refusing to run without --yes' '$TMP/k2.log'"
refuse "identifiers: summary with Name and EventBusName" chg k3 '["EventBusName","Name"]'
check "identifiers: Name and EventBusName are filled from the rule ARN" jq -e '[.[]|select(.ResourceType=="AWS::Events::Rule")|.ResourceIdentifier]==[{EventBusName:"user-tracking-dev",Name:"usertracking-dev-track-event-rule-1"}]' "$TMP/k3/resources-to-import.json"
refuse "identifiers: a key the script cannot fill (Id) is reported, not guessed" chg k4 '["Id"]'
check "identifiers: the mismatch names the rule and what CloudFormation expects" bash -c "grep -q 'identifier keys differ' '$TMP/k4.log' && grep -q 'Usertrackingdevtrackeventrule1EventBridgeRule' '$TMP/k4.log' && grep -q '\"Id\"' '$TMP/k4.log'"
check "identifiers: no change set was created by any of these runs" bash -c "! grep -q 'create-change-set' '$FAKE_LOG' && grep -q 'get-template-summary' '$FAKE_LOG'"
# the check keeps failing for the other types as before
mkdir -p "$TMP/k5"; cp "$TMP/u1/import-template.json" "$TMP/u1/resources-to-import.json" "$TMP/u1/imported-rules.json" "$TMP/k5/"
mksummary "$TMP/k5/resources-to-import.json" '["Arn","RuleName"]' | jq 'map(if .ResourceType == "AWS::IAM::Role" then .ResourceIdentifiers=["Other"] else . end)' >"$TMP/k5.summary.json"
refuse "identifiers: a wrong key of another type still fails" env FAKE_SUMMARY="$TMP/k5.summary.json" PATH="$TMP/fakebin:$PATH" FAKE_RAW="$UT/raw" FAKE_ACCOUNT=111111111111 FAKE_STACK=NONE EXIT_ALLOW_PROD= bash "$SCRIPT" changeset --service usertracking --region us-east-2 --dir "$TMP/k5" --yes
check "identifiers: and it is the Role that is named" bash -c "env FAKE_SUMMARY='$TMP/k5.summary.json' PATH='$TMP/fakebin:$PATH' FAKE_RAW='$UT/raw' FAKE_ACCOUNT=111111111111 FAKE_STACK=NONE EXIT_ALLOW_PROD= bash '$SCRIPT' changeset --service usertracking --region us-east-2 --dir '$TMP/k5' --yes 2>&1 | grep -q 'AWS::IAM::Role'"

# the real get-template-summary returns a composite identifier as ONE comma-joined string ("FunctionName,Qualifier"), not as separate keys
mkdir -p "$TMP/k6"; cp "$TMP/u1/import-template.json" "$TMP/u1/resources-to-import.json" "$TMP/u1/imported-rules.json" "$TMP/k6/"
jq '[.[] | {ResourceType, LogicalResourceIds: [.LogicalResourceId], ResourceIdentifiers: (if .ResourceType == "AWS::Events::Rule" then ["Arn","RuleName"] else [(.ResourceIdentifier | keys | join(","))] end)}]' "$TMP/k6/resources-to-import.json" >"$TMP/k6.summary.json"
refuse "identifiers: composite keys joined with a comma (as the real summary returns them) pass the check (stops at --yes)" env FAKE_SUMMARY="$TMP/k6.summary.json" PATH="$TMP/fakebin:$PATH" FAKE_RAW="$UT/raw" FAKE_ACCOUNT=111111111111 FAKE_STACK=NONE EXIT_ALLOW_PROD= bash "$SCRIPT" changeset --service usertracking --region us-east-2 --dir "$TMP/k6"
check "identifiers: the comma-joined composite is not reported as a mismatch" bash -c "env FAKE_SUMMARY='$TMP/k6.summary.json' PATH='$TMP/fakebin:$PATH' FAKE_RAW='$UT/raw' FAKE_ACCOUNT=111111111111 FAKE_STACK=NONE EXIT_ALLOW_PROD= bash '$SCRIPT' changeset --service usertracking --region us-east-2 --dir '$TMP/k6' 2>&1 | grep -q 'Refusing to run without --yes'"

# scrub searches by CONTENT, not by file name
mkdir -p "$TMP/sc2/raw"
jq -n '{StackResourceDrifts:[{LogicalResourceId:"F",ActualProperties:"{\"Environment\":{\"Variables\":{\"DD_API_KEY\":\"abcdef0123456789abcdef0123456789\",\"STAGE\":\"dev\"}}}"}]}' >"$TMP/sc2/drift.json"
printf 'token = ghp_abcdefghijklmnop1234\n' >"$TMP/sc2/notes.txt"
echo '{"Environment":{"Variables":{"DD_API_KEY":"<redacted>"}}}' >"$TMP/sc2/redacted.json"
echo '{"DD_API_KEY":"ssm:/service/datadog/dev/API_KEY"}' >"$TMP/sc2/ssmref.json"
echo 'To import (3): AWS::Lambda::Function  F' >"$TMP/sc2/template-report.txt"
echo '{"canonicalId":"9ce2421208980637095885f215eaa88b000f0357cf4c9"}' >"$TMP/sc2/buckets.json"
printf 'M\tfreeze-start\t90\n' >"$TMP/sc2/timings.tsv"
refuse "scrub by content: refuses without --yes" bash "$SCRIPT" scrub --service platform-test --dir "$TMP/sc2"
check "scrub by content: a file with a resolved key under an unknown name (drift.json) is listed" bash -c "bash '$SCRIPT' scrub --service platform-test --dir '$TMP/sc2' 2>&1 | grep -q 'drift.json'"
check "scrub by content: with --yes" bash "$SCRIPT" scrub --service platform-test --dir "$TMP/sc2" --yes
check "scrub by content: drift.json and the file with a token are gone" bash -c "! ls '$TMP/sc2/drift.json' '$TMP/sc2/notes.txt' 2>/dev/null | grep -q ."
check "scrub by content: placeholders, ssm references, the report, the bucket list and the timings are kept" bash -c "test -f '$TMP/sc2/redacted.json' && test -f '$TMP/sc2/ssmref.json' && test -f '$TMP/sc2/template-report.txt' && test -f '$TMP/sc2/buckets.json' && test -f '$TMP/sc2/timings.tsv'"

# retries: the AWS calls run with backoff unless the caller chose otherwise
check "retries: the script sets AWS_MAX_ATTEMPTS and AWS_RETRY_MODE by default" bash -c "grep -q 'AWS_MAX_ATTEMPTS=\"\${AWS_MAX_ATTEMPTS:-12}\" AWS_RETRY_MODE=\"\${AWS_RETRY_MODE:-adaptive}\"' '$SCRIPT'"

# cleanup: the eb- statement goes, the Serverless one, the rule and its target never
mkdir -p "$TMP/e1"; cp -R "$UT/raw" "$TMP/e1/raw"
jq -c --arg sid "eb-$RULE" --arg arn "$RARN" 'if .function=="usertracking-dev-track-event" and .qualifier=="live" then .data={Policy:(.data.Policy|fromjson|.Statement+=[{Sid:$sid,Effect:"Allow",Principal:{Service:"events.amazonaws.com"},Action:"lambda:InvokeFunction",Resource:"x",Condition:{ArnLike:{"AWS:SourceArn":$arn}}}]|tojson)} else . end' "$UT/raw/policies.jsonl" >"$TMP/e1/raw/policies.jsonl"
UCL=(cleanup --service usertracking --region us-east-2)
: >"$FAKE_LOG"
refuse "events cleanup: refuses without --yes and --confirm" fakerun "$TMP/e1/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e1a"
refuse "events cleanup: refuses with --yes and a wrong confirmation" fakerun "$TMP/e1/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e1a" --yes --confirm cleanup-usertracking-prod
eq "events cleanup: nothing deleted by the refusals" 0 "$(calls remove-permission)"
fakerun "$TMP/e1/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e1a" >"$TMP/e1a.plan" 2>&1 || true
check "events cleanup: the plan lists the eb- statement to delete and the Serverless one that replaces it (no HTTP API needed)" bash -c "grep -q 'HTTP API none' '$TMP/e1a.plan' && grep -q 'permission  usertracking-dev-track-event:live  sid eb-$RULE  (replaced by $SSID)' '$TMP/e1a.plan'"
: >"$FAKE_LOG"
fakerun "$TMP/e1/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e1b" --yes --confirm cleanup-usertracking-dev >"$TMP/e1b.log" 2>&1 || { cat "$TMP/e1b.log"; bad "events cleanup ran"; }
eq "events cleanup: exactly one statement removed" 1 "$(calls 'lambda remove-permission')"
check "events cleanup: it is the eb- one, with the alias qualifier" grep -q "remove-permission --function-name usertracking-dev-track-event --statement-id eb-$RULE --qualifier live" "$FAKE_LOG"
check "events cleanup: the Serverless statement is not removed" bash -c "! grep remove-permission '$FAKE_LOG' | grep -q 'TrackDasheventEventBridgeLambdaPermission1'"
check "events cleanup: never a rule or a target: no events write call, no integration deleted" bash -c "! grep -qE 'events (delete-rule|remove-targets|put-rule|put-targets|disable-rule|enable-rule)' '$FAKE_LOG' && ! grep -q 'delete-integration' '$FAKE_LOG' && ! grep -qE '^events (delete|remove|put)' '$FAKE_LOG'"
check "events cleanup: the policy is read again right before deleting" bash -c "[ \"\$(grep -c 'lambda get-policy --function-name usertracking-dev-track-event --qualifier live' '$FAKE_LOG')\" -ge 2 ]"
check "events cleanup: the removal is a phase in the timings" grep -q "cleanup-remove-permission-usertracking-dev-track-event-eb-$RULE" "$TMP/e1b/timings.tsv"
# an eb- statement with no Serverless twin for the same rule is kept
mkdir -p "$TMP/e2"; cp -R "$TMP/e1/raw" "$TMP/e2/raw"
jq -c --arg sid "$SSID" 'if .function=="usertracking-dev-track-event" and .qualifier=="live" then .data={Policy:(.data.Policy|fromjson|.Statement|=map(select(.Sid!=$sid))|tojson)} else . end' "$TMP/e1/raw/policies.jsonl" >"$TMP/e2/raw/policies.jsonl"
: >"$FAKE_LOG"
fakerun "$TMP/e2/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e2o" --yes --confirm cleanup-usertracking-dev >"$TMP/e2o.log" 2>&1 || { cat "$TMP/e2o.log"; bad "events cleanup without twin ran"; }
check "events cleanup: an eb- statement with no Serverless twin is kept and says why" bash -c "[ \"\$(grep -c remove-permission '$FAKE_LOG')\" = 0 ] && grep -q 'no Serverless statement covers the same function, alias, principal and rule' '$TMP/e2o.log'"
# the Serverless statement belongs to ANOTHER rule: not a twin
jq -c --arg a "$RARN2" 'if .function=="usertracking-dev-track-event" and .qualifier=="live" then .data={Policy:(.data.Policy|fromjson|.Statement|=map(if (.Sid|startswith("eb-")|not) then .Condition.ArnLike["AWS:SourceArn"]=$a else . end)|tojson)} else . end' "$TMP/e1/raw/policies.jsonl" >"$TMP/e2/raw/policies.jsonl"
: >"$FAKE_LOG"
fakerun "$TMP/e2/raw" 111111111111 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e2p" --yes --confirm cleanup-usertracking-dev >"$TMP/e2p.log" 2>&1 || { cat "$TMP/e2p.log"; bad "events cleanup other rule ran"; }
check "events cleanup: a Serverless statement of another rule is not a twin" bash -c "[ \"\$(grep -c remove-permission '$FAKE_LOG')\" = 0 ]"
# guards still apply
: >"$FAKE_LOG"
refuse "events cleanup: refused on the prod account" fakerun "$TMP/e1/raw" 632258128187 UPDATE_COMPLETE "${UCL[@]}" --dir "$TMP/e3" --yes --confirm cleanup-usertracking-dev
refuse "events cleanup: refused before the first sls deploy" fakerun "$TMP/e1/raw" 111111111111 IMPORT_COMPLETE "${UCL[@]}" --dir "$TMP/e3" --yes --confirm cleanup-usertracking-dev
eq "events cleanup: no removal in the guard tests" 0 "$(calls remove-permission)"

# verify: each imported rule is ENABLED, has exactly one target to its alias and exactly one statement
vdir() { # vdir <name>: a work dir after the template of u1
  mkdir -p "$TMP/$1"; cp "$TMP/u1/resources-to-import.json" "$TMP/u1/imported-rules.json" "$UI" "$TMP/$1/"
  jq '{StackResourceSummaries: [.[] | {LogicalResourceId, ResourceStatus: "IMPORT_COMPLETE"}]}' "$TMP/u1/resources-to-import.json" >"$TMP/$1.res.json"
}
vrun() { # vrun <name> <raw> <stack status>
  FAKE_STACKRES="$TMP/$1.res.json" fakerun "$2" 111111111111 "$3" verify --service usertracking --region us-east-2 --dir "$TMP/$1" >"$TMP/$1.log" 2>&1
}
vdir v1
if vrun v1 "$UT/raw" IMPORT_COMPLETE; then ok "events verify: exit 0 for the usertracking fixtures"; else cat "$TMP/v1.log"; bad "events verify: exit 0 for the usertracking fixtures"; fi
check "events verify: state ENABLED" grep -q "PASS rule user-tracking-dev/$RULE (Usertrackingdevtrackeventrule1EventBridgeRule) state ENABLED" "$TMP/v1.log"
check "events verify: one target, to the alias" grep -q "PASS rule user-tracking-dev/$RULE .* targets: 1 (to usertracking-dev-track-event:live)" "$TMP/v1.log"
check "events verify: one permission statement on the alias" grep -q "PASS rule user-tracking-dev/$RULE .* permission statements on usertracking-dev-track-event:live: 1" "$TMP/v1.log"
mkdir -p "$TMP/v2raw"; cp -R "$UT/raw/." "$TMP/v2raw/"
jq -c '.rule.State="DISABLED"' "$UT/raw/events.jsonl" >"$TMP/v2raw/events.jsonl"
vdir v2; refuse "events verify: a DISABLED rule fails" vrun v2 "$TMP/v2raw" IMPORT_COMPLETE
check "events verify: says DISABLED" grep -q "FAIL rule .* state DISABLED" "$TMP/v2.log"
jq -c '.targets.Targets+=[{Id:"second",Arn:"arn:aws:lambda:us-east-2:111111111111:function:usertracking-dev-dlq-processor:live"}]' "$UT/raw/events.jsonl" >"$TMP/v2raw/events.jsonl"
vdir v3; refuse "events verify: two targets fail" vrun v3 "$TMP/v2raw" IMPORT_COMPLETE
check "events verify: says how many targets" grep -q "FAIL rule .* targets: 2, want exactly 1" "$TMP/v3.log"
jq -c '.targets.Targets[0].Arn="arn:aws:lambda:us-east-2:111111111111:function:usertracking-dev-track-event"' "$UT/raw/events.jsonl" >"$TMP/v2raw/events.jsonl"
vdir v4; refuse "events verify: a target that is not the alias fails" vrun v4 "$TMP/v2raw" IMPORT_COMPLETE
cp "$UT/raw/events.jsonl" "$TMP/v2raw/events.jsonl"
jq -c --arg sid "$SSID" 'if .function=="usertracking-dev-track-event" and .qualifier=="live" then .data={Policy:(.data.Policy|fromjson|.Statement|=[]|tojson)} else . end' "$UT/raw/policies.jsonl" >"$TMP/v2raw/policies.jsonl"
vdir v5; refuse "events verify: no permission statement fails" vrun v5 "$TMP/v2raw" IMPORT_COMPLETE
check "events verify: says 0 statements" grep -q "FAIL rule .* permission statements on usertracking-dev-track-event:live: 0" "$TMP/v5.log"
cp "$TMP/e1/raw/policies.jsonl" "$TMP/v2raw/policies.jsonl"
vdir v6
if vrun v6 "$TMP/v2raw" IMPORT_COMPLETE; then ok "events verify: right after the import an eb- statement next to the Serverless one is INFO, not a failure"; else cat "$TMP/v6.log"; bad "events verify: INFO for the eb- statement at IMPORT_COMPLETE"; fi
check "events verify: the INFO line gives the count (2) and says cleanup removes it" grep -q "INFO rule .* permission statements on usertracking-dev-track-event:live: 2 (one is a draft-deploy eb- statement" "$TMP/v6.log"
vdir v7; refuse "events verify: after the first sls deploy (UPDATE_COMPLETE) two statements fail" vrun v7 "$TMP/v2raw" UPDATE_COMPLETE
check "events verify: says 2 statements, 1 of them eb-" grep -q "FAIL rule .* permission statements on usertracking-dev-track-event:live: 2 (eb-: 1), want exactly 1" "$TMP/v7.log"

# 13. close-ledger: the last step runs `draft-deploy exit` with an explicit stack name, and only when it is safe
cat >"$TMP/fakebin/draft-deploy" <<'FAKE'
#!/bin/bash
echo "draft-deploy $*" >>"$FAKE_LOG"
exit "${FAKE_DD_RC:-0}"
FAKE
chmod +x "$TMP/fakebin/draft-deploy"
CLG=(close-ledger --service platform-test --region us-east-2 --state-table draft_deploy_state --package-bucket draft-deploy-packages-dev)
: >"$FAKE_LOG"
refuse "close-ledger: refuses without --yes" fakerun "$PT/raw" 111111111111 UPDATE_COMPLETE "${CLG[@]}" --dir "$TMP/cg1"
eq "close-ledger: nothing was run without --yes" 0 "$(calls 'draft-deploy exit')"
refuse "close-ledger: refuses while the stack is not stable" fakerun "$PT/raw" 111111111111 UPDATE_IN_PROGRESS "${CLG[@]}" --dir "$TMP/cg2" --yes
refuse "close-ledger: refuses when there is no stack" fakerun "$PT/raw" 111111111111 NONE "${CLG[@]}" --dir "$TMP/cg3" --yes
refuse "close-ledger: refuses without a state table" fakerun "$PT/raw" 111111111111 UPDATE_COMPLETE close-ledger --service platform-test --region us-east-2 --package-bucket b --dir "$TMP/cg4" --yes
refuse "close-ledger: refuses without a package bucket" fakerun "$PT/raw" 111111111111 UPDATE_COMPLETE close-ledger --service platform-test --region us-east-2 --state-table t --dir "$TMP/cg5" --yes
refuse "close-ledger: refuses a stage other than dev without --allow-stage" fakerun "$PT/raw" 111111111111 UPDATE_COMPLETE "${CLG[@]}" --stage feature --dir "$TMP/cg6" --yes
refuse "close-ledger: refuses the prod account without the prod switches" fakerun "$PT/raw" 632258128187 UPDATE_COMPLETE "${CLG[@]}" --dir "$TMP/cg7" --yes
refuse "close-ledger: refuses when the binary is not there" env DRAFT_DEPLOY_BIN=/nonexistent/draft-deploy bash -c "$(declare -f fakerun); TMP='$TMP' SCRIPT='$SCRIPT'; fakerun '$PT/raw' 111111111111 UPDATE_COMPLETE close-ledger --service platform-test --region us-east-2 --state-table t --package-bucket b --dir '$TMP/cg8' --yes"
eq "close-ledger: none of the refusals ran draft-deploy exit" 0 "$(calls 'draft-deploy exit')"
fakerun "$PT/raw" 111111111111 UPDATE_COMPLETE "${CLG[@]}" --dir "$TMP/cg9" --yes >"$TMP/cg9.log" 2>&1 || { cat "$TMP/cg9.log"; bad "close-ledger ran"; }
eq "close-ledger: runs draft-deploy exit exactly once" 1 "$(calls 'draft-deploy exit')"
check "close-ledger: passes the service, stage and the default stack name" grep -q "draft-deploy exit --service-name platform-test --stage dev --stack-name platform-test-dev " "$FAKE_LOG"
check "close-ledger: passes the state table, the bucket and the region" grep -q -- "--state-table draft_deploy_state --package-bucket draft-deploy-packages-dev --region us-east-2" "$FAKE_LOG"
check "close-ledger: says the service is marked exited" grep -q "close-ledger done: platform-test/dev is marked exited" "$TMP/cg9.log"
check "close-ledger: writes the phase to the timings" grep -q "close-ledger" "$TMP/cg9/timings.tsv"
: >"$FAKE_LOG"
fakerun "$PT/raw" 111111111111 IMPORT_COMPLETE "${CLG[@]}" --stack custom-stack --dir "$TMP/cg10" --yes >"$TMP/cg10.log" 2>&1 || { cat "$TMP/cg10.log"; bad "close-ledger with --stack ran"; }
check "close-ledger: an explicit --stack is passed as --stack-name" grep -q -- "--stack-name custom-stack " "$FAKE_LOG"
refuse "close-ledger: a refusal of draft-deploy exit fails the step" env FAKE_DD_RC=1 bash -c "$(declare -f fakerun); TMP='$TMP' SCRIPT='$SCRIPT' PT='$PT'; fakerun '$PT/raw' 111111111111 UPDATE_COMPLETE close-ledger --service platform-test --region us-east-2 --state-table t --package-bucket b --dir '$TMP/cg11' --yes"

echo
echo "passed $PASS, failed $FAILN"
[ "$FAILN" = 0 ]
