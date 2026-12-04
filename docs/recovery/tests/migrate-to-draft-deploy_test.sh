#!/usr/bin/env bash
# Tests of docs/recovery/migrate-to-draft-deploy.sh (retain, check-retain) with a fake `aws` that keeps the stack in a
# directory: update-stack replaces the template, so the whole flow runs without AWS. Run: bash docs/recovery/tests/migrate-to-draft-deploy_test.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$HERE/../migrate-to-draft-deploy.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/migrate-test.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

FAKE="$TMP/fake"
mkdir -p "$TMP/bin" "$FAKE"
cat >"$TMP/bin/aws" <<'FAKEAWS'
#!/bin/bash
# State in $FAKE: template.json (object), stack.json (a Stack), resources.json, account (default 111111111111), calls.txt.
echo "$*" >>"$FAKE/calls.txt"
args=" $* "
case "$args" in
  *" sts get-caller-identity "*) cat "$FAKE/account" 2>/dev/null || echo 111111111111 ;;
  *" cloudformation describe-stacks "*) jq -n --slurpfile s "$FAKE/stack.json" '{Stacks: $s}' ;;
  *" cloudformation get-template "*)
    if [ -e "$FAKE/template-as-string" ]; then jq '{TemplateBody: tojson}' "$FAKE/template.json"; else jq '{TemplateBody: .}' "$FAKE/template.json"; fi ;;
  *" cloudformation list-stack-resources "*) cat "$FAKE/resources.json" ;;
  *" s3 cp "*) mkdir -p "$FAKE/s3"
    while [ "$1" != cp ]; do shift; done
    cp "$2" "$FAKE/s3/object.json" ;;
  *" cloudformation update-stack "*)
    [ ! -e "$FAKE/deny" ] || { echo "An error occurred (AccessDenied) when calling the UpdateStack operation: not authorized" >&2; exit 254; }
    if [ -e "$FAKE/noop" ]; then echo "An error occurred (ValidationError) when calling the UpdateStack operation: No updates are to be performed." >&2; exit 254; fi
    for a in "$@"; do
      case "$a" in
        file://*) cp "${a#file://}" "$FAKE/template.json" ;;
        https://*) cp "$FAKE/s3/object.json" "$FAKE/template.json" ;;
      esac
    done
    if [ -e "$FAKE/mutate-on-update" ]; then jq '.Resources.Fn.Properties.MemorySize = 999' "$FAKE/template.json" >"$FAKE/t" && mv "$FAKE/t" "$FAKE/template.json"; fi
    # What a policy-only update does to the resources, per flag: a status moves CREATE_COMPLETE -> UPDATE_COMPLETE, an id changes
    # (the resource was replaced), a resource appears or disappears.
    if [ -e "$FAKE/status-flip" ]; then jq '.StackResourceSummaries |= map(.ResourceStatus = "UPDATE_COMPLETE")' "$FAKE/resources.json" >"$FAKE/r" && mv "$FAKE/r" "$FAKE/resources.json"; fi
    if [ -e "$FAKE/replace-id" ]; then jq '.StackResourceSummaries |= map(if .LogicalResourceId == "Role" then .PhysicalResourceId = "role-2" else . end)' "$FAKE/resources.json" >"$FAKE/r" && mv "$FAKE/r" "$FAKE/resources.json"; fi
    if [ -e "$FAKE/add-resource" ]; then jq '.StackResourceSummaries += [{"LogicalResourceId":"Extra","PhysicalResourceId":"extra-1","ResourceStatus":"CREATE_COMPLETE"}]' "$FAKE/resources.json" >"$FAKE/r" && mv "$FAKE/r" "$FAKE/resources.json"; fi
    if [ -e "$FAKE/drop-resource" ]; then jq '.StackResourceSummaries |= map(select(.LogicalResourceId != "Rule"))' "$FAKE/resources.json" >"$FAKE/r" && mv "$FAKE/r" "$FAKE/resources.json"; fi
    jq '.StackStatus = "UPDATE_COMPLETE"' "$FAKE/stack.json" >"$FAKE/s" && mv "$FAKE/s" "$FAKE/stack.json" ;;
  *" cloudformation wait stack-update-complete "*) [ ! -e "$FAKE/wait-fails" ] ;;
  *) echo "unexpected aws call: $*" >&2; exit 99 ;;
