#!/usr/bin/env bash
# exit-to-serverless.sh: INSURANCE for level 3 of the exit plan (docs/recovery/runbook-exit.md, section 4).
#
# What it is: a script for ONE service, run by ONE person, to move that service from draft-deploy back under a
# CloudFormation stack that Serverless can deploy, by CloudFormation resource import. It is not a product: there
# is no reusable workflow and no generic template cutting. The steps that still need judgement are listed in the
# runbook (section 4.7). Nothing here is run by CI or an agent.
#
# Usage:
#   exit-to-serverless.sh <command> --service S [--stage dev] [--region R] [--profile P] [--dir D] [options]
#
# Commands:
#   inventory    READ. Describes what exists in AWS for the service and writes <dir>/inventory.json.
#   template     LOCAL (no AWS). Cuts the template a human produced with `sls package` for the SAME commit and stage
#                (--sls-template .serverless/cloudformation-template-update-stack.json) down to the importable
#                resources that exist: DeletionPolicy Retain, Alias FunctionVersion = the live literal version,
#                Version resources dropped. Writes <dir>/import-template.json, <dir>/resources-to-import.json and
#                <dir>/template-report.txt. Add --strict to fail when an importable resource could not be matched.
#                Two cases that draft-deploy makes ambiguous are resolved by rule (listed under "Resolved by rule" in the
#                report, with what stays live under "Left live and unmanaged"):
#                  - ApiGatewayV2::Integration: draft-deploy creates ONE integration PER ROUTE, Serverless ONE per
#                    function. When several live integrations point at the same function (and alias), the one targeted
#                    by the route that sorts FIRST by RouteKey is imported (ties: the lowest integration id). The
#                    others stay live and unmanaged; the routes keep their Target Ref to the template integration and
#                    the first sls deploy points them at the imported one.
#                  - Lambda::Permission: statements whose sid starts with `draft-deploy-` are never imported. If
#                    exactly one other statement matches (function, alias, principal), it is imported; two or more
#                    stay ambiguous, as for every other resource type.
#                Every other ambiguous case is NOT resolved: it is reported and, when something points at it, the
#                command stops. The import template keeps the properties as `sls package` produced them, including
#                function environment values: it holds resolved values (see scrub).
#   changeset    MUTATES (creates a stack in REVIEW_IN_PROGRESS and an IMPORT change set; no resource changes).
#                Needs --yes. Then describes the change set and FAILS if any change is not `Import`.
#   execute      MUTATES (the import). Needs --yes. Re-checks the change set, executes it, waits for IMPORT_COMPLETE.
#   drift        Starts a stack drift detection (no resource changes) and prints what differs.
#   scrub        LOCAL. Deletes from <dir> every file that can hold resolved values (import-template*.json,
#                *.from-script.json, cloudformation-template*.json, serverless-state.json, template-result.json) and
#                redacts raw/functions.json. Needs --yes. Run it when the rehearsal is over.
#   cleanup      MUTATES (deletes). Run AFTER the first sls deploy (stack UPDATE_COMPLETE). Reads the API, routes,
#                integrations and policies again from AWS and deletes only what draft-deploy left unused: an
#                integration that NO route references and whose function has another integration that a route does
#                reference; a `draft-deploy-` permission statement whose function, alias, principal and API are also
#                covered by a Serverless statement. Prints what it will delete. Needs --yes AND
#                --confirm cleanup-<service>-<stage>. Writes each step to the timings.
#   verify       READ. Stack status, every imported resource present, alias versions, optional --url health check.
#   cut-start    Marker: the service is frozen (start of the service cut).
#   cut-end      Marker: first healthy request after the import AND the first Serverless deploy. Prints the cut time.
#   timings      Prints the table of phase durations and the cut time.
#
# Options:
#   --yes                Required by every MUTATING command, which also prints what it is going to do.
#   --allow-stage S      Required when --stage is not dev. A prod stage ALSO needs EXIT_ALLOW_PROD=1 in the environment.
#   --sls-template F     (template) the sls package output.
#   --inventory F        (template) default <dir>/inventory.json.
#   --stack NAME         Default <service>-<stage> (set it when serverless.yml has provider.stackName).
#   --url URL            (verify) a URL that must answer 2xx.
#   --template-bucket B  (changeset) S3 bucket for templates over 51200 bytes (env EXIT_TEMPLATE_BUCKET).
#   --strict             (template) see above.
#   --confirm TEXT       (cleanup) must be exactly cleanup-<service>-<stage>.
# Environment: AWS_PROFILE, AWS_REGION / AWS_DEFAULT_REGION / REGION, EXIT_SERVICE, EXIT_STAGE, EXIT_DIR,
#   EXIT_ALLOW_PROD, EXIT_TEMPLATE_BUCKET.
#
# Written for bash 3.2 (macOS) and the jq of the CI image: no mapfile, no associative arrays, no sed -i, no _nwise.
# The tests (docs/recovery/tests) use a fake `aws`; the rehearsal (DEV-905) is what proves it against AWS.

set -euo pipefail

PROD_ACCOUNT_ID="632258128187"
MAX_INLINE_TEMPLATE=51200

reminder() { echo "Reminder: the work dir holds resolved values: run scrub when the rehearsal is over ($0 scrub --service <service> --yes)."; }
die() { echo "ERROR: $*" >&2; exit 1; }
say() { echo "[$(date -u +%H:%M:%S)] $*"; }

# ---------------------------------------------------------------- timings

PHASE=""
PHASE_START=0
TIMINGS=""
SHOW_TIMINGS=0

phase_begin() { PHASE="$1"; PHASE_START="$(date +%s)"; say "phase: $PHASE"; }
phase_end() {
  [ -n "$PHASE" ] || return 0
  printf 'P\t%s\t%s\t%s\t%s\n' "$PHASE" "$PHASE_START" "$(date +%s)" "${1:-ok}" >>"$TIMINGS"
  PHASE=""
}
marker() { printf 'M\t%s\t%s\n' "$1" "$(date +%s)" >>"$TIMINGS"; }

# Table of durations. Markers keep their latest value; the cut is cut-start to cut-end.
report_timings() {
  [ -f "$TIMINGS" ] || { echo "no timings yet ($TIMINGS)"; return 0; }
  echo
  echo "Phase durations ($TIMINGS)"
  awk -F'\t' '
    $1=="P" { printf "  %-24s %6ds  %s\n", $2, $4-$3, $5; total += $4-$3 }
    $1=="M" { m[$2] = $3 }
    END {
      printf "  %-24s %6ds\n", "phases total", total
      if (m["cut-start"] != "" && m["cut-end"] != "" && m["cut-end"] >= m["cut-start"])
        printf "  %-24s %6ds  (cut-start to cut-end)\n", "SERVICE CUT", m["cut-end"]-m["cut-start"]
    }' "$TIMINGS"
}

on_exit() {
  local rc=$?
  if [ -n "$PHASE" ]; then phase_end FAILED; fi
  if [ "$SHOW_TIMINGS" = 1 ]; then report_timings; fi
  exit "$rc"
}

# ---------------------------------------------------------------- guards

