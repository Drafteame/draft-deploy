#!/usr/bin/env bash
# migrate-to-draft-deploy.sh: steps of the migration of ONE service from Serverless to draft-deploy
# (docs/recovery/runbook-serverless-onboarding.md). Run by ONE person; nothing here is run by CI or an agent.
#
# Usage:
#   migrate-to-draft-deploy.sh <command> --service S [--stage dev] --region R [--profile P] [--dir D] [options]
#
# Commands:
#   retain        MUTATES (update-stack). Sets DeletionPolicy and UpdateReplacePolicy Retain on EVERY resource of the
#                 deployed stack, with no plugin, branch or Serverless deploy (DEV-966):
#                   1. get-template (Original) of the deployed stack, and the stack parameters and capabilities.
#                   2. adds both policies to every resource. A resource that already has both is left alone; with all of
#                      them set the command changes nothing and says so.
#                   3. update-stack with that template, every parameter UsePreviousValue and the same capabilities. No
#                      resource changes, so CloudFormation does not touch code or configuration. A template over 51200
#                      bytes goes through S3 (--template-bucket).
#                   4. waits, then runs check-retain and compares the physical ids of the resources before and after.
#                 Needs --yes. The role needs cloudformation:UpdateStack (and s3:PutObject on the bucket for big templates).
#   check-retain  READ. Fails unless the stack is CREATE/UPDATE_COMPLETE and EVERY resource of the deployed template has
#                 DeletionPolicy and UpdateReplacePolicy Retain. Run it right before deleting the stack: only then may it go.
#
# Options: --yes, --allow-stage S (any stage but dev; a prod stage ALSO needs MIGRATE_ALLOW_PROD=1), --stack NAME (default
#   <service>-<stage>), --template-bucket B (env MIGRATE_TEMPLATE_BUCKET).
# Environment: AWS_PROFILE, AWS_REGION / AWS_DEFAULT_REGION / REGION, MIGRATE_SERVICE, MIGRATE_STAGE, MIGRATE_DIR,
#   MIGRATE_ALLOW_PROD, MIGRATE_TEMPLATE_BUCKET.
#
# The work dir holds the deployed template, which can hold resolved values: it is named cloudformation-template-*.json, so
# `exit-to-serverless.sh scrub` deletes it; delete it yourself when you are done.
# Written for bash 3.2 (macOS): no mapfile, no associative arrays, no sed -i. The tests (docs/recovery/tests) use a fake
# `aws`; the real rehearsal is DEV-969.

set -euo pipefail

PROD_ACCOUNT_ID="632258128187"
MAX_INLINE_TEMPLATE=51200

die() { echo "ERROR: $*" >&2; exit 1; }
say() { echo "[$(date -u +%H:%M:%S)] $*"; }

guard_stage() {
  if [ "$STAGE" = "dev" ]; then return 0; fi
  [ "$ALLOW_STAGE" = "$STAGE" ] || die "stage '$STAGE' refused: this script works on dev only. Pass --allow-stage $STAGE to say you mean it."
  case "$STAGE" in
    prod | production | prd) [ "${MIGRATE_ALLOW_PROD:-}" = "1" ] || die "stage '$STAGE' refused: prod also needs MIGRATE_ALLOW_PROD=1." ;;
  esac
}

guard_account() {
  local account
  account="$("${AWS[@]}" sts get-caller-identity --query Account --output text)"
  if [ "$account" = "$PROD_ACCOUNT_ID" ]; then
    { [ "${MIGRATE_ALLOW_PROD:-}" = "1" ] && [ "$ALLOW_STAGE" = "$STAGE" ]; } ||
      die "account $account is production: needs --allow-stage $STAGE and MIGRATE_ALLOW_PROD=1."
  fi
  say "account=$account region=$REGION stage=$STAGE service=$SERVICE stack=$STACK"
}

require_yes() {
  echo "This command MUTATES AWS. It will:"
  local l
  for l in "$@"; do echo "  - $l"; done
  if [ "$YES" != 1 ]; then
    echo "Refusing to run without --yes." >&2
    exit 2
  fi
}

# ---------------------------------------------------------------- jq programs

# The deployed template as an object. get-template returns TemplateBody as an object (JSON) or a string (YAML or
# JSON text); only JSON is handled: Serverless produces JSON.
jq_template_body() { cat <<'JQ'
.TemplateBody | if type == "string" then fromjson else . end
JQ
}

# Adds both policies to every resource.
jq_add_retain() { cat <<'JQ'
.Resources |= with_entries(.value += {DeletionPolicy: "Retain", UpdateReplacePolicy: "Retain"})
JQ
}

# Logical ids that do not have both policies yet, one per line as "<id> <type>".
jq_not_retained() { cat <<'JQ'
.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain" or .value.UpdateReplacePolicy != "Retain")
  | "\(.key) \(.value.Type)"
JQ
}

# The template without the two policies: used to prove nothing else changed.
jq_without_policies() { cat <<'JQ'
.Resources |= map_values(del(.DeletionPolicy, .UpdateReplacePolicy))
JQ
}

