#!/usr/bin/env bash
# smoke-dev.sh: real-dev smoke of the recoverable deploys on `platform-test` (dev, us-east-2).
# Usage: ./smoke-dev.sh <0|1|2|3|4|5|6|7|8|9|all|report [RUN_DIR]>   (8 and 9 run only when asked, never in `all`)
# Read docs/recovery/smoke-dev.md first. Account 776658659836 ONLY. This script only runs the draft-deploy
# CLI, read-only aws commands, curl, and kill of its OWN deploy process. It never calls a destructive AWS API.
# It does edit (never commit) one api file, tracehttp's bootstrap.go, and restores it on exit.

set -uo pipefail

SMOKE_ENV="${SMOKE_ENV:-$HOME/pilot-platform-test/env.sh}"
SMOKE_RPS="${SMOKE_RPS:-4}"                  # synthetic requests per second (default minInvocations is 50 per window)
SMOKE_WARMUP="${SMOKE_WARMUP:-180}"          # seconds of traffic before a canary deploy (CloudWatch baseline)
SMOKE_CT_DELAY="${SMOKE_CT_DELAY:-600}"      # seconds after the last step before CloudTrail is queried (0 = skip the wait)
SMOKE_CT_ALL="${SMOKE_CT_ALL:-0}"            # 1 = do not filter CloudTrail events by caller
SMOKE_KILL_TIMEOUT="${SMOKE_KILL_TIMEOUT:-300}"   # seconds to wait for the first UPDATE_ALIAS CONFIRMED
SMOKE_LEASE_TIMEOUT="${SMOKE_LEASE_TIMEOUT:-540}" # seconds to wait for 'expired at'
SMOKE_CT_WAIT_S1="${SMOKE_CT_WAIT_S1:-100}"   # seconds to wait for CloudTrail after scenario 1 (management events appear in ~1-2 min)
SMOKE_DEPLOY_MAX="${SMOKE_DEPLOY_MAX:-60}"   # expected max seconds of `deploy` after the build (scenario 1)
SMOKE_WARMUP_PROG="${SMOKE_WARMUP_PROG:-330}" # seconds of traffic before a progressive deploy (scenarios 8, 9): > the 300 s traffic lookback
SMOKE_SAMPLE_MAX="${SMOKE_SAMPLE_MAX:-180}"   # max alias samples (one per 5 s) of the alias sampler (scenarios 8, 9)
SMOKE_ACCOUNT="776658659836"
SMOKE_URL="https://esjwqzhx47.execute-api.us-east-2.amazonaws.com/trace"
SMOKE_FUNCS="tracehttp traceconsumer valkeyload eventtracktest"
SMOKE_HANDLER_REL="services/platform-test/cmd/http/tracehttp/handler/bootstrap.go"

# Canary with dev limits (each wait <= 60 s; hold = metrics delay + window = 60 s; one step).
CANARY=(--rollout canary --rollout-steps 10 --rollout-step-seconds 60 --rollout-metrics-delay-seconds 30 --rollout-evaluation-seconds 30)

# Progressive rollout of scenarios 8 and 9: four stages, each held up to 45 s (an early decision may end a hold sooner).
# Run them with SMOKE_RPS=20 so tracehttp is classified as high traffic over the 300 s lookback.
PROGRESSIVE=(--rollout gradual --rollout-steps 5,20,50,75 --rollout-step-seconds 45)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CMD="${1:-}"
[ -n "$CMD" ] || { sed -n 2,3p "${BASH_SOURCE[0]}"; exit 64; }

die() { echo "smoke-dev: $*" >&2; exit 1; }

# ---------------------------------------------------------------- environment
[ -r "$SMOKE_ENV" ] || die "env file not readable: $SMOKE_ENV (set SMOKE_ENV)"
set +u
# shellcheck disable=SC1090
. "$SMOKE_ENV" || die "sourcing $SMOKE_ENV failed (wrong account?)"
set -u
# The CLI is built from the checkout that holds this script, unless SMOKE_DD_REPO says otherwise.
DD_REPO="${SMOKE_DD_REPO:-$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)}"
for v in PILOT_DIR DD_REPO API_REPO AWS_PROFILE REGION SERVICE STAGE DRAFT_DEPLOY_STATE_TABLE \
         DRAFT_DEPLOY_PACKAGE_BUCKET DRAFT_DEPLOY_RESULT_FILE PK GITHUB_REPOSITORY GITHUB_TOKEN GITHUB_ACTOR; do
  [ -n "${!v:-}" ] || die "variable $v is empty (fix $SMOKE_ENV)"
done
[ "$AWS_PROFILE" = "draftea-dev" ] || die "AWS_PROFILE must be draftea-dev, got $AWS_PROFILE"
[ "$REGION" = "us-east-2" ] && [ "${AWS_REGION:-}" = "us-east-2" ] || die "REGION and AWS_REGION must be us-east-2"
[ -d "$API_REPO/.git" ] || [ -f "$API_REPO/.git" ] || die "API_REPO is not a git checkout: $API_REPO"
[ -s "$PILOT_DIR/run-ids.txt" ] || die "$PILOT_DIR/run-ids.txt is empty (the env file fills it)"