# dev only. Any other stage needs --allow-stage <that stage>; a prod stage also needs EXIT_ALLOW_PROD=1.
guard_stage() {
  if [ "$STAGE" = "dev" ]; then return 0; fi
  if [ "$ALLOW_STAGE" != "$STAGE" ]; then
    die "stage '$STAGE' refused: this script works on dev only. Pass --allow-stage $STAGE to say you mean it."
  fi
  case "$STAGE" in
    prod | production | prd)
      [ "${EXIT_ALLOW_PROD:-}" = "1" ] || die "stage '$STAGE' refused: prod also needs EXIT_ALLOW_PROD=1 in the environment."
      ;;
  esac
}

# The prod account is refused unless both prod switches are on, whatever the stage is called.
guard_account() {
  local account
  account="$("${AWS[@]}" sts get-caller-identity --query Account --output text)"
  ACCOUNT="$account"
  if [ "$account" = "$PROD_ACCOUNT_ID" ]; then
    { [ "${EXIT_ALLOW_PROD:-}" = "1" ] && [ "$ALLOW_STAGE" = "$STAGE" ]; } ||
      die "account $account is production: needs --allow-stage $STAGE and EXIT_ALLOW_PROD=1."
  fi
  say "account=$ACCOUNT region=$REGION stage=$STAGE service=$SERVICE"
}

# Mutating commands print what they will do and refuse without --yes. Usage: require_yes "line" "line" ...
require_yes() {
  echo "This command MUTATES AWS. It will:"
  local l
  for l in "$@"; do echo "  - $l"; done
  if [ "$YES" != 1 ]; then
    echo "Refusing to run without --yes." >&2
    exit 2
  fi
}

# ---------------------------------------------------------------- jq programs (kept in functions: no quoting traps)