# logical id -> physical id of every resource, from list-stack-resources. The status is NOT part of it: a policy-only
# update moves a resource from CREATE_COMPLETE to UPDATE_COMPLETE, which says nothing about the resource having been replaced.
jq_physical_ids() { cat <<'JQ'
[.StackResourceSummaries[] | {k: .LogicalResourceId, v: .PhysicalResourceId}] | sort_by(.k)
JQ
}

run_jq() { # run_jq <program-function> jq-args... (the program goes through a file: stdin carries the data)
  local prog="$1" f rc=0
  shift
  f="$(mktemp "${TMPDIR:-/tmp}/migrate-jq.XXXXXX")"
  "$prog" >"$f"
  jq -f "$f" "$@" || rc=$?
  rm -f "$f"
  return "$rc"
}

# ---------------------------------------------------------------- AWS reads

stack_json() { "${AWS[@]}" cloudformation describe-stacks --stack-name "$STACK" --output json | jq '.Stacks[0]'; }

get_template() { # get_template <outfile>: the deployed (Original) template as JSON
  "${AWS[@]}" cloudformation get-template --stack-name "$STACK" --template-stage Original --output json >"$1.raw"
  run_jq jq_template_body <"$1.raw" >"$1" 2>/dev/null || die "the deployed template is not JSON (a YAML template is not handled: set Retain by hand)"
  rm -f "$1.raw"
}

physical_ids() { # physical_ids <outfile>
  "${AWS[@]}" cloudformation list-stack-resources --stack-name "$STACK" --output json | run_jq jq_physical_ids -c >"$1"
}

# ---------------------------------------------------------------- commands

# Prints one FAIL line per problem and returns 1 if there is any. Reads the template into $1.
check_retain() {
  local file="$1" status fails=0 line
  status="$(stack_json | jq -r '.StackStatus')"
  case "$status" in
    CREATE_COMPLETE | UPDATE_COMPLETE) echo "PASS stack status $status" ;;
    *) echo "FAIL stack status $status (want CREATE_COMPLETE or UPDATE_COMPLETE)"; fails=$((fails + 1)) ;;
  esac
  get_template "$file"
  local total
  total="$(jq '.Resources | length' "$file")"
  [ "$total" -gt 0 ] || { echo "FAIL the deployed template has no resources"; return 1; }
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    echo "FAIL not Retain (both policies): $line"
    fails=$((fails + 1))
  done < <(run_jq jq_not_retained -r <"$file")
  [ "$fails" -gt 0 ] || echo "PASS $total of $total resources have DeletionPolicy and UpdateReplacePolicy Retain"
  [ "$fails" -eq 0 ]
}

cmd_check_retain() {
  guard_account
  check_retain "$DIR/cloudformation-template-check.json" || die "the stack is NOT safe to delete: not every resource is Retain"
  say "OK: every resource is Retain; the stack may be deleted"
}

cmd_retain() {
  guard_account
  local before="$DIR/cloudformation-template-before-retain.json" after="$DIR/cloudformation-template-retain.json"
  local stack status
  stack="$(stack_json)"
  status="$(jq -r '.StackStatus' <<<"$stack")"
  case "$status" in
    CREATE_COMPLETE | UPDATE_COMPLETE | UPDATE_ROLLBACK_COMPLETE) ;;
    *) die "the stack is $status: it cannot be updated now (want CREATE_COMPLETE, UPDATE_COMPLETE or UPDATE_ROLLBACK_COMPLETE)" ;;
  esac
  get_template "$before"
  local pending total
  total="$(jq '.Resources | length' "$before")"
  [ "$total" -gt 0 ] || die "the deployed template has no resources"
  pending="$(run_jq jq_not_retained -r <"$before")"
  if [ -z "$pending" ]; then
    say "all $total resources already have DeletionPolicy and UpdateReplacePolicy Retain: nothing to update"
    check_retain "$DIR/cloudformation-template-check.json"
    return
  fi
  run_jq jq_add_retain -c <"$before" >"$after"
  local size use_s3=0
  size="$(wc -c <"$after" | tr -d ' ')"
  if [ "$size" -gt "$MAX_INLINE_TEMPLATE" ]; then
    use_s3=1
    [ -n "$TEMPLATE_BUCKET" ] || die "the template is $size bytes (over $MAX_INLINE_TEMPLATE): pass --template-bucket (or MIGRATE_TEMPLATE_BUCKET)"
  fi
  local params=() caps=() p c
  while IFS= read -r p; do [ -z "$p" ] || params+=("ParameterKey=$p,UsePreviousValue=true"); done < <(jq -r '.Parameters // [] | .[].ParameterKey' <<<"$stack")
  while IFS= read -r c; do [ -z "$c" ] || caps+=("$c"); done < <(jq -r '.Capabilities // [] | .[]' <<<"$stack")
  require_yes \
    "set DeletionPolicy and UpdateReplacePolicy Retain on $(echo "$pending" | wc -l | tr -d ' ') of $total resources of stack $STACK ($status)" \
    "update-stack with that template, ${#params[@]} parameter(s) UsePreviousValue, capabilities: ${caps[*]:-none}$([ "$use_s3" = 1 ] && echo ", template through s3://$TEMPLATE_BUCKET")" \
    "no resource is replaced or modified; only the policies change"
  physical_ids "$DIR/physical-ids-before.json"
  local args=(cloudformation update-stack --stack-name "$STACK")
  if [ "$use_s3" = 1 ]; then
    local key
    key="migrate/$STACK-retain-$(date +%s).json"
    "${AWS[@]}" s3 cp "$after" "s3://$TEMPLATE_BUCKET/$key" >/dev/null
    args+=(--template-url "https://$TEMPLATE_BUCKET.s3.$REGION.amazonaws.com/$key")
  else
    args+=(--template-body "file://$after")
  fi
  [ "${#params[@]}" -eq 0 ] || args+=(--parameters "${params[@]}")
  [ "${#caps[@]}" -eq 0 ] || args+=(--capabilities "${caps[@]}")
  say "update-stack"
  local err
  if ! err="$("${AWS[@]}" "${args[@]}" 2>&1)"; then
    case "$err" in
      *"No updates are to be performed"*) say "CloudFormation: no updates to perform" ;;
      *AccessDenied* | *"not authorized"*) die "the role cannot run cloudformation:UpdateStack (or s3:PutObject on the bucket): $err" ;;
      *) die "update-stack failed: $err" ;;
    esac
  else
    say "waiting for the stack update"
    "${AWS[@]}" cloudformation wait stack-update-complete --stack-name "$STACK" || die "the stack update did not complete: read the stack events, and check the status before anything else"
  fi
  verify_after "$before"
}