esac
FAKEAWS
chmod +x "$TMP/bin/aws"
export PATH="$TMP/bin:$PATH" FAKE

PASS=0; FAILN=0
ok() { PASS=$((PASS + 1)); echo "ok   $1"; }
bad() { FAILN=$((FAILN + 1)); echo "FAIL $1"; }
check() { local n="$1"; shift; if "$@" >/dev/null 2>&1; then ok "$n"; else bad "$n"; fi; }
refuse() { local n="$1"; shift; if "$@" >/dev/null 2>&1; then bad "$n"; else ok "$n"; fi; }

# A stack of 3 resources: none Retain, one with only DeletionPolicy.
reset() {
  rm -rf "$FAKE" "$TMP/work"; mkdir -p "$FAKE"
  cat >"$FAKE/template.json" <<'T'
{"AWSTemplateFormatVersion":"2010-09-09","Parameters":{"Stage":{"Type":"String"}},
 "Resources":{
  "Fn":{"Type":"AWS::Lambda::Function","Properties":{"MemorySize":128}},
  "Role":{"Type":"AWS::IAM::Role","DeletionPolicy":"Retain","Properties":{}},
  "Rule":{"Type":"AWS::Events::Rule","DeletionPolicy":"Delete","UpdateReplacePolicy":"Delete","Properties":{}}}}
T
  echo '{"StackName":"svc-dev","StackStatus":"UPDATE_COMPLETE","Parameters":[{"ParameterKey":"Stage","ParameterValue":"dev"}],"Capabilities":["CAPABILITY_IAM","CAPABILITY_NAMED_IAM"]}' >"$FAKE/stack.json"
  echo '{"StackResourceSummaries":[{"LogicalResourceId":"Fn","PhysicalResourceId":"svc-dev-fn","ResourceStatus":"UPDATE_COMPLETE"},{"LogicalResourceId":"Role","PhysicalResourceId":"role-1","ResourceStatus":"CREATE_COMPLETE"},{"LogicalResourceId":"Rule","PhysicalResourceId":"rule-1","ResourceStatus":"CREATE_COMPLETE"}]}' >"$FAKE/resources.json"
}
run() { bash "$SCRIPT" "$@" --service svc --region us-east-2 --dir "$TMP/work"; }
calls() { grep -c "$1" "$FAKE/calls.txt" 2>/dev/null || true; }
eq() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi; }

# 1. check-retain fails on a stack that is not Retain, and names what is not
reset
refuse "check-retain: fails when resources are not Retain" run check-retain
run check-retain >"$TMP/c.out" 2>&1 || true
check "check-retain: names Fn (no policies) and Role (no UpdateReplacePolicy) and Rule (Delete)" bash -c "grep -q 'Fn AWS::Lambda::Function' '$TMP/c.out' && grep -q 'Role AWS::IAM::Role' '$TMP/c.out' && grep -q 'Rule AWS::Events::Rule' '$TMP/c.out'"
eq "check-retain: changes nothing (no update-stack)" 0 "$(calls update-stack)"

# 2. retain without --yes refuses before any write
reset
code=0; run retain >"$TMP/r.out" 2>&1 || code=$?
eq "retain: exit 2 without --yes" 2 "$code"
eq "retain: no update-stack without --yes" 0 "$(calls update-stack)"