jq_inventory() {
  cat <<'JQ'
def fnparts: split(":") as $a | {name: $a[6], qual: ($a[7] // "")};
([($functions[0] // [])[] | {name: .FunctionName, arn: .FunctionArn, role: .Role,
    roleName: (.Role | split("/") | last), layers: [(.Layers // [])[] | .Arn]}]) as $F
| {
  service: $service, stage: $stage, region: $region, account: ($identity[0].Account),
  functions: $F,
  aliases: [$aliases[] | .function as $f | (.data.Aliases // [])[]
            | {function: $f, name: .Name, arn: .AliasArn, version: .FunctionVersion}],
  permissions: [$policies[] | .function as $f | .qualifier as $q
            | ((.data.Policy // "{\"Statement\":[]}") | fromjson | (.Statement // [])[])
            | {function: $f, qualifier: $q, sid: .Sid,
               principal: (.Principal | if type == "object" then (.Service // .AWS // "") else . end),
               action: .Action,
               sourceArn: (.Condition.ArnLike["AWS:SourceArn"]? // .Condition.ArnEquals["AWS:SourceArn"]? // null)}],
  eventSourceMappings: [($esm[0] // [])[] | (.FunctionArn | fnparts) as $p
            | select(any($F[]; .name == $p.name))
            | {uuid: .UUID, function: $p.name, qualifier: $p.qual, eventSourceArn: .EventSourceArn,
               queueName: (.EventSourceArn | split(":") | last), state: .State}],
  eventInvokeConfigs: [$invoke[] | .function as $f | (.data.FunctionEventInvokeConfigs // [])[]
            | (.FunctionArn | fnparts) as $p | {function: $f, qualifier: $p.qual}],
  roles: [$F | map(.roleName) | unique | .[] | {name: .}],
  queues: [($queues[0].QueueUrls // [])[] | {url: ., name: (split("/") | last)}],
  layers: [$F | map(.layers[]) | unique | .[] | split(":") as $a | {arn: ., name: $a[6], version: $a[7]}],
  api: ((($apis[0] // [])[0] // null) as $a
        | if $a == null then null else {
            id: $a.ApiId, name: $a.Name,
            stages: [$stages[] | select(.apiId == $a.ApiId) | (.data.Items // [])[] | {name: .StageName}],
            integrations: [$integrations[] | select(.apiId == $a.ApiId) | (.data.Items // [])[]
                | (([(.IntegrationUri // "") | capture("function:(?<fn>[^:/]+)(:(?<q>[^:/]+))?")] | .[0]) // null) as $c
                | {id: .IntegrationId, uri: .IntegrationUri, function: ($c.fn // null), qualifier: ($c.q // "")}],
            routes: [$routes[] | select(.apiId == $a.ApiId) | (.data.Items // [])[]
                | {id: .RouteId, key: .RouteKey, target: .Target}]
          } end),
  logGroups: [($logs[0].logGroups // [])[] | {name: .logGroupName}],
  buckets: [($buckets[0].Buckets // [])[]
            | select(.Name | startswith(($service + "-" + $stage + "-serverlessdeploymentbucket-") | ascii_downcase))
            | {name: .Name}]
}
JQ
}

# Importable types and how each live resource is matched to a resource of the sls template. The identifier KEYS per
# type come from the CloudFormation resource schemas (primaryIdentifier); `changeset` checks them against
# `get-template-summary` before it creates anything. Stdin: the sls template. Args: --slurpfile inv.
jq_template() {
  cat <<'JQ'
def refid: if type == "object" then (.Ref // (.["Fn::GetAtt"] | if type == "array" then .[0]
             elif type == "string" then split(".")[0] else null end)) else null end;
# The first reference to a resource of the template (pseudo parameters such as AWS::Partition are skipped).
def anyref($R): [.. | objects | select(has("Ref") or has("Fn::GetAtt")) | refid | select(. != null and $R[.] != null)] | .[0];
def refs: [.. | objects
            | (if has("Ref") then .Ref else empty end),
              (if has("Fn::GetAtt") then (.["Fn::GetAtt"] | if type == "array" then .[0] else split(".")[0] end) else empty end),
              (if has("Fn::Sub") then (.["Fn::Sub"] | (if type == "array" then .[0] else . end)
                  | [match("\\$\\{([A-Za-z0-9]+)[.}]"; "g").captures[0].string][]) else empty end)]
          | map(select(type == "string")) | unique;
# {fn, qual} a FunctionName-like value points to: a Function, an Alias, or a literal name / ARN.
def target($R): . as $v | refid as $id
  | if $id == null then
      (if ($v | type) == "string" then
         (if ($v | contains("function:"))
          then ([$v | capture("function:(?<fn>[^:]+)(:(?<q>.+))?$")] | .[0] | {fn: .fn, qual: (.q // "")})
          else {fn: $v, qual: ""} end)
       else null end)
    elif (($R[$id].Type) // "") == "AWS::Lambda::Function" then {fn: $R[$id].Properties.FunctionName, qual: ""}
    elif (($R[$id].Type) // "") == "AWS::Lambda::Alias"
      then {fn: (($R[$id].Properties.FunctionName) | target($R) | .fn), qual: $R[$id].Properties.Name}
    else null end;
def apiok($R; $inv): . as $a | ($a | refid) as $id
  | ($inv.api != null) and ((($R[$id].Properties.Name) // "") == $inv.api.name);
# Candidates for one template resource: null when the type is not importable, else a list of
# {identifier, version?}. One candidate = matched; none = no live resource; several = ambiguous.
def cands($inv; $R): . as $r | ($r.Properties // {}) as $p
  | if $r.Type == "AWS::Lambda::Function" then
      [$inv.functions[] | select(.name == $p.FunctionName) | {identifier: {FunctionName: .name}}]
    elif $r.Type == "AWS::Lambda::Alias" then
      ($p.FunctionName | target($R)) as $t
      | [$inv.aliases[] | select(.function == $t.fn and .name == $p.Name) | {identifier: {AliasArn: .arn}, version: .version}]
    elif $r.Type == "AWS::Lambda::Permission" then
      ($p.FunctionName | target($R)) as $t
      | [$inv.permissions[] | select(.function == $t.fn and .qualifier == $t.qual and .principal == $p.Principal)
         | {identifier: {FunctionName: (if .qualifier == "" then .function else (.function + ":" + .qualifier) end), Id: .sid},
            sid: .sid, draft: (.sid | startswith("draft-deploy-"))}]
    elif $r.Type == "AWS::Lambda::EventSourceMapping" then
      ($p.FunctionName | target($R)) as $t
      | ($p.EventSourceArn | refid) as $q
      | (if $q != null then ($R[$q].Properties.QueueName // "") else (($p.EventSourceArn // "") | tostring | split(":") | last) end) as $qn
      | [$inv.eventSourceMappings[] | select(.function == $t.fn and .qualifier == $t.qual and .queueName == $qn) | {identifier: {Id: .uuid}}]
    elif $r.Type == "AWS::Lambda::EventInvokeConfig" then
      ($p.FunctionName | target($R)) as $t
      | ($p.Qualifier | if type == "object" then (target($R) | .qual) else . end) as $q
      | [$inv.eventInvokeConfigs[] | select(.function == $t.fn and .qualifier == $q) | {identifier: {FunctionName: .function, Qualifier: .qualifier}}]
    elif $r.Type == "AWS::Lambda::LayerVersion" then
      [$inv.layers[] | select(.name == $p.LayerName) | {identifier: {LayerVersionArn: .arn}}]
    elif $r.Type == "AWS::IAM::Role" then
      [$inv.roles[] | select(.name == $p.RoleName) | {identifier: {RoleName: .name}}]
    elif $r.Type == "AWS::SQS::Queue" then
      [$inv.queues[] | select(.name == $p.QueueName) | {identifier: {QueueUrl: .url}}]
    elif $r.Type == "AWS::Logs::LogGroup" then
      [$inv.logGroups[] | select(.name == $p.LogGroupName) | {identifier: {LogGroupName: .name}}]
    elif $r.Type == "AWS::S3::Bucket" then
      [$inv.buckets[] | {identifier: {BucketName: .name}}]
    elif $r.Type == "AWS::ApiGatewayV2::Api" then
      [$inv.api | select(. != null and .name == $p.Name) | {identifier: {ApiId: .id}}]
    elif $r.Type == "AWS::ApiGatewayV2::Stage" then
      (if ($p.ApiId | apiok($R; $inv)) then [$inv.api.stages[] | select(.name == $p.StageName) | {identifier: {ApiId: $inv.api.id, StageName: .name}}] else [] end)
    elif $r.Type == "AWS::ApiGatewayV2::Integration" then
      ({Ref: ($p.IntegrationUri | anyref($R))} | target($R)) as $t
      | (if ($p.ApiId | apiok($R; $inv))
         then [$inv.api.integrations[] | select(.function == $t.fn and .qualifier == $t.qual) | . as $i
               | {identifier: {ApiId: $inv.api.id, IntegrationId: .id}, id: .id, fn: .function,
                  rk: ([$inv.api.routes[] | select(.target == ("integrations/" + $i.id)) | .key] | sort | .[0])}]
         else [] end)
    elif $r.Type == "AWS::ApiGatewayV2::Route" then
      (if ($p.ApiId | apiok($R; $inv))
       then [$inv.api.routes[] | select(.key == $p.RouteKey) | {identifier: {ApiId: $inv.api.id, RouteId: .id}}]
       else [] end)
    else null end;

# Every live resource, to report what the template does not cover.
def liveAll($inv):
  [$inv.functions[] | {type: "AWS::Lambda::Function", label: .name, identifier: {FunctionName: .name}}]
  + [$inv.aliases[] | {type: "AWS::Lambda::Alias", label: (.function + ":" + .name), identifier: {AliasArn: .arn}}]
  + [$inv.permissions[] | {type: "AWS::Lambda::Permission", label: (.function + ":" + .qualifier + " " + .sid), draft: (.sid | startswith("draft-deploy-")),
      identifier: {FunctionName: (if .qualifier == "" then .function else (.function + ":" + .qualifier) end), Id: .sid}}]
  + [$inv.eventSourceMappings[] | {type: "AWS::Lambda::EventSourceMapping", label: (.function + ":" + .qualifier + " <- " + .queueName), identifier: {Id: .uuid}}]
  + [$inv.eventInvokeConfigs[] | {type: "AWS::Lambda::EventInvokeConfig", label: (.function + ":" + .qualifier), identifier: {FunctionName: .function, Qualifier: .qualifier}}]
  + [$inv.layers[] | {type: "AWS::Lambda::LayerVersion", label: .arn, identifier: {LayerVersionArn: .arn}}]
  + [$inv.roles[] | {type: "AWS::IAM::Role", label: .name, identifier: {RoleName: .name}}]
  + [$inv.queues[] | {type: "AWS::SQS::Queue", label: .name, identifier: {QueueUrl: .url}}]
  + [$inv.logGroups[] | {type: "AWS::Logs::LogGroup", label: .name, identifier: {LogGroupName: .name}}]
  + [$inv.buckets[] | {type: "AWS::S3::Bucket", label: .name, identifier: {BucketName: .name}}]
  + (if $inv.api == null then [] else
      [{type: "AWS::ApiGatewayV2::Api", label: $inv.api.name, identifier: {ApiId: $inv.api.id}}]
      + [$inv.api.stages[] | {type: "AWS::ApiGatewayV2::Stage", label: .name, identifier: {ApiId: $inv.api.id, StageName: .name}}]
      + [$inv.api.integrations[] | {type: "AWS::ApiGatewayV2::Integration", label: ((.function // "?") + " " + .id), identifier: {ApiId: $inv.api.id, IntegrationId: .id}}]
      + [$inv.api.routes[] | {type: "AWS::ApiGatewayV2::Route", label: .key, identifier: {ApiId: $inv.api.id, RouteId: .id}}]
    end);

. as $T
| $inv[0] as $inv
| ($T.Resources // {}) as $R
| ($R | to_entries | map(. as $e | {id: $e.key, type: $e.value.Type,
     cands: (if $e.value.Type == "AWS::Lambda::Version" then "version" else ($e.value | cands($inv; $R)) end)})) as $all0
# The two cases draft-deploy makes ambiguous are resolved here; every other ambiguity is left as it is.
| ($all0 | map(
    if (.cands | type) == "array" and .type == "AWS::ApiGatewayV2::Integration" and (.cands | length) > 1 then
      (.cands | sort_by([(.rk == null), (.rk // ""), .id])) as $s
      | .cands = [$s[0]]
      | .rule = {kind: "integration", function: $s[0].fn, chosen: $s[0].id, routeKey: $s[0].rk, live: ($s | length), left: [$s[1:][] | .id]}
    elif (.cands | type) == "array" and .type == "AWS::Lambda::Permission" and any(.cands[]; .draft) then
      (.cands | map(select(.draft | not))) as $nd
      | (.cands | map(select(.draft) | .sid)) as $dr
      | .cands = $nd
      | (if ($nd | length) == 1 then .rule = {kind: "permission", chosen: $nd[0].sid, left: $dr} else . end)
    else . end)) as $all
| ($all | map(select((.cands | type) == "array" and (.cands | length) == 1)
     | {id, type, identifier: .cands[0].identifier, version: .cands[0].version})) as $matched
| ($matched | map(.id)) as $keep
| ([$all[] | select(.rule != null and (.cands | length) == 1) | {id, type} + .rule]) as $rules
| ($all | map(select((.cands | type) == "array" and (.cands | length) != 1)
     | {id, type, reason: (if (.cands | length) == 0 then "no live resource" else "ambiguous (\(.cands | length) live candidates)" end)})) as $notImported
| ($all | map(select(.cands == "version") | {id, type, reason: "Lambda Version: dropped, the first sls deploy creates its own"})
   + ($all | map(select(.cands == null) | {id, type, reason: "not importable: created by the first sls deploy"}))) as $dropped
| ($matched | map(. as $m | $R[$m.id]
     | .DeletionPolicy = "Retain"
     | (if .Type == "AWS::Lambda::Alias" then .Properties.FunctionVersion = $m.version else . end)
     | (if has("DependsOn") then
          .DependsOn = ([.DependsOn | (if type == "array" then .[] else . end) | select(. as $d | any($keep[]; . == $d))])
          | (if (.DependsOn | length) == 0 then del(.DependsOn) else . end)
        else . end)
     | {key: $m.id, value: .}) | from_entries) as $newRes
| ($newRes | to_entries | map(.key as $k | (.value.Properties | refs)
     | map(select(. as $x | (any($keep[]; . == $x) | not) and (startswith("AWS::") | not) and (any(($T.Parameters // {}) | keys[]; . == $x) | not))
           | {resource: $k, ref: .})) | add // []) as $dangling
| (($T.Outputs // {}) | to_entries
     | map(select([.value | refs[] | select(. as $x | (any($keep[]; . == $x) | not) and (startswith("AWS::") | not))] | length == 0))
     | from_entries) as $outs
| liveAll($inv) as $live
| ([$live[] | . as $l | select(any($matched[]; (.identifier | tojson) == ($l.identifier | tojson)) | not)]) as $unmatched
| ($unmatched | map(select(.type == "AWS::ApiGatewayV2::Integration" or .type == "AWS::Lambda::Function"
                          or (.type == "AWS::Lambda::Permission" and .draft == true)))) as $left
| {
    template: (($T | del(.Resources) | del(.Outputs)) + {Resources: $newRes} + (if ($outs | length) > 0 then {Outputs: $outs} else {} end)),
    toImport: ($matched | map({ResourceType: .type, LogicalResourceId: .id, ResourceIdentifier: .identifier})),
    dangling: $dangling,
    notImported: $notImported,
    dropped: $dropped,
    rules: $rules,
    leftLive: $left,
    liveNotImported: [$unmatched[] | . as $l | select(any($left[]; (.identifier | tojson) == ($l.identifier | tojson)) | not)]
  }
JQ
}

# Stdin: describe-change-set JSON. Arg: --argjson expected N. Prints offending changes; exit 0 only if every change is Import.
jq_changeset_check() {
  cat <<'JQ'
(.Changes // []) as $c
| {
    status: .Status,
    count: ($c | length),
    notImport: [$c[] | select(.ResourceChange.Action != "Import")
                | {action: .ResourceChange.Action, logical: .ResourceChange.LogicalResourceId, type: .ResourceChange.ResourceType}]
  }
| . + {ok: (.status == "CREATE_COMPLETE" and .count > 0 and .count == $expected and (.notImport | length) == 0)}
JQ
}

# --slurpfile summary (get-template-summary ResourceIdentifierSummaries) and --slurpfile imp (resources-to-import).
# Lists every resource whose identifier keys differ from what CloudFormation expects.
jq_identifier_check() {
  cat <<'JQ'
[$imp[0][] | . as $i
  | ([$summary[0][] | select(any(.LogicalResourceIds[]; . == $i.LogicalResourceId))] | .[0]) as $s
  | ($i.ResourceIdentifier | keys | sort) as $have
  | select($s == null or (($s.ResourceIdentifiers | sort) != $have))
  | {logical: $i.LogicalResourceId, type: $i.ResourceType, have: $have, expected: ($s.ResourceIdentifiers // null)}]
JQ
}

# Stdin: a list of Lambda function configurations. Replaces every environment variable value, so that no file this
# script writes holds one.
jq_redact_env() {
  cat <<'JQ'
map(if (.Environment.Variables? // null) != null then .Environment.Variables |= map_values("<redacted>") else . end)
JQ
}

# Stdin: nothing. Arg: --slurpfile live (an inventory built from fresh answers). The plan of cleanup: what to delete and
# what is kept (with the reason).
jq_cleanup_plan() {
  cat <<'JQ'
def apiof: (.sourceArn // "") | split("/")[0];
def isdraft: (.sid // "") | startswith("draft-deploy-");
$live[0] as $v
| ($v.api) as $api
| if $api == null then {api: null, integrations: [], permissions: []} else
  ([$api.routes[] | (.target // "") | select(startswith("integrations/")) | ltrimstr("integrations/")]) as $ref
  | {
      api: $api.id,
      integrations: [$api.integrations[] | select(.function != null) | . as $i
        | if ($ref | index($i.id)) != null
          then {id: $i.id, function: $i.function, qualifier: $i.qualifier, action: "keep", why: "a route still references it"}
          else ([$api.integrations[] | select(.function == $i.function and .qualifier == $i.qualifier) | select(. as $j | ($ref | index($j.id)) != null) | .id]) as $tw
            | if ($tw | length) > 0
              then {id: $i.id, function: $i.function, qualifier: $i.qualifier, action: "delete", replacedBy: $tw[0]}
              else {id: $i.id, function: $i.function, qualifier: $i.qualifier, action: "keep", why: "no integration of the same function is referenced by a route"}
              end
          end],
      permissions: [$v.permissions[] | select(isdraft) | . as $p
        | ([$v.permissions[] | select(.function == $p.function and .qualifier == $p.qualifier and .principal == $p.principal
              and (isdraft | not) and (apiof == ($p | apiof))) | .sid]) as $tw
        | if ($tw | length) > 0
          then {function: $p.function, qualifier: $p.qualifier, sid: $p.sid, action: "delete", replacedBy: $tw[0]}
          else {function: $p.function, qualifier: $p.qualifier, sid: $p.sid, action: "keep", why: "no Serverless statement covers the same function, alias, principal and API"}
          end]
    }
  end
JQ
}

run_jq() { # run_jq <program-function> jq-args...
  local prog="$1" f rc=0
  shift
  f="$(mktemp "${TMPDIR:-/tmp}/exit-jq.XXXXXX")"
  "$prog" >"$f"
  jq -f "$f" "$@" || rc=$?
  rm -f "$f"
  return "$rc"
}

# ---------------------------------------------------------------- aws helpers

# Run an aws command; a "not found" answer becomes {} in the output file, anything else is fatal.
capture_optional() {
  local out="$1" err
  shift
  if err="$("$@" 2>&1 >"$out")"; then return 0; fi
  case "$err" in
    *ResourceNotFound* | *NotFoundException* | *NoSuchEntity*) echo '{}' >"$out" ;;
    *) die "aws failed: $* -> $err" ;;
  esac
}

# Normalise the raw AWS answers in <rawdir> into the inventory (stdout).
build_inventory() {
  local raw="$1"
  run_jq jq_inventory -n \
    --arg service "$SERVICE" --arg stage "$STAGE" --arg region "$REGION" \
    --slurpfile identity "$raw/identity.json" --slurpfile functions "$raw/functions.json" \
    --slurpfile aliases "$raw/aliases.jsonl" --slurpfile policies "$raw/policies.jsonl" \
    --slurpfile esm "$raw/esm.json" --slurpfile invoke "$raw/invokecfg.jsonl" \
    --slurpfile queues "$raw/queues.json" --slurpfile apis "$raw/apis.json" \
    --slurpfile stages "$raw/api-stages.jsonl" --slurpfile integrations "$raw/api-integrations.jsonl" \
    --slurpfile routes "$raw/api-routes.jsonl" --slurpfile logs "$raw/loggroups.json" \
    --slurpfile buckets "$raw/buckets.json"
}

# ---------------------------------------------------------------- commands

# READ: the raw answers of AWS for the service into <rawdir>. Function environment values are redacted as they are written.
collect_raw() {
  local raw="$1" fn al id tmp prefix="$SERVICE-$STAGE-"
  rm -rf "$raw"; mkdir -p "$raw"
  tmp="$raw/.tmp.json"
  : >"$raw/aliases.jsonl"; : >"$raw/policies.jsonl"; : >"$raw/invokecfg.jsonl"
  : >"$raw/api-stages.jsonl"; : >"$raw/api-integrations.jsonl"; : >"$raw/api-routes.jsonl"
  "${AWS[@]}" sts get-caller-identity --output json >"$raw/identity.json"
  "${AWS[@]}" lambda list-functions --query "Functions[?starts_with(FunctionName, '$prefix')]" --output json | run_jq jq_redact_env >"$raw/functions.json"
  "${AWS[@]}" lambda list-event-source-mappings --query EventSourceMappings --output json >"$raw/esm.json"
  for fn in $(jq -r '.[].FunctionName' "$raw/functions.json"); do
    "${AWS[@]}" lambda list-aliases --function-name "$fn" --output json >"$tmp"
    jq -c -n --arg function "$fn" --slurpfile d "$tmp" '{function: $function, data: $d[0]}' >>"$raw/aliases.jsonl"
    "${AWS[@]}" lambda list-function-event-invoke-configs --function-name "$fn" --output json >"$tmp" 2>/dev/null || echo '{}' >"$tmp"
    jq -c -n --arg function "$fn" --slurpfile d "$tmp" '{function: $function, data: $d[0]}' >>"$raw/invokecfg.jsonl"
    # the policy of the function itself and of each alias (triggers point at the alias)
    capture_optional "$tmp" "${AWS[@]}" lambda get-policy --function-name "$fn" --output json
    jq -c -n --arg function "$fn" --slurpfile d "$tmp" '{function: $function, qualifier: "", data: $d[0]}' >>"$raw/policies.jsonl"
    for al in $(jq -r --arg f "$fn" 'select(.function == $f) | .data.Aliases[]?.Name' "$raw/aliases.jsonl"); do
      capture_optional "$tmp" "${AWS[@]}" lambda get-policy --function-name "$fn" --qualifier "$al" --output json
      jq -c -n --arg function "$fn" --arg qualifier "$al" --slurpfile d "$tmp" '{function: $function, qualifier: $qualifier, data: $d[0]}' >>"$raw/policies.jsonl"
    done
  done
  "${AWS[@]}" sqs list-queues --queue-name-prefix "$SERVICE-" --output json >"$raw/queues.json" 2>/dev/null || true
  [ -s "$raw/queues.json" ] || echo '{}' >"$raw/queues.json"
  "${AWS[@]}" apigatewayv2 get-apis --query "Items[?Name=='$STAGE-$SERVICE']" --output json >"$raw/apis.json"
  for id in $(jq -r '.[].ApiId' "$raw/apis.json"); do
    "${AWS[@]}" apigatewayv2 get-stages --api-id "$id" --output json >"$tmp"
    jq -c -n --arg apiId "$id" --slurpfile d "$tmp" '{apiId: $apiId, data: $d[0]}' >>"$raw/api-stages.jsonl"
    "${AWS[@]}" apigatewayv2 get-integrations --api-id "$id" --output json >"$tmp"
    jq -c -n --arg apiId "$id" --slurpfile d "$tmp" '{apiId: $apiId, data: $d[0]}' >>"$raw/api-integrations.jsonl"
    "${AWS[@]}" apigatewayv2 get-routes --api-id "$id" --output json >"$tmp"
    jq -c -n --arg apiId "$id" --slurpfile d "$tmp" '{apiId: $apiId, data: $d[0]}' >>"$raw/api-routes.jsonl"
  done
  "${AWS[@]}" logs describe-log-groups --log-group-name-prefix "/aws/lambda/$prefix" --output json >"$raw/loggroups.json"
  "${AWS[@]}" s3api list-buckets --output json >"$raw/buckets.json"
  rm -f "$tmp"
}

cmd_inventory() {
  guard_account
  phase_begin inventory
  local raw="$DIR/raw"
  collect_raw "$raw"
  build_inventory "$raw" >"$DIR/inventory.json"
  phase_end
  echo "Inventory written to $DIR/inventory.json (raw answers in $raw)"
  jq -r '"functions \(.functions|length), aliases \(.aliases|length), permissions \(.permissions|length), event source mappings \(.eventSourceMappings|length), invoke configs \(.eventInvokeConfigs|length), roles \(.roles|length), queues \(.queues|length), layers \(.layers|length), log groups \(.logGroups|length), buckets \(.buckets|length), api \(if .api == null then "none" else .api.name end)"' "$DIR/inventory.json"
  jq -r '.aliases[] | "  live alias \(.function):\(.name) -> version \(.version)"' "$DIR/inventory.json"
  echo "Next: run 'sls package --stage $STAGE' for the SAME commit that is deployed, then: $0 template --sls-template <file>"
}

cmd_template() {
  [ -n "$SLS_TEMPLATE" ] || die "template needs --sls-template <cloudformation-template-update-stack.json>"
  [ -f "$SLS_TEMPLATE" ] || die "not found: $SLS_TEMPLATE"
  INVENTORY="${INVENTORY:-$DIR/inventory.json}"
  [ -f "$INVENTORY" ] || die "not found: $INVENTORY (run inventory first)"
  phase_begin template
  local res="$DIR/template-result.json" rep="$DIR/template-report.txt" n_dangling n_unmatched
  run_jq jq_template --slurpfile inv "$INVENTORY" "$SLS_TEMPLATE" >"$DIR/.template-result.tmp"
  jq -c '.template' "$DIR/.template-result.tmp" >"$DIR/import-template.json"
  jq 'del(.template)' "$DIR/.template-result.tmp" >"$res"
  rm -f "$DIR/.template-result.tmp"
  jq '.toImport' "$res" >"$DIR/resources-to-import.json"
  {
    echo "Template report for $SERVICE-$STAGE"
    echo
    echo "To import ($(jq '.toImport | length' "$res")):"
    jq -r '.toImport[] | "  \(.ResourceType)  \(.LogicalResourceId)  \(.ResourceIdentifier | tojson)"' "$res"
    echo
    echo "Resolved by rule ($(jq '.rules | length' "$res")):"
    jq -r '.rules[] | if .kind == "integration"
        then "  \(.id)  imported integration \(.chosen) of \(.function): targeted by the route \(.routeKey // "(none)"), first by RouteKey among \(.live) live integrations; left live, unmanaged: \(.left | join(", "))"
        else "  \(.id)  imported statement \(.chosen): the draft-deploy- statements are never imported; left live, unmanaged: \(.left | join(", "))" end' "$res"
    echo
    echo "Importable type but NOT imported (the first sls deploy will create these; read each one):"
    jq -r '.notImported[] | "  \(.type)  \(.id)  \(.reason)"' "$res"
    echo
    echo "Dropped from the template (not importable, created by the first sls deploy):"
    jq -r '.dropped[] | "  \(.type)  \(.id)  \(.reason)"' "$res"
    echo
    echo "Left live and unmanaged (draft-deploy integrations and permissions, functions without a template resource; cleanup removes the unused integrations and permissions after the first sls deploy):"
    jq -r '.leftLive[] | "  \(.type)  \(.label)"' "$res"
    echo
    echo "Live resources with NO template resource (they stay as they are; decide by hand):"
    jq -r '.liveNotImported[] | "  \(.type)  \(.label)"' "$res"
    echo
    echo "Dangling references (a kept resource points to a dropped one):"
    jq -r '.dangling[] | "  \(.resource) -> \(.ref)"' "$res"
  } >"$rep"
  phase_end
  cat "$rep"
  echo
  echo "Wrote $DIR/import-template.json ($(wc -c <"$DIR/import-template.json" | tr -d ' ') bytes) and $DIR/resources-to-import.json"
  reminder
  n_dangling="$(jq '.dangling | length' "$res")"
  n_unmatched="$(jq '.notImported | length' "$res")"
  [ "$n_dangling" = 0 ] || die "dangling references: the import template would not validate. Stop and fix by hand."
  if [ "$STRICT" = 1 ] && [ "$n_unmatched" != 0 ]; then die "--strict: $n_unmatched importable resource(s) not matched."; fi
}

stack_status() { # prints the stack status, or NONE
  local s
  if s="$("${AWS[@]}" cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text 2>/dev/null)"; then
    echo "$s"
  else
    echo NONE
  fi
}

# Template arguments for create-change-set: inline when small enough, otherwise through S3.
template_args() {
  local size
  size="$(wc -c <"$DIR/import-template.json" | tr -d ' ')"
  if [ "$size" -le "$MAX_INLINE_TEMPLATE" ]; then
    TEMPLATE_ARGS=(--template-body "file://$DIR/import-template.json")
  else
    [ -n "$TEMPLATE_BUCKET" ] || die "template is $size bytes (> $MAX_INLINE_TEMPLATE): pass --template-bucket <bucket> (or EXIT_TEMPLATE_BUCKET)"
    local key="exit-to-serverless/$STACK/import-template.json"
    say "uploading template to s3://$TEMPLATE_BUCKET/$key"
    "${AWS[@]}" s3 cp "$DIR/import-template.json" "s3://$TEMPLATE_BUCKET/$key" >/dev/null
    echo "s3://$TEMPLATE_BUCKET/$key" >"$DIR/template-s3.txt"
    TEMPLATE_ARGS=(--template-url "https://$TEMPLATE_BUCKET.s3.$REGION.amazonaws.com/$key")
  fi
}

check_changeset_file() { # <describe-change-set json>: prints a verdict, returns 1 if any change is not Import
  local expected verdict
  expected="$(jq 'length' "$DIR/resources-to-import.json")"
  verdict="$(run_jq jq_changeset_check -c --argjson expected "$expected" <"$1")"
  echo "change set: $verdict"
  [ "$(echo "$verdict" | jq -r .ok)" = "true" ] || return 1
}

cmd_changeset() {
  [ -f "$DIR/import-template.json" ] && [ -f "$DIR/resources-to-import.json" ] || die "run template first ($DIR/import-template.json is missing)"
  guard_account
  local status cs summary
  cs="exit-import-$(date -u +%Y%m%d%H%M%S)"
  status="$(stack_status)"
  case "$status" in
    NONE | REVIEW_IN_PROGRESS) ;;
    *) die "stack $STACK already exists ($status). Stop: an IMPORT change set on an existing stack is a different operation." ;;
  esac
  template_args
  # READ: the identifier keys CloudFormation expects must be the ones in resources-to-import.json.
  summary="$DIR/template-summary.json"
  "${AWS[@]}" cloudformation get-template-summary "${TEMPLATE_ARGS[@]}" --query ResourceIdentifierSummaries --output json >"$summary"
  local bad
  bad="$(run_jq jq_identifier_check -c --slurpfile summary "$summary" --slurpfile imp "$DIR/resources-to-import.json" -n)"
  if [ "$bad" != "[]" ]; then
    echo "$bad" | jq .
    die "identifier keys differ from what CloudFormation expects (above). Fix jq_template cands() and say so in the runbook."
  fi
  require_yes "create the stack $STACK in REVIEW_IN_PROGRESS with change set $cs (type IMPORT, $(jq length "$DIR/resources-to-import.json") resources)" \
    "nothing is created, changed or deleted in the service itself"
  phase_begin changeset
  "${AWS[@]}" cloudformation create-change-set --stack-name "$STACK" --change-set-name "$cs" --change-set-type IMPORT \
    --resources-to-import "file://$DIR/resources-to-import.json" "${TEMPLATE_ARGS[@]}" \
    --capabilities CAPABILITY_IAM CAPABILITY_NAMED_IAM CAPABILITY_AUTO_EXPAND >"$DIR/changeset-create.json"
  "${AWS[@]}" cloudformation wait change-set-create-complete --stack-name "$STACK" --change-set-name "$cs" ||
    { "${AWS[@]}" cloudformation describe-change-set --stack-name "$STACK" --change-set-name "$cs" --query '[Status,StatusReason]' --output text || true; die "change set was not created (above)"; }
  "${AWS[@]}" cloudformation describe-change-set --stack-name "$STACK" --change-set-name "$cs" --output json >"$DIR/changeset.json"
  echo "$cs" >"$DIR/changeset-name.txt"
  phase_end
  jq -r '.Changes[] | "  \(.ResourceChange.Action)  \(.ResourceChange.ResourceType)  \(.ResourceChange.LogicalResourceId)"' "$DIR/changeset.json"
  if ! check_changeset_file "$DIR/changeset.json"; then
    echo "STOP: not every change is an Import (or the count differs). Offending changes are in the line above." >&2
    echo "Inspect: aws cloudformation describe-change-set --stack-name $STACK --change-set-name $cs" >&2
    echo "Clean up (by hand): aws cloudformation delete-stack --stack-name $STACK   (only a REVIEW_IN_PROGRESS stack, no resources)" >&2
    exit 1
  fi
  echo "OK: every change is an Import. Next: $0 execute --yes"
}

cmd_execute() {
  [ -f "$DIR/changeset-name.txt" ] || die "no change set recorded: run changeset first"
  guard_account
  local cs
  cs="$(cat "$DIR/changeset-name.txt")"
  "${AWS[@]}" cloudformation describe-change-set --stack-name "$STACK" --change-set-name "$cs" --output json >"$DIR/changeset.json"
  check_changeset_file "$DIR/changeset.json" || die "the change set is not an all-Import change set. Not executing."
  require_yes "EXECUTE change set $cs: stack $STACK takes ownership of $(jq length "$DIR/resources-to-import.json") existing resources" \
    "no resource is created, replaced or deleted by an import; Serverless owns them from now on"
  phase_begin import-execute
  "${AWS[@]}" cloudformation execute-change-set --stack-name "$STACK" --change-set-name "$cs"
  "${AWS[@]}" cloudformation wait stack-import-complete --stack-name "$STACK"
  phase_end
  [ "$(stack_status)" = "IMPORT_COMPLETE" ] || die "stack is not IMPORT_COMPLETE"
  echo "IMPORT_COMPLETE. Next: $0 drift, then $0 verify, then the first sls deploy (by hand, reading its change set first), then $0 cleanup."
  reminder
}

cmd_drift() {
  guard_account
  phase_begin drift
  local id st i=0
  id="$("${AWS[@]}" cloudformation detect-stack-drift --stack-name "$STACK" --query StackDriftDetectionId --output text)"
  while :; do
    st="$("${AWS[@]}" cloudformation describe-stack-drift-detection-status --stack-drift-detection-id "$id" --query DetectionStatus --output text)"
    [ "$st" = "DETECTION_IN_PROGRESS" ] || break
    i=$((i + 1)); [ "$i" -le 60 ] || die "drift detection still running after 5 minutes"
    sleep 5
  done
  "${AWS[@]}" cloudformation describe-stack-drift-detection-status --stack-drift-detection-id "$id" --output json >"$DIR/drift-status.json"
  "${AWS[@]}" cloudformation describe-stack-resource-drifts --stack-name "$STACK" --output json >"$DIR/drift.json"
  phase_end
  jq -r '"detection \(.DetectionStatus), stack drift status \(.StackDriftStatus // "?")"' "$DIR/drift-status.json"
  jq -r '.StackResourceDrifts[] | select(.StackResourceDriftStatus != "IN_SYNC") | "  \(.StackResourceDriftStatus)  \(.ResourceType)  \(.LogicalResourceId)  differences: \((.PropertyDifferences // []) | length)"' "$DIR/drift.json"
  echo "Differences are what the first sls deploy will change. NOT_CHECKED (for example event source mappings) has no drift detection: compare by hand."
}

cmd_verify() {
  guard_account
  phase_begin verify
  local fails=0 st want got code
  st="$(stack_status)"
  case "$st" in IMPORT_COMPLETE | UPDATE_COMPLETE) echo "PASS stack status $st" ;; *) echo "FAIL stack status $st"; fails=$((fails + 1)) ;; esac
  "${AWS[@]}" cloudformation list-stack-resources --stack-name "$STACK" --output json >"$DIR/stack-resources.json" 2>/dev/null || echo '{}' >"$DIR/stack-resources.json"
  if [ -f "$DIR/resources-to-import.json" ]; then
    for want in $(jq -r '.[].LogicalResourceId' "$DIR/resources-to-import.json"); do
      got="$(jq -r --arg l "$want" '(.StackResourceSummaries // [])[] | select(.LogicalResourceId == $l) | .ResourceStatus' "$DIR/stack-resources.json")"
      case "$got" in
        IMPORT_COMPLETE | UPDATE_COMPLETE | CREATE_COMPLETE) ;;
        *) echo "FAIL resource $want: ${got:-missing}"; fails=$((fails + 1)) ;;
      esac
    done
  fi
  if [ -f "$DIR/inventory.json" ]; then
    while read -r f a v; do
      got="$("${AWS[@]}" lambda get-alias --function-name "$f" --name "$a" --query FunctionVersion --output text 2>/dev/null || echo missing)"
      if [ "$got" = missing ]; then
        echo "FAIL alias $f:$a missing"; fails=$((fails + 1))
      else
        echo "INFO alias $f:$a was version $v, now $got"
      fi
    done < <(jq -r '.aliases[] | "\(.function) \(.name) \(.version)"' "$DIR/inventory.json")
  fi
  if [ -n "$URL" ]; then
    code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 15 "$URL" || echo 000)"
    case "$code" in 2??) echo "PASS $URL answered $code" ;; *) echo "FAIL $URL answered $code"; fails=$((fails + 1)) ;; esac
  fi
  phase_end
  [ "$fails" = 0 ] || die "verify: $fails check(s) failed"
  echo "verify: all checks passed"
}

cmd_cleanup() {
  guard_account
  local st plan live="$DIR/cleanup-live.json" want="cleanup-$SERVICE-$STAGE" api id n_int n_perm f q sid tmp
  st="$(stack_status)"
  [ "$st" = "UPDATE_COMPLETE" ] || die "stack $STACK is $st: cleanup runs after the first sls deploy (UPDATE_COMPLETE)."
  phase_begin cleanup-plan
  collect_raw "$DIR/cleanup-raw"
  build_inventory "$DIR/cleanup-raw" >"$live"
  plan="$DIR/cleanup-plan.json"
  run_jq jq_cleanup_plan -n --slurpfile live "$live" >"$plan"
  phase_end
  api="$(jq -r '.api // empty' "$plan")"
  [ -n "$api" ] || die "no HTTP API named $STAGE-$SERVICE found: nothing to clean."
  n_int="$(jq '[.integrations[] | select(.action == "delete")] | length' "$plan")"
  n_perm="$(jq '[.permissions[] | select(.action == "delete")] | length' "$plan")"
  echo "Cleanup plan for $STACK (API $api, read from AWS just now):"
  echo "Will delete $n_int integration(s):"
  jq -r '.integrations[] | select(.action == "delete") | "  integration \(.id)  function \(.function):\(.qualifier)  (replaced by \(.replacedBy), referenced by routes)"' "$plan"
  echo "Will delete $n_perm permission statement(s):"
  jq -r '.permissions[] | select(.action == "delete") | "  permission  \(.function):\(.qualifier)  sid \(.sid)  (replaced by \(.replacedBy))"' "$plan"
  echo "Kept:"
  jq -r '(.integrations[] | select(.action == "keep") | "  integration \(.id)  function \(.function):\(.qualifier)  \(.why)"),
         (.permissions[] | select(.action == "keep") | "  permission  \(.function):\(.qualifier)  sid \(.sid)  \(.why)")' "$plan"
  if [ $((n_int + n_perm)) = 0 ]; then echo "Nothing to delete."; return 0; fi
  require_yes "delete $n_int unused integration(s) and $n_perm draft-deploy permission statement(s) listed above (apigatewayv2 delete-integration, lambda remove-permission)" \
    "Serverless statements and every integration a route references are never touched"
  if [ "$CONFIRM" != "$want" ]; then
    echo "Refusing to run without --confirm $want" >&2
    exit 2
  fi
  # the routes are read once more right before deleting: an integration a route points at now is never deleted
  tmp="$DIR/cleanup-routes.json"
  "${AWS[@]}" apigatewayv2 get-routes --api-id "$api" --output json >"$tmp"
  for id in $(jq -r '.integrations[] | select(.action == "delete") | .id' "$plan"); do
    if jq -e --arg id "$id" '[(.Items // [])[] | .Target] | any(. == ("integrations/" + $id))' "$tmp" >/dev/null; then
      die "integration $id is referenced by a route now. Nothing was deleted; run cleanup again."
    fi
  done
  for id in $(jq -r '.integrations[] | select(.action == "delete") | .id' "$plan"); do
    phase_begin "cleanup-delete-integration-$id"
    "${AWS[@]}" apigatewayv2 delete-integration --api-id "$api" --integration-id "$id" </dev/null
    phase_end
  done
  while IFS=$'\t' read -r f q sid; do
    phase_begin "cleanup-remove-permission-$f-$sid"
    if [ -n "$q" ]; then
      "${AWS[@]}" lambda remove-permission --function-name "$f" --statement-id "$sid" --qualifier "$q" </dev/null
    else
      "${AWS[@]}" lambda remove-permission --function-name "$f" --statement-id "$sid" </dev/null
    fi
    phase_end
  done < <(jq -r '.permissions[] | select(.action == "delete") | [.function, .qualifier, .sid] | @tsv' "$plan")
  echo "cleanup done: $n_int integration(s) and $n_perm permission statement(s) deleted."
}

# Deletes the files of the work dir that can hold resolved values (function environment values, secrets).
cmd_scrub() {
  [ -d "$DIR" ] || die "no such directory: $DIR"
  local files n
  files="$(find "$DIR" -type f \( -name 'import-template*.json' -o -name '*.from-script.json' -o -name 'cloudformation-template*.json' \
    -o -name 'serverless-state.json' -o -name 'template-result.json' \) -print)"
  echo "Files that can hold resolved values in $DIR:"
  if [ -n "$files" ]; then printf '%s\n' "$files" | while IFS= read -r f; do echo "  $f"; done; else echo "  (none)"; fi
  if [ "$YES" != 1 ]; then
    echo "Refusing to run without --yes." >&2
    exit 2
  fi
  n="$(printf '%s\n' "$files" | grep -c . || true)"
  find "$DIR" -type f \( -name 'import-template*.json' -o -name '*.from-script.json' -o -name 'cloudformation-template*.json' \
    -o -name 'serverless-state.json' -o -name 'template-result.json' \) -exec rm -f {} +
  if [ -f "$DIR/raw/functions.json" ]; then
    run_jq jq_redact_env <"$DIR/raw/functions.json" >"$DIR/raw/.functions.tmp" && mv "$DIR/raw/.functions.tmp" "$DIR/raw/functions.json"
  fi
  echo "scrub: $n file(s) deleted, raw/functions.json redacted."
  if [ -f "$DIR/template-s3.txt" ]; then
    echo "The import template was also uploaded to $(cat "$DIR/template-s3.txt"): delete that object by hand."
  fi
}

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }

# ---------------------------------------------------------------- main

main() {
  local cmd="${1:-help}"
  [ $# -eq 0 ] || shift
  SERVICE="${EXIT_SERVICE:-}"; STAGE="${EXIT_STAGE:-dev}"; PROFILE="${AWS_PROFILE:-}"
  REGION="${AWS_REGION:-${AWS_DEFAULT_REGION:-${REGION:-}}}"
  DIR="${EXIT_DIR:-}"; YES=0; ALLOW_STAGE=""; SLS_TEMPLATE=""; INVENTORY=""; STACK=""; URL=""
  TEMPLATE_BUCKET="${EXIT_TEMPLATE_BUCKET:-}"; STRICT=0; CONFIRM=""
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
      --sls-template) SLS_TEMPLATE="${2:?}"; shift 2 ;;
      --inventory) INVENTORY="${2:?}"; shift 2 ;;
      --url) URL="${2:?}"; shift 2 ;;
      --template-bucket) TEMPLATE_BUCKET="${2:?}"; shift 2 ;;
      --strict) STRICT=1; shift ;;
      --confirm) CONFIRM="${2:?}"; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done
  case "$cmd" in help | -h | --help) usage; return 0 ;; esac
  [ -n "$SERVICE" ] || die "--service (or EXIT_SERVICE) is required"
  case "$cmd" in
    inventory | changeset | execute | drift | verify | cleanup) guard_stage ;;
  esac
  [ -n "$STACK" ] || STACK="$SERVICE-$STAGE"
  [ -n "$DIR" ] || DIR="./exit-$SERVICE-$STAGE"
  [ "$cmd" = scrub ] || mkdir -p "$DIR"
  TIMINGS="$DIR/timings.tsv"
  export AWS_PAGER=""
  AWS=(aws)
  [ -z "$REGION" ] || AWS+=(--region "$REGION")
  [ -z "$PROFILE" ] || AWS+=(--profile "$PROFILE")
  case "$cmd" in
    inventory | changeset | execute | drift | verify | cleanup) [ -n "$REGION" ] || die "--region (or AWS_REGION) is required" ;;
  esac
  trap on_exit EXIT
  case "$cmd" in
    inventory) SHOW_TIMINGS=1; cmd_inventory ;;
    template) SHOW_TIMINGS=1; cmd_template ;;
    changeset) SHOW_TIMINGS=1; cmd_changeset ;;
    execute) SHOW_TIMINGS=1; cmd_execute ;;
    drift) SHOW_TIMINGS=1; cmd_drift ;;
    verify) SHOW_TIMINGS=1; cmd_verify ;;
    cleanup) SHOW_TIMINGS=1; cmd_cleanup ;;
    scrub) cmd_scrub ;;
    cut-start) marker cut-start; say "cut-start recorded: the service is frozen" ;;
    cut-end) marker cut-end; SHOW_TIMINGS=1; say "cut-end recorded" ;;
    timings) SHOW_TIMINGS=1 ;;
    *) die "unknown command: $cmd (see --help)" ;;
  esac
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