# Same resources with the same physical ids, only the policies changed, and check-retain passes.
verify_after() {
  local before="$1" fails=0
  physical_ids "$DIR/physical-ids-after.json"
  if cmp -s "$DIR/physical-ids-before.json" "$DIR/physical-ids-after.json"; then
    echo "PASS same resources and same physical ids"
  else
    echo "FAIL a resource was added or removed, or a physical id changed: compare $DIR/physical-ids-before.json and physical-ids-after.json"
    fails=$((fails + 1))
  fi
  check_retain "$DIR/cloudformation-template-after-retain.json" || fails=$((fails + 1))
  if [ "$(run_jq jq_without_policies -S -c <"$before")" = "$(run_jq jq_without_policies -S -c <"$DIR/cloudformation-template-after-retain.json")" ]; then
    echo "PASS the template changed only in the two policies"
  else
    echo "FAIL the template changed in something other than the two policies"
    fails=$((fails + 1))
  fi
  [ "$fails" -eq 0 ] || die "verification failed: do NOT delete the stack"
  say "OK: retain set and verified; the stack may be deleted (run check-retain again right before deleting)"
}

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }

main() {
  local cmd="${1:-help}"
  [ $# -eq 0 ] || shift
  SERVICE="${MIGRATE_SERVICE:-}"; STAGE="${MIGRATE_STAGE:-dev}"; PROFILE="${AWS_PROFILE:-}"
  REGION="${AWS_REGION:-${AWS_DEFAULT_REGION:-${REGION:-}}}"
  DIR="${MIGRATE_DIR:-}"; YES=0; ALLOW_STAGE=""; STACK=""; TEMPLATE_BUCKET="${MIGRATE_TEMPLATE_BUCKET:-}"
  while [ $# -gt 0 ]; do
    case "$1" in
      --service) SERVICE="${2:?}"; shift 2 ;;
      --stage) STAGE="${2:?}"; shift 2 ;;
      --region) REGION="${2:?}"; shift 2 ;;
      --profile) PROFILE="${2:?}"; shift 2 ;;
      --dir) DIR="${2:?}"; shift 2 ;;
      --stack) STACK="${2:?}"; shift 2 ;;
      --yes) YES=1; shift ;;
      --allow-stage) ALLOW_STAGE="${2:?}"; shift 2 ;;
      --template-bucket) TEMPLATE_BUCKET="${2:?}"; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done
  case "$cmd" in help | -h | --help) usage; return 0 ;; esac
  [ -n "$SERVICE" ] || die "--service (or MIGRATE_SERVICE) is required"
  case "$cmd" in retain | check-retain) ;; *) die "unknown command: $cmd (see --help)" ;; esac
  guard_stage
  [ -n "$REGION" ] || die "--region (or AWS_REGION) is required"
  [ -n "$STACK" ] || STACK="$SERVICE-$STAGE"
  [ -n "$DIR" ] || DIR="./migrate-$SERVICE-$STAGE"
  mkdir -p "$DIR"
  export AWS_PAGER=""
  export AWS_MAX_ATTEMPTS="${AWS_MAX_ATTEMPTS:-12}" AWS_RETRY_MODE="${AWS_RETRY_MODE:-adaptive}"
  AWS=(aws --region "$REGION")
  [ -z "$PROFILE" ] || AWS+=(--profile "$PROFILE")
  case "$cmd" in
    retain) cmd_retain ;;
    check-retain) cmd_check_retain ;;
  esac
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