# 3. retain end to end
reset
run retain --yes >"$TMP/r.out" 2>&1 || { cat "$TMP/r.out"; bad "retain ran"; }
check "retain: every resource has both policies afterwards" jq -e '[.Resources[]|.DeletionPolicy,.UpdateReplacePolicy]|all(.=="Retain")' "$FAKE/template.json"
check "retain: nothing but the policies changed (properties and types intact)" jq -e '.Resources.Fn.Properties.MemorySize==128 and .Resources.Fn.Type=="AWS::Lambda::Function" and .Parameters.Stage.Type=="String"' "$FAKE/template.json"
eq "retain: one update-stack" 1 "$(calls update-stack)"
check "retain: parameters with UsePreviousValue" grep -q 'ParameterKey=Stage,UsePreviousValue=true' "$FAKE/calls.txt"
check "retain: same capabilities as the stack" grep -q 'capabilities CAPABILITY_IAM CAPABILITY_NAMED_IAM' "$FAKE/calls.txt"
check "retain: inline template body (small)" grep -q 'template-body file://' "$FAKE/calls.txt"
check "retain: verification printed OK" grep -q 'OK: retain set and verified' "$TMP/r.out"
check "retain: the templates are in files scrub deletes (cloudformation-template-*.json)" bash -c "ls '$TMP/work'/cloudformation-template-*.json | grep -q before-retain"
check "check-retain: passes after retain" run check-retain

# 4. idempotent: all Retain already -> no update-stack
run retain --yes >"$TMP/r2.out" 2>&1 || bad "retain twice ran"
eq "retain again: still one update-stack" 1 "$(calls update-stack)"
check "retain again: says there is nothing to update" grep -q 'nothing to update' "$TMP/r2.out"

# 5. stack status not updatable
reset; jq '.StackStatus="UPDATE_IN_PROGRESS"' "$FAKE/stack.json" >"$FAKE/s" && mv "$FAKE/s" "$FAKE/stack.json"
refuse "retain: refuses a stack that is UPDATE_IN_PROGRESS" run retain --yes
eq "retain: no update-stack on a busy stack" 0 "$(calls update-stack)"
reset; jq '.StackStatus="UPDATE_ROLLBACK_COMPLETE"' "$FAKE/stack.json" >"$FAKE/s" && mv "$FAKE/s" "$FAKE/stack.json"
check "retain: UPDATE_ROLLBACK_COMPLETE is updatable" run retain --yes

# 6. template as a JSON string (older CLI) works; YAML text is refused
reset; touch "$FAKE/template-as-string"
check "retain: TemplateBody as a JSON string" run retain --yes
reset; printf 'x: [' >"$FAKE/template.json"; touch "$FAKE/template-as-string"
refuse "retain: a template that is not JSON is refused" run retain --yes

# 7. a template over 51200 bytes goes through S3, and needs the bucket
reset
jq '.Resources.Fn.Properties.Pad = ("x" * 52000)' "$FAKE/template.json" >"$FAKE/t" && mv "$FAKE/t" "$FAKE/template.json"
refuse "retain: a big template without --template-bucket is refused" run retain --yes
eq "retain: nothing written for the refused big template" 0 "$(calls update-stack)"
check "retain: a big template with --template-bucket" run retain --yes --template-bucket my-bucket
check "retain: uploaded to the bucket and updated by URL" bash -c "grep -q 's3 cp .* s3://my-bucket/migrate/svc-dev-retain-' '$FAKE/calls.txt' && grep -q 'template-url https://my-bucket.s3.us-east-2.amazonaws.com/migrate/' '$FAKE/calls.txt'"
check "retain: big template ends Retain" jq -e '[.Resources[]|.DeletionPolicy]|all(.=="Retain")' "$FAKE/template.json"