RUN_DIR="${SMOKE_RUN_DIR:-}"
if [ "$CMD" = "report" ] && [ -n "${2:-}" ]; then RUN_DIR="$2"; fi
[ -n "$RUN_DIR" ] || RUN_DIR="$PILOT_DIR/smoke/$(date +%Y%m%d-%H%M%S)"
case "$RUN_DIR" in "$PILOT_DIR"/smoke/*) ;; *) die "run dir must be under $PILOT_DIR/smoke/: $RUN_DIR" ;; esac
mkdir -p "$RUN_DIR" || die "cannot create $RUN_DIR"
RESULTS="$RUN_DIR/results.tsv"; touch "$RESULTS"
BIN="$PILOT_DIR/draft-deploy"
HANDLER="$API_REPO/$SMOKE_HANDLER_REL"
HANDLER_BAK="$RUN_DIR/bootstrap.go.orig"
TRAFFIC_PID_FILE="$RUN_DIR/traffic.pid"
BG_PID=""
SAMPLER_PID=""
export AWS_PAGER=""

# ---------------------------------------------------------------- helpers (the runbook's, plus timing)
dd() { "$BIN" "$@"; }
next_run() {
  GITHUB_RUN_ID=$(head -n 1 "$PILOT_DIR/run-ids.txt") GITHUB_RUN_ATTEMPT=1
  export GITHUB_RUN_ID GITHUB_RUN_ATTEMPT
  tail -n +2 "$PILOT_DIR/run-ids.txt" > "$PILOT_DIR/run-ids.tmp" && mv "$PILOT_DIR/run-ids.tmp" "$PILOT_DIR/run-ids.txt"
  [ -n "$GITHUB_RUN_ID" ] || die "run-ids.txt exhausted: refill it (see the runbook)"
  echo "run id $GITHUB_RUN_ID attempt $GITHUB_RUN_ATTEMPT" >> "$LOG"
}
rid() { echo "smoke-$1-$(date +%Y%m%d%H%M%S)"; }
ledger() {
  aws dynamodb query --region "$REGION" --table-name "$DRAFT_DEPLOY_STATE_TABLE" \
    --key-condition-expression 'PK = :pk AND begins_with(SK, :sk)' \
    --expression-attribute-values "{\":pk\":{\"S\":\"$PK\"},\":sk\":{\"S\":\"OP#$1\"}}" \
    --output json | jq -r '.Items[] | [.SK.S, (.kind.S // ""), (.status.S // ""), (.function.S // "")] | @tsv'
}
st() { dd status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --profile "$AWS_PROFILE"; }
st_field() { st 2>/dev/null | awk -v k="$1:" '$1==k {print $2; exit}'; }   # Availability, Generation
op_id() { st 2>/dev/null | awk '$1=="Operation:" && $2 ~ /^op-/ {print $2; exit}'; }
fn_name() { echo "$SERVICE-$STAGE-$1"; }
now() { date +%s; }
api_head() { git -C "$API_REPO" rev-parse HEAD; }

alias_versions() {  # one line per function: key=version[+routing]
  local k
  for k in $SMOKE_FUNCS; do
    printf '%s=%s\n' "$k" "$(aws lambda get-alias --region "$REGION" --function-name "$(fn_name "$k")" --name live \
      --query '[FunctionVersion,RoutingConfig.AdditionalVersionWeights]' --output text 2>&1 | tr '\t\n' '  ')"
  done
}

result_json() { jq -r "$1" "$DRAFT_DEPLOY_RESULT_FILE" 2>/dev/null || true; }
save_result() { [ -f "$DRAFT_DEPLOY_RESULT_FILE" ] && cp "$DRAFT_DEPLOY_RESULT_FILE" "$RUN_DIR/$1.result.json"; : ; }

# record <scenario> <expected> <PASS|FAIL> <detail> <secs> <t0> <t1>
record() {
  printf '%s\t%s\t%s %s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" "$6" "$7" >> "$RESULTS"
  printf '[%s] %-4s expected: %s | result: %s %s | %ss\n' "$3" "$1" "$2" "$3" "$4" "$5"
}

begin() {  # begin <name>: sets LOG, T0, GITHUB_SHA
  NAME="$1"; LOG="$RUN_DIR/$1.log"; : > "$LOG"; T0=$(now)
  GITHUB_SHA=$(api_head); export GITHUB_SHA
  echo "== $NAME start $(date -u +%FT%TZ) sha=$GITHUB_SHA" >> "$LOG"
  echo "-- $NAME: starting (log $LOG)"
}

# timed_dd <label> args...: runs the CLI, appends to LOG, sets EXIT and SECS
timed_dd() {
  local label="$1"; shift
  local s; s=$(now)
  { echo "-- $label: draft-deploy $*"; } >> "$LOG"
  rm -f "$DRAFT_DEPLOY_RESULT_FILE"   # a command that fails before writing a result must not read the previous one
  dd "$@" >> "$LOG" 2>&1; EXIT=$?
  SECS=$(( $(now) - s ))
  echo "-- $label: exit=$EXIT secs=$SECS" >> "$LOG"
}

# ---------------------------------------------------------------- local code edits (never committed)
edit_backup() { [ -f "$HANDLER_BAK" ] || cp "$HANDLER" "$HANDLER_BAK"; }
edit_restore() {
  [ -f "$HANDLER_BAK" ] || return 0
  cp "$HANDLER_BAK" "$HANDLER" && rm -f "$HANDLER_BAK"
}
edit_ok() {  # new body of GET /trace: "type": "http" -> "http-smoke-<tag>"
  edit_restore; edit_backup
  # unique per run (the package hash is content addressed: the same code would reuse a package prepared against an older generation)
  perl -0pi -e "s/\"type\": \"http\",/\"type\": \"http-smoke-$1-$(date +%s)\",/" "$HANDLER"
  grep -q "http-smoke-$1-" "$HANDLER" || { echo "edit_ok did not apply" >> "$LOG"; return 1; }
}
edit_broken() {  # the health ping (CheckHealthRequest) now returns an error: the preflight fails
  edit_restore; edit_backup
  perl -0pi -e 's/(health\.CheckHealthRequest\(ctx\) \{\s*return events\.APIGatewayV2HTTPResponse\{\}, )nil/$1echo.NewHTTPError(500, "smoke-broken-health")/' "$HANDLER"
  grep -q 'smoke-broken-health' "$HANDLER" || { echo "edit_broken did not apply" >> "$LOG"; return 1; }
}

# Scenario 9 edit: the health ping still returns early (the preflight passes) and about 10% of the real requests return a Go error
# from the Lambda handler. The Lambda runtime reports a returned error as an invocation error (CloudWatch `Errors`), unlike an
# echo HTTP 500 that is a well formed response. The decorators (datadog, health, deadline) pass the error through. Adds "math/rand"
# to the import block (sorted: after "log/slog") and the check right after the health branch; the marker is unique per run.
edit_prog_broken() {
  edit_restore; edit_backup
  SMOKE_MARK="smoke-prog-broken-$(date +%s)" perl -0pi -e '
    s/(\t"log\/slog"\n)(?!\t"math\/rand")/$1\t"math\/rand"\n/ or die "import anchor not found\n";
    s/(health\.CheckHealthRequest\(ctx\) \{\s*return events\.APIGatewayV2HTTPResponse\{\}, nil\s*\}\n)/$1\n\t\t\tif rand.Intn(10) == 0 {\n\t\t\t\treturn events.APIGatewayV2HTTPResponse{}, echo.NewHTTPError(http.StatusInternalServerError, "$ENV{SMOKE_MARK}")\n\t\t\t}\n/ or die "health branch anchor not found\n";
  ' "$HANDLER" 2>>"$LOG" || { echo "edit_prog_broken: perl failed" >> "$LOG"; return 1; }
  grep -q 'smoke-prog-broken-' "$HANDLER" && grep -q '"math/rand"' "$HANDLER" || { echo "edit_prog_broken did not apply" >> "$LOG"; return 1; }
}

# ---------------------------------------------------------------- synthetic traffic
traffic_start() {  # traffic_start [warmup seconds, default SMOKE_WARMUP]
  if [ -s "$TRAFFIC_PID_FILE" ] && kill -0 "$(cat "$TRAFFIC_PID_FILE")" 2>/dev/null; then return 0; fi
  # SMOKE_PAR parallel loops: ONE sequential curl loop only reaches ~1.6 req/s (each call takes ~0.6 s), which never gives the
  # canary its minimum of invocations. Each loop sleeps so that the total is about SMOKE_RPS (the tracehttp reserved concurrency is 10).
  local wu="${1:-$SMOKE_WARMUP}"
  local par="${SMOKE_PAR:-16}" iv; iv=$(awk "BEGIN{v=$par/$SMOKE_RPS-0.45; if (v<0) v=0; printf \"%.3f\", v}")
  ( for _ in $(seq 1 "$par"); do ( while :; do curl -s -o /dev/null -m 5 "$SMOKE_URL"; sleep "$iv"; done ) & done; wait ) >/dev/null 2>&1 &
  echo $! > "$TRAFFIC_PID_FILE"; now > "$TRAFFIC_PID_FILE.t0"
  echo "traffic loop started pid $(cat "$TRAFFIC_PID_FILE") at ~${SMOKE_RPS} rps" >> "$LOG"
  echo "-- traffic: ~${SMOKE_RPS} rps, warm-up ${wu}s (CloudWatch baseline)"
  sleep "$wu"
}
# traffic_warm <secs>: traffic must have been running for at least <secs> seconds (starts it when it is not running).
traffic_warm() {
  traffic_start 0
  local t0 left; t0=$(cat "$TRAFFIC_PID_FILE.t0" 2>/dev/null); [ -n "$t0" ] || t0=$(now)
  left=$(( t0 + $1 - $(now) ))
  if [ "$left" -gt 0 ]; then echo "-- traffic warm-up: ${left}s more (total $1s at ~${SMOKE_RPS} rps)"; sleep "$left"; fi
  echo "traffic warm for >= $1s at ~${SMOKE_RPS} rps" >> "$LOG"
}
traffic_stop() {
  [ -s "$TRAFFIC_PID_FILE" ] || return 0
  local p; p=$(cat "$TRAFFIC_PID_FILE"); pkill -P "$p" 2>/dev/null; kill "$p" 2>/dev/null; rm -f "$TRAFFIC_PID_FILE" "$TRAFFIC_PID_FILE.t0"; return 0
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  traffic_stop
  alias_sampler_stop
  if [ -n "$BG_PID" ] && kill -0 "$BG_PID" 2>/dev/null; then kill -INT "$BG_PID" 2>/dev/null; sleep 5; fi
  edit_restore
  if git -C "$API_REPO" status --porcelain 2>/dev/null | grep -q .; then
    echo "WARNING: the api checkout is not clean after the run:" >&2
    git -C "$API_REPO" status --short >&2
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# ---------------------------------------------------------------- shared checks
account_check() {
  local acct; acct=$(aws sts get-caller-identity --query Account --output text 2>/dev/null) || return 1
  [ "$acct" = "$SMOKE_ACCOUNT" ]
}
# need_bin: the CLI must be built from THIS checkout's HEAD: a stale binary silently tests old code (it happened: a canary study
# ran with a binary built before the polling judge). Rebuild when the recorded commit differs.
need_bin() {
  local head; head=$(git -C "$DD_REPO" rev-parse HEAD)
  if [ ! -x "$BIN" ] || [ "$(cat "$BIN.sha" 2>/dev/null)" != "$head" ]; then
    echo "-- building the CLI from $DD_REPO @ ${head:0:10}"
    ( cd "$DD_REPO" && go build -o "$BIN" . ) || die "go build failed"
    echo "$head" > "$BIN.sha"
  fi
}
need_ready() {
  account_check || die "REFUSING: account is not $SMOKE_ACCOUNT"
  need_bin
  [ -z "$(git -C "$API_REPO" status --porcelain)" ] || die "api checkout is not clean before the scenario"
}
ensure_available() {
  local a; a=$(st_field Availability)
  [ "$a" = "AVAILABLE" ]
}
body_has() {  # body_has <needle> [seconds]: poll GET /trace
  local i=0 max="${2:-30}"
  while [ "$i" -lt "$max" ]; do
    curl -s -m 5 "$SMOKE_URL" | grep -q "$1" && return 0
    sleep 2; i=$((i + 2))
  done
  return 1
}
reason() { local o; o=$(result_json '.result + " " + (.reason // "") + " " + (.failReason // "")'); echo "${o:-no-result-file}"; }

# ---------------------------------------------------------------- progressive helpers (scenarios 8 and 9)
# alias_sampler_start <function> <file>: every 5 s, one JSON line {"v":<FunctionVersion>,"w":<AdditionalVersionWeights|null>,"t":<epoch>}
# of the live alias (get-alias, live). It stops at alias_sampler_stop or after SMOKE_SAMPLE_MAX samples.
alias_sampler_start() {
  local fn="$1" out="$2"; rm -f "$out" "$out.stop"
  (
    i=0
    while [ ! -e "$out.stop" ] && [ "$i" -lt "$SMOKE_SAMPLE_MAX" ]; do
      aws lambda get-alias --region "$REGION" --function-name "$fn" --name live \
        --query '{v:FunctionVersion,w:RoutingConfig.AdditionalVersionWeights}' --output json 2>/dev/null \
        | jq -c --arg t "$(date +%s)" '. + {t: ($t|tonumber)}' >> "$out" 2>/dev/null
      sleep 5; i=$((i + 1))
    done
  ) &
  SAMPLER_PID=$!
  SAMPLER_OUT="$out"
}
alias_sampler_stop() {
  [ -n "$SAMPLER_PID" ] || return 0
  [ -z "${SAMPLER_OUT:-}" ] || touch "$SAMPLER_OUT.stop"
  pkill -P "$SAMPLER_PID" 2>/dev/null; kill "$SAMPLER_PID" 2>/dev/null; wait "$SAMPLER_PID" 2>/dev/null
  SAMPLER_PID=""; return 0
}
# split_summary <samples file>: "samples=N split-samples=M max-green-weight=W last-split=<version>:<weights>@<epoch>"
split_summary() {
  local f="$1" n m mx last
  n=$(wc -l < "$f" 2>/dev/null | tr -d ' '); n=${n:-0}
  m=$(jq -r 'select(.w != null) | .t' "$f" 2>/dev/null | wc -l | tr -d ' ')
  mx=$(jq -r 'select(.w != null) | (.w | to_entries[0].value)' "$f" 2>/dev/null | sort -g | tail -n 1)
  last=$(jq -r 'select(.w != null) | "\(.v):\(.w|tostring)@\(.t)"' "$f" 2>/dev/null | tail -n 1)
  echo "samples=${n} split-samples=${m:-0} max-green-weight=${mx:-none} last-split=${last:-none}"
}
# sampled_final_clean <samples file>: the last sample has no routing split (alias on one version)
sampled_final_clean() { [ "$(tail -n 1 "$1" 2>/dev/null | jq -r '.w == null' 2>/dev/null)" = true ]; }

ledger_json() {  # ledger_json <sort key prefix>: raw ledger rows
  aws dynamodb query --region "$REGION" --table-name "$DRAFT_DEPLOY_STATE_TABLE" \
    --key-condition-expression 'PK = :pk AND begins_with(SK, :sk)' \
    --expression-attribute-values "{\":pk\":{\"S\":\"$PK\"},\":sk\":{\"S\":\"$1\"}}" --output json
}
# moves <op> <function suffix>: the CONFIRMED UPDATE_ALIAS steps of one function, in ledger order: "<confirmedAt ms>\t<greenPercent>\t<version>".
# confirmedAt is Step.ConfirmedAt (Unix ms of the store clock); 0 means the row has none.
moves() {
  local j; j=$(ledger_json "OP#$1#STEP#") || return 1
  printf '%s' "$j" | jq -r --arg f "$2" '.Items[]
    | select(.kind.S == "UPDATE_ALIAS" and .status.S == "CONFIRMED" and ((.function.S // "") | endswith($f)))
    | [(.confirmedAt.N // "0"), (.desired.S | fromjson | (.greenPercent | tostring), .version)] | @tsv'
}
# stage_durations <moves file>: forward moves only (same version as the first move). For each stage, the time from its move to the next
# move, and whether the hold ended early (< 45 s, the early decision) or dwelt the full hold. Prints "n/a" without confirmedAt.
stage_durations() {
  awk -F'\t' '
    NR == 1 { v = $3 }
    $3 == v { n++; t[n] = $1; p[n] = $2 }
    END {
      if (n < 2) { print "n/a"; exit }
      for (i = 1; i < n; i++) {
        if (t[i] + 0 == 0 || t[i+1] + 0 == 0) { printf "%s%%->%s%%:n/a ", p[i], p[i+1]; continue }
        d = (t[i+1] - t[i]) / 1000
        printf "%s%%->%s%%:%.1fs(%s) ", p[i], p[i+1], d, (d < 45 ? "early" : "full-hold")
      }
      printf "\n"
    }' "$1"
}
# traffic_class <op>: trafficClass of the tracehttp FUNCTION row of the ledger ("" when absent)
traffic_class() {
  local j; j=$(ledger_json "OP#$1#FUNCTION#") || return 1
  printf '%s' "$j" | jq -r '.Items[] | select(.SK.S | endswith("tracehttp")) | (.trafficClass.S // empty)' | head -n 1
}
# prog_class <op>: sets CLS and CLS_SRC (ledger FUNCTION row, else the deploy log); returns 1 when it is not with_traffic.
prog_class() {
  CLS=$(traffic_class "$1" 2>>"$LOG"); CLS_SRC=ledger
  if [ -z "$CLS" ]; then CLS=$(grep -oE 'with_traffic|traffic[_ ]class[=: ]+[a-z_]+' "$LOG" | head -n 1); CLS_SRC=log; fi
  if [ -z "$CLS" ]; then CLS="not-found"; CLS_SRC="neither the ledger FUNCTION row nor the deploy log show the traffic class"; return 1; fi
  case "$CLS" in *with_traffic*) return 0 ;; esac
  return 1
}
# judgment_lines: the canary-metrics and judgment lines of the deploy log, saved and printed
judgment_lines() {
  grep -iE 'canary-metrics|inconclusive|degraded|judg|exceeded policy|errors before|errors with low traffic|rolled back' "$LOG" > "$RUN_DIR/$NAME.judgment.txt"
  sed 's/^/   | /' "$RUN_DIR/$NAME.judgment.txt"
}

# ---------------------------------------------------------------- scenario 0: preflight
s0() {
  begin 0; local ok=1 d=""
  account_check && d="$d account-ok" || { ok=0; d="$d ACCOUNT-WRONG"; }
  local a; a=$(st_field Availability); [ "$a" = "AVAILABLE" ] && d="$d state=AVAILABLE" || { ok=0; d="$d state=${a:-unknown}"; }
  ( cd "$DD_REPO" && go build -o "$BIN" . ) >> "$LOG" 2>&1 && { git -C "$DD_REPO" rev-parse HEAD > "$BIN.sha"; d="$d build-ok"; } || { ok=0; d="$d BUILD-FAILED"; }
  [ -z "$(git -C "$API_REPO" status --porcelain)" ] && d="$d api-clean" || { ok=0; d="$d API-DIRTY"; }
  git -C "$API_REPO" log --grep='#10714' --oneline -1 | grep -q . && d="$d has-10714" || { ok=0; d="$d NO-10714"; }
  [ "$(git -C "$DD_REPO" rev-parse --abbrev-ref HEAD)" ] && echo "dd repo: $DD_REPO @ $(git -C "$DD_REPO" rev-parse --short HEAD)" >> "$LOG"
  local k; for k in $SMOKE_FUNCS; do
    aws lambda get-alias --region "$REGION" --function-name "$(fn_name "$k")" --name live >/dev/null 2>&1 || { ok=0; d="$d no-alias-$k"; }
  done
  record 0 "account $SMOKE_ACCOUNT, AVAILABLE, build, api clean with #10714" "$([ $ok = 1 ] && echo PASS || echo FAIL)" "$d" "$(( $(now) - T0 ))" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 1: direct deploy with timing
s1() {
  need_ready; begin 1
  ensure_available || { record 1 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  local before; before=$(alias_versions); echo "$before" > "$RUN_DIR/1.aliases.before"
  edit_ok s1 || { record 1 "edit applies" FAIL "edit failed" 0 "$T0" "$(now)"; return; }
  # build = `prepare` (compile + upload, content addressed). The deploy below prepares again with a warm go cache.
  timed_dd build prepare --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"
  local build_s=$SECS
  next_run; REQ=$(rid direct)
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" --rollout direct --rollout-watch-seconds 0
  local deploy_s=$SECS dex=$EXIT; save_result 1
  st >> "$LOG" 2>&1
  local res; res=$(result_json .result)
  local body=no; body_has "http-smoke-s1" 30 && body=yes
  alias_versions > "$RUN_DIR/1.aliases.after"
  # CloudTrail shows management events ~1-2 min after they happen: wait, then measure from the first UpdateFunctionCode.
  local t_end; t_end=$(now); echo "-- waiting ${SMOKE_CT_WAIT_S1}s for CloudTrail to measure the deploy after the build" >> "$LOG"; sleep "$SMOKE_CT_WAIT_S1"
  local ab moved; read -r ab moved < <(after_build_stats "$T0" "$t_end")
  local ok=1; [ "$dex" = 0 ] && [ "$res" = SUCCEEDED ] && [ "$body" = yes ] || ok=0
  if [ "$ab" != "n/a" ]; then [ "$ab" -lt "$SMOKE_DEPLOY_MAX" ] || ok=0; else echo "-- CloudTrail not ready: after-build time n/a (run 'report')" >> "$LOG"; fi
  record 1 "exit 0, SUCCEEDED, new body, deploy after build < ${SMOKE_DEPLOY_MAX}s (CloudTrail: first UpdateFunctionCode to end)" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex $res body=$body prepare=${build_s}s deploy-incl-rebuild=${deploy_s}s after-build=${ab}s traffic-moved-at=${moved}s" "$(( build_s + deploy_s ))" "$T0" "$(now)"
  edit_restore
}

# ---------------------------------------------------------------- scenario 2: broken version
s2() {
  need_ready; begin 2
  ensure_available || { record 2 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  local before gen0; before=$(alias_versions); gen0=$(st_field Generation)
  edit_broken || { record 2 "edit applies" FAIL "edit failed" 0 "$T0" "$(now)"; return; }
  next_run; REQ=$(rid broken)
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" --rollout direct
  local dex=$EXIT s=$SECS; save_result 2
  edit_restore
  local res av gen1 after; res=$(result_json .result); av=$(st_field Availability); gen1=$(st_field Generation); after=$(alias_versions)
  st >> "$LOG" 2>&1
  local ok=1; [ "$dex" = 1 ] && [ "$res" = FAILED ] && [ "$av" = AVAILABLE ] && [ "$gen0" = "$gen1" ] && [ "$before" = "$after" ] || ok=0
  record 2 "exit 1, FAILED, AVAILABLE, same generation, aliases unchanged" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex $(reason) state=$av gen=$gen0->$gen1 aliases-same=$([ "$before" = "$after" ] && echo yes || echo NO)" "$s" "$T0" "$(now)"
}

# ---------------------------------------------------------------- kill -9 round (used by 3 and 4)
# kill_round <tag>: deploys a canary of tracehttp in the background, kills it after the first UPDATE_ALIAS
# CONFIRMED, waits for the lease to expire. Sets KR_OK, KR_DETAIL, KR_REQ, KR_STATE. Leaves the service open.
kill_round() {
  local tag="$1"; KR_OK=0; KR_DETAIL=""
  edit_ok "$tag" || { KR_DETAIL="edit failed"; return; }
  traffic_start
  next_run; KR_REQ=$(rid "kill$tag")
  echo "-- deploy in background (request id $KR_REQ)" >> "$LOG"
  "$BIN" deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$KR_REQ" "${CANARY[@]}" >> "$LOG" 2>&1 &
  BG_PID=$!
  local t=0 op="" n=0
  while [ "$t" -lt "$SMOKE_KILL_TIMEOUT" ]; do
    kill -0 "$BG_PID" 2>/dev/null || { KR_DETAIL="deploy ended before the kill (too fast?)"; wait "$BG_PID"; BG_PID=""; return; }
    [ -n "$op" ] || op=$(op_id)
    if [ -n "$op" ]; then
      n=$(ledger "$op" 2>/dev/null | grep -c 'UPDATE_ALIAS.*CONFIRMED')
      [ "${n:-0}" -ge 1 ] && break
    fi
    sleep 3; t=$((t + 3))
  done
  [ "${n:-0}" -ge 1 ] || { KR_DETAIL="no UPDATE_ALIAS CONFIRMED in ${SMOKE_KILL_TIMEOUT}s"; return; }
  kill -9 "$BG_PID" 2>/dev/null; wait "$BG_PID" 2>/dev/null; BG_PID=""
  echo "-- kill -9 sent after UPDATE_ALIAS CONFIRMED (op $op) at $(date -u +%FT%TZ)" >> "$LOG"
  sleep 5
  KR_STATE=$(st_field Availability); st >> "$LOG" 2>&1
  echo "-- state right after kill: $KR_STATE" >> "$LOG"
  case "$KR_STATE" in BUSY|BLOCKED) ;; *) KR_DETAIL="state after kill is $KR_STATE (expected BUSY or BLOCKED)"; return ;; esac
  t=0
  while [ "$t" -lt "$SMOKE_LEASE_TIMEOUT" ]; do
    st 2>/dev/null | grep -q 'expired at' && break
    sleep 15; t=$((t + 15))
  done
  [ "$t" -lt "$SMOKE_LEASE_TIMEOUT" ] || { KR_DETAIL="lease did not expire in ${SMOKE_LEASE_TIMEOUT}s"; return; }
  KR_DETAIL="killed in the hold, state=$KR_STATE, lease expired after ${t}s"
  KR_OK=1
}

# ---------------------------------------------------------------- scenario 4: kill -9 then resume
s4() {
  need_ready; begin 4
  ensure_available || { record 4 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  kill_round r1
  if [ "$KR_OK" != 1 ]; then record 4 "kill -9, BUSY/BLOCKED, lease expiry, resume SUCCEEDED" FAIL "$KR_DETAIL" "$(( $(now) - T0 ))" "$T0" "$(now)"; edit_restore; return; fi
  # resume: same GITHUB_SHA (edit is uncommitted, HEAD is unchanged), same rollout flags. resume has no --request-id.
  next_run
  timed_dd resume resume --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" "${CANARY[@]}"
  local rex=$EXIT rs=$SECS; save_result 4
  local av res; av=$(st_field Availability); res=$(result_json .result)
  edit_restore
  local ok=1; [ "$rex" = 0 ] && [ "$av" = AVAILABLE ] || ok=0
  record 4 "kill -9 -> BUSY/BLOCKED -> lease expiry -> resume exit 0, AVAILABLE" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "$KR_DETAIL; resume exit=$rex ${res} state=$av resume=${rs}s" "$(( $(now) - T0 ))" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 3: kill -9 then rollback (3b)
s3() {
  need_ready; begin 3
  ensure_available || { record 3 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  local before; before=$(alias_versions)
  kill_round r2
  if [ "$KR_OK" != 1 ]; then record 3 "kill -9, lease expiry, rollback exit 0 or 6" FAIL "$KR_DETAIL" "$(( $(now) - T0 ))" "$T0" "$(now)"; edit_restore; return; fi
  next_run
  timed_dd rollback rollback --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --profile "$AWS_PROFILE"
  local rex=$EXIT rs=$SECS
  edit_restore
  local av after; av=$(st_field Availability); after=$(alias_versions); st >> "$LOG" 2>&1
  local ok=1; { [ "$rex" = 0 ] || [ "$rex" = 6 ]; } && [ "$av" = AVAILABLE ] && [ "$before" = "$after" ] || ok=0
  record 3 "rollback exit 0 (or 6, informative healthcheck), aliases back, AVAILABLE" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "$KR_DETAIL; rollback exit=$rex state=$av aliases-back=$([ "$before" = "$after" ] && echo yes || echo NO) rollback=${rs}s" "$(( $(now) - T0 ))" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 5: --function is rejected with HTTP API routes
s5() {
  need_ready; begin 5
  ensure_available || { record 5 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  local before after; before=$(alias_versions)
  next_run; REQ=$(rid function)
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" --function tracehttp --rollout direct
  local dex=$EXIT s=$SECS; after=$(alias_versions)
  local ok=1
  [ "$dex" = 1 ] && grep -q -- '--function cannot be combined with HTTP API routes' "$LOG" && [ "$before" = "$after" ] || ok=0
  record 5 "exit 1, '--function cannot be combined with HTTP API routes', aliases untouched" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex rejected=$(grep -q -- 'cannot be combined with HTTP API routes' "$LOG" && echo yes || echo NO) aliases-same=$([ "$before" = "$after" ] && echo yes || echo NO)" "$s" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 6: canary with synthetic traffic
s6() {
  need_ready; begin 6
  ensure_available || { record 6 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  edit_ok s6 || { record 6 "edit applies" FAIL "edit failed" 0 "$T0" "$(now)"; return; }
  traffic_start
  next_run; REQ=$(rid canary)
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" "${CANARY[@]}"
  local dex=$EXIT s=$SECS; save_result 6
  edit_restore
  local res degraded holds metrics; res=$(result_json .result)
  degraded=$( { grep -i 'degraded to direct' "$LOG"; grep -i 'degraded to direct' "$RUN_DIR/6.result.json" 2>/dev/null; } | wc -l | tr -d ' ')
  holds=$(grep -ic 'hold' "$LOG")
  local incon; incon=$(grep -ic 'inconclusive' "$LOG" || true); metrics=$(grep 'canary-metrics' "$LOG" | tr '\n' ';')
  body_has "http-smoke-s6" 30 && local body=yes || local body=no
  local ok=1; [ "$dex" = 0 ] && [ "$res" = SUCCEEDED ] && [ "$degraded" = 0 ] && [ "$body" = yes ] || ok=0
  record 6 "exit 0, SUCCEEDED, NOT degraded to direct, one hold (about 60 s)" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex $res degraded-warnings=$degraded hold-lines-in-log=$holds inconclusive=$incon ${metrics} body=$body deploy=${s}s rps=$SMOKE_RPS" "$s" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 7: not implemented
s7() { begin 7; echo "parallel10: not implemented, needs owner approval"; record 7 "needs owner approval" SKIP "not implemented" 0 "$T0" "$(now)"; }

# ---------------------------------------------------------------- scenario 8: progressive ok
s8() {
  need_ready; begin 8
  ensure_available || { record 8 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  [ "$SMOKE_RPS" -ge 20 ] 2>/dev/null || echo "-- WARNING: SMOKE_RPS=$SMOKE_RPS < 20: tracehttp may not be classified as high traffic (run with SMOKE_RPS=20)" | tee -a "$LOG"
  local before; before=$(alias_versions); echo "$before" > "$RUN_DIR/8.aliases.before"
  edit_ok s8 || { edit_restore; record 8 "edit applies" FAIL "edit failed" 0 "$T0" "$(now)"; return; }
  traffic_warm "$SMOKE_WARMUP_PROG"
  next_run; REQ=$(rid progok)
  alias_sampler_start "$(fn_name tracehttp)" "$RUN_DIR/8.alias-samples.jsonl"
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" "${PROGRESSIVE[@]}"
  local dex=$EXIT s=$SECS; alias_sampler_stop; save_result 8
  edit_restore
  local res op after av; res=$(result_json .result); op=$(result_json .operationId); after=$(alias_versions); av=$(st_field Availability)
  st >> "$LOG" 2>&1
  local ok=1 why=""
  [ "$dex" = 0 ] && [ "$res" = SUCCEEDED ] || { ok=0; why="$why exit-or-result;"; }
  # final alias: the new version, no routing split (text output of get-alias: "<version> None")
  local b_ver a_ver; b_ver=$(printf '%s\n' "$before" | sed -n 's/^tracehttp=\([^ ]*\).*/\1/p'); a_ver=$(printf '%s\n' "$after" | sed -n 's/^tracehttp=\([^ ]*\).*/\1/p')
  printf '%s\n' "$after" | grep '^tracehttp=' | grep -q 'None *$' && [ -n "$a_ver" ] && [ "$a_ver" != "$b_ver" ] || { ok=0; why="$why alias-not-on-new-version-without-split;"; }
  local body=no; body_has "http-smoke-s8" 30 && body=yes; [ "$body" = yes ] || { ok=0; why="$why body;"; }
  [ "$av" = AVAILABLE ] || { ok=0; why="$why not-AVAILABLE;"; }
  local cls_txt
  if prog_class "$op"; then cls_txt="trafficClass=$CLS($CLS_SRC)"; else ok=0; cls_txt="TRAFFIC-CLASS=$CLS($CLS_SRC) expected with_traffic"; why="$why traffic-class;"; fi
  # per-stage durations from the ledger (Step.ConfirmedAt)
  moves "$op" tracehttp > "$RUN_DIR/8.moves.tsv" 2>>"$LOG"
  local nm dur src=ledger; nm=$(wc -l < "$RUN_DIR/8.moves.tsv" | tr -d ' '); dur=$(stage_durations "$RUN_DIR/8.moves.tsv")
  if [ "$dur" = "n/a" ] || [ "${nm:-0}" -lt 2 ] || awk -F'\t' '$1 + 0 == 0 {f = 1} END {exit !f}' "$RUN_DIR/8.moves.tsv"; then
    src="ledger-unavailable: the deploy log has no per-move timestamps this script can read; see $LOG and $RUN_DIR/8.alias-samples.jsonl (5 s samples)"
    dur="n/a"
  fi
  [ "${nm:-0}" = 5 ] || why="$why moves=$nm(expected 5: 5,20,50,75,100);"
  echo "-- stage durations (source $src): $dur" | tee -a "$LOG"
  echo "-- judgment lines of the deploy log:"; judgment_lines
  record 8 "exit 0, SUCCEEDED, live alias on the new version, no split, new body, trafficClass with_traffic" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex $res body=$body state=$av a-moves=$nm $cls_txt stages[$dur] $(split_summary "$RUN_DIR/8.alias-samples.jsonl") $why deploy=${s}s rps=$SMOKE_RPS" "$s" "$T0" "$(now)"
}

# ---------------------------------------------------------------- scenario 9: progressive broken (runtime errors in ~10% of the real requests)
s9() {
  need_ready; begin 9
  ensure_available || { record 9 "service AVAILABLE" FAIL "service is not AVAILABLE" 0 "$T0" "$(now)"; return; }
  [ "$SMOKE_RPS" -ge 20 ] 2>/dev/null || echo "-- WARNING: SMOKE_RPS=$SMOKE_RPS < 20: tracehttp may not be classified as high traffic (run with SMOKE_RPS=20)" | tee -a "$LOG"
  local before gen0; before=$(alias_versions); gen0=$(st_field Generation); echo "$before" > "$RUN_DIR/9.aliases.before"
  edit_prog_broken || { edit_restore; record 9 "edit applies" FAIL "edit failed" 0 "$T0" "$(now)"; return; }
  cp "$HANDLER" "$RUN_DIR/9.bootstrap.go.edited"
  traffic_warm "$SMOKE_WARMUP_PROG"
  next_run; REQ=$(rid progbroken)
  alias_sampler_start "$(fn_name tracehttp)" "$RUN_DIR/9.alias-samples.jsonl"
  timed_dd deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" "${PROGRESSIVE[@]}"
  local dex=$EXIT s=$SECS; save_result 9
  edit_restore
  sleep 6   # one more sample after the deploy ended
  alias_sampler_stop
  local res op av gen1 after; res=$(result_json .result); op=$(result_json .operationId); av=$(st_field Availability); gen1=$(st_field Generation); after=$(alias_versions)
  st >> "$LOG" 2>&1
  local ok=1 why=""
  [ "$dex" = 3 ] && [ "$res" = ROLLED_BACK ] || { ok=0; why="$why exit-or-result;"; }
  [ "$before" = "$after" ] || { ok=0; why="$why aliases-differ;"; }
  [ "$av" = AVAILABLE ] || { ok=0; why="$why not-AVAILABLE;"; }
  sampled_final_clean "$RUN_DIR/9.alias-samples.jsonl" || { ok=0; why="$why last-sample-still-split-or-missing;"; }
  local cls_txt
  if prog_class "$op"; then cls_txt="trafficClass=$CLS($CLS_SRC)"; else ok=0; cls_txt="TRAFFIC-CLASS=$CLS($CLS_SRC) expected with_traffic"; why="$why traffic-class;"; fi
  # when and at which stage it reverted: forward moves are the ones that put the new version (the first move's version) on the alias,
  # the rollback move puts the previous version back.
  moves "$op" tracehttp > "$RUN_DIR/9.moves.tsv" 2>>"$LOG"
  local rev; rev=$(awk -F'\t' '
    NR == 1 { v = $3; t1 = $1 }
    $3 == v { stage = $2; tl = $1; nf++ }
    $3 != v && !rb { rb = 1; trb = $1 }
    END {
      if (NR == 0) { print "n/a (no UPDATE_ALIAS rows)"; exit }
      if (!rb) { printf "forward-moves=%d last-stage=%s%% no-rollback-move-in-ledger", nf, stage; exit }
      if (t1 + 0 == 0 || trb + 0 == 0) { printf "reverted-at-stage=%s%% (confirmedAt missing: no timing)", stage; exit }
      printf "reverted-at-stage=%s%% after-first-alias-move=%.1fs after-last-stage-move=%.1fs forward-moves=%d", stage, (trb - t1) / 1000, (trb - tl) / 1000, nf
    }' "$RUN_DIR/9.moves.tsv")
  # why: the cause printed by the CLI on the rolled back error (steps/alias decideCumulative)
  local rb kind; rb=$(grep -m1 'rolled back:' "$LOG" | sed 's/^.*rolled back: //' | cut -c1-300)
  case "$rb" in
    *"errors before its error rate could be judged"*) kind="any-error-before-min-invocations" ;;
    *"exceeded policy"*) kind="rate-above-threshold-and-more-than-double-blue" ;;
    *"errors with low traffic"*) kind="low-traffic-any-error" ;;
    "") kind="unknown (no 'rolled back:' line in the log)" ;;
    *) kind="other" ;;
  esac
  echo "-- reverted: $rev" | tee -a "$LOG"
  echo "-- reason [$kind]: ${rb:-n/a}" | tee -a "$LOG"
  echo "-- alias samples: $(split_summary "$RUN_DIR/9.alias-samples.jsonl")" | tee -a "$LOG"
  echo "-- judgment lines of the deploy log:"; judgment_lines
  record 9 "exit 3, ROLLED_BACK, aliases back and not split, AVAILABLE, trafficClass with_traffic" "$([ $ok = 1 ] && echo PASS || echo FAIL)" \
    "exit=$dex $res state=$av gen=$gen0->$gen1 aliases-same=$([ "$before" = "$after" ] && echo yes || echo NO) $cls_txt $rev reason=$kind $(split_summary "$RUN_DIR/9.alias-samples.jsonl") $why deploy=${s}s rps=$SMOKE_RPS" "$s" "$T0" "$(now)"
}