# 8. update-stack errors
reset; touch "$FAKE/deny"
refuse "retain: AccessDenied fails" run retain --yes
run retain --yes >"$TMP/d.out" 2>&1 || true
check "retain: AccessDenied names cloudformation:UpdateStack" grep -q 'cloudformation:UpdateStack' "$TMP/d.out"
reset; touch "$FAKE/wait-fails"
refuse "retain: a failed wait fails" run retain --yes
reset; touch "$FAKE/noop"
run retain --yes >"$TMP/n.out" 2>&1 || true
check "retain: 'No updates' is not an error but verification then fails (still not Retain)" bash -c "grep -q 'no updates to perform' '$TMP/n.out' && grep -q 'do NOT delete the stack' '$TMP/n.out'"

# 9. the verification catches a change that is not a policy
reset; touch "$FAKE/mutate-on-update"
code=0; run retain --yes >"$TMP/m.out" 2>&1 || code=$?
if [ "$code" != 0 ]; then ok "retain: fails when the template changed in something other than the policies"; else bad "retain: fails when the template changed in something other than the policies"; fi
check "retain: says do NOT delete the stack" grep -q 'do NOT delete the stack' "$TMP/m.out"

# 9b. the comparison before and after is by physical id and existence, never by status (DEV-1016): a policy-only update moves a
# resource from CREATE_COMPLETE to UPDATE_COMPLETE (ServerlessDeploymentBucketPolicy did) and that is fine.
reset; touch "$FAKE/status-flip"
run retain --yes >"$TMP/s.out" 2>&1 || { cat "$TMP/s.out"; bad "retain: statuses that change are not a failure"; }
check "retain: passes when the ids are equal and the statuses differ" grep -q 'OK: retain set and verified' "$TMP/s.out"
check "retain: says the resources and ids are the same" grep -q 'PASS same resources and same physical ids' "$TMP/s.out"
reset; touch "$FAKE/replace-id"
code=0; run retain --yes >"$TMP/i.out" 2>&1 || code=$?
check "retain: fails when a physical id changes" bash -c "[ '$code' != 0 ] && grep -q 'do NOT delete the stack' '$TMP/i.out'"
reset; touch "$FAKE/add-resource"
code=0; run retain --yes >"$TMP/a.out" 2>&1 || code=$?
check "retain: fails when a resource is added" bash -c "[ '$code' != 0 ] && grep -q 'do NOT delete the stack' '$TMP/a.out'"
reset; touch "$FAKE/drop-resource"
code=0; run retain --yes >"$TMP/x.out" 2>&1 || code=$?
check "retain: fails when a resource is removed" bash -c "[ '$code' != 0 ] && grep -q 'do NOT delete the stack' '$TMP/x.out'"
reset; touch "$FAKE/status-flip"; jq '.StackStatus="UPDATE_IN_PROGRESS"' "$FAKE/stack.json" >"$FAKE/s" && mv "$FAKE/s" "$FAKE/stack.json"
refuse "retain: the stack-level status check stays (UPDATE_IN_PROGRESS refused)" run retain --yes

# 10. guards
reset
refuse "guard: stage prod refused" env -u MIGRATE_ALLOW_PROD bash "$SCRIPT" check-retain --service svc --region us-east-2 --stage prod --dir "$TMP/g1"
refuse "guard: --allow-stage prod without MIGRATE_ALLOW_PROD refused" env -u MIGRATE_ALLOW_PROD bash "$SCRIPT" check-retain --service svc --region us-east-2 --stage prod --allow-stage prod --dir "$TMP/g2"
echo 632258128187 >"$FAKE/account"
refuse "guard: the prod account is refused on dev" run check-retain
rm -f "$FAKE/account"
refuse "cli: --service is required" bash "$SCRIPT" retain --region us-east-2
refuse "cli: --region is required" env -u AWS_REGION -u AWS_DEFAULT_REGION -u REGION bash "$SCRIPT" retain --service svc
refuse "cli: unknown command" run bogus
check "cli: help prints the usage" bash -c "bash '$SCRIPT' help | grep -q 'check-retain'"

echo
echo "$PASS passed, $FAILN failed"
[ "$FAILN" -eq 0 ]