# ---------------------------------------------------------------- CloudTrail table
ct_counts() {  # ct_counts <t0> <t1> <scenario>: prints "calls throttles", writes ct-<scenario>.tsv
  local raw="$RUN_DIR/ct-$3.raw.json" user filt
  user=$(aws sts get-caller-identity --query Arn --output text 2>/dev/null); user="${user##*/}"
  if [ "$SMOKE_CT_ALL" = 1 ]; then filt='true'; else filt='.Username == $u'; fi
  aws cloudtrail lookup-events --region "$REGION" \
    --lookup-attributes AttributeKey=EventSource,AttributeValue=lambda.amazonaws.com \
    --start-time "$1" --end-time "$(( $2 + 30 ))" --output json > "$raw" 2>>"$RUN_DIR/ct-errors.log" || { echo "n/a n/a"; return; }
  jq -r --arg u "$user" ".Events[] | select($filt) | (.CloudTrailEvent | fromjson) | [.eventName, (.errorCode // \"-\")] | @tsv" "$raw" \
    | sort | uniq -c | awk '{print $2"\t"$3"\t"$1}' > "$RUN_DIR/ct-$3.tsv"
  awk -F'\t' '{c+=$3; if ($2=="TooManyRequestsException") t+=$3} END{print c+0, t+0}' "$RUN_DIR/ct-$3.tsv"
}

# after_build_stats <t0> <t1>: from CloudTrail (own caller): seconds from the first UpdateFunctionCode to the last
# own Lambda event ("after the build"), and to the last UpdateAlias ("traffic moved"). Prints "<after_build> <moved>" or "n/a n/a".
after_build_stats() {
  local raw="$RUN_DIR/ct-after-build.raw.json" user
  user=$(aws sts get-caller-identity --query Arn --output text 2>/dev/null); user="${user##*/}"
  aws cloudtrail lookup-events --region "$REGION" \
    --lookup-attributes AttributeKey=EventSource,AttributeValue=lambda.amazonaws.com \
    --start-time "$1" --end-time "$(( $2 + 30 ))" --output json > "$raw" 2>>"$RUN_DIR/ct-errors.log" || { echo "n/a n/a"; return; }
  jq -r --arg u "$user" '[.Events[] | select(.Username == $u) | (.CloudTrailEvent|fromjson) as $c | {t: ($c.eventTime|fromdateiso8601), n: .EventName}] as $e
    | ([$e[] | select(.n|test("^UpdateFunctionCode"))|.t] | min) as $first
    | ([$e[]|.t]|max) as $last
    | ([$e[] | select(.n|test("^UpdateAlias"))|.t]|max) as $moved
    | if $first == null then "n/a n/a" else "\($last-$first|floor) \(if $moved==null then "n/a" else ($moved-$first|floor) end)" end' "$raw" 2>/dev/null || echo "n/a n/a"
}

report() {
  [ -s "$RESULTS" ] || { echo "no results in $RESULTS"; return; }
  local last=0 t1
  while IFS=$'\t' read -r _ _ _ _ _ t1; do [ "$t1" -gt "$last" ] && last=$t1; done < "$RESULTS"
  local wait=$(( last + SMOKE_CT_DELAY - $(now) ))
  if [ "$wait" -gt 0 ]; then echo "-- waiting ${wait}s for CloudTrail (SMOKE_CT_DELAY=$SMOKE_CT_DELAY; use ./smoke-dev.sh report $RUN_DIR later)"; sleep "$wait"; fi
  printf '\n%-5s | %-44s | %-40s | %6s | %9s | %s\n' scenario expected result time calls throttles
  local sc ex rs secs t0 t1 c line n lg
  while IFS=$'\t' read -r sc ex rs secs t0 t1; do
    line=$(ct_counts "$t0" "$t1" "$sc"); c=${line% *}; n=${line#* }
    lg=$(grep -ciE 'TooManyRequests|Throttl' "$RUN_DIR/$sc.log" 2>/dev/null || true)
    printf '%-5s | %-44.44s | %-40.40s | %5ss | %9s | %s (log hits %s)\n' "$sc" "$ex" "$rs" "$secs" "$c" "$n" "${lg:-0}"
    sleep 1   # CloudTrail LookupEvents: 2 requests per second per account
  done < "$RESULTS"
  echo; echo "per eventName/errorCode: $RUN_DIR/ct-<scenario>.tsv ; CloudTrail can lag 5-15 min: re-run 'report' if counts look low"
}

# ---------------------------------------------------------------- main
case "$CMD" in
  0|1|2|3|4|5|6|7|8|9) "s$CMD" ;;
  all) for n in 0 1 2 5 6 4 3 7; do "s$n"; done; report ;;
  report) report ;;
  *) die "unknown scenario: $CMD (0..9|all|report; 8 and 9 only run when asked)" ;;
esac
[ "$CMD" = all ] || [ "$CMD" = report ] || echo "run dir: $RUN_DIR (./smoke-dev.sh report $RUN_DIR for the table)"
