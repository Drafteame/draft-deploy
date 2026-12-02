# Real-dev smoke (`smoke-dev.sh`)

Purpose: exercise the recoverable deploy of the current integration branch against the real `platform-test` service in DEV
(account 776658659836, `us-east-2`, profile `draftea-dev`): direct deploy and its timing, a broken version, `kill -9` then
`resume` and `rollback`, the `--function` rejection, a canary with synthetic traffic, and a count of Lambda control-plane calls
and throttles. It complements `runbook-pilot-laptop.md` (same env, helpers, request-id and run-id conventions) but is scripted.

The script refuses to run if `aws sts get-caller-identity` is not 776658659836. It only runs the `draft-deploy` CLI, read-only
`aws` commands (sts, lambda get-alias, dynamodb query, cloudtrail lookup-events), `curl`, and `kill` of its OWN deploy process.
It locally edits (never commits) `services/platform-test/cmd/http/tracehttp/handler/bootstrap.go` in the api checkout and
restores it on exit, also on failure or Ctrl-C (`trap`). It deletes nothing outside `$PILOT_DIR/smoke/`.

## Prerequisites

- An env file like `~/pilot-platform-test/env.sh` (`SMOKE_ENV`, that is the default): `PILOT_DIR`, `API_REPO`, `AWS_PROFILE=draftea-dev`,
  `AWS_REGION=REGION=us-east-2`, `DRAFT_DEPLOY_STATE_TABLE`, `DRAFT_DEPLOY_PACKAGE_BUCKET`, `DRAFT_DEPLOY_RESULT_FILE`, `PK`,
  `GITHUB_REPOSITORY`, `GITHUB_ACTOR`, `GITHUB_TOKEN` (from `gh auth token`, so run `gh auth login` first) and
  `$PILOT_DIR/run-ids.txt` (real completed run ids; the script uses `next_run` before each command that takes the lease, one id each).
  A shell with `aws`, `go`, `pkl`, `git`, `jq`, `curl`, `perl` (the repo's `devenv shell`).
- The api checkout (`API_REPO`) clean, on the branch that has `services/platform-test/service.pkl` (`rollout { strategy = "direct" }`)
  and the #10714 health check commit. Do not commit in it while the script runs (`GITHUB_SHA` must stay the same for `resume`).
- `DD_REPO` is the checkout that contains the script (override with `SMOKE_DD_REPO`). Scenario 0 builds `$PILOT_DIR/draft-deploy`
  from it; nothing is built inside a repo.
- Nobody else deploys `platform-test` meanwhile (see the CI freeze warning in the pilot runbook).

## Running

```bash
cd docs/recovery
./smoke-dev.sh 0          # preflight (also builds the binary; run it first)
./smoke-dev.sh 1          # any scenario alone: 1 2 3 4 5 6 7
SMOKE_RPS=20 ./smoke-dev.sh 8   # progressive scenarios (8, 9): only when asked, never part of `all`
./smoke-dev.sh all        # order 0 1 2 5 6 4 3 7, then the table
./smoke-dev.sh report <RUN_DIR>   # rebuild the table from a previous run (CloudTrail has caught up by then)
```

Each scenario prints one line `[PASS|FAIL|SKIP] <n> expected: ... | result: ... | Ns` and keeps `$PILOT_DIR/smoke/<timestamp>/<n>.log`
(plus `<n>.result.json`, `results.tsv`, `ct-<n>.tsv`). Scenarios need only the preflight binary; `all` takes about 25-30 minutes
(two lease waits of 5 minutes, a 3-minute traffic warm-up, and `SMOKE_CT_DELAY`).

Variables: `SMOKE_ENV`, `SMOKE_RPS` (default 4), `SMOKE_WARMUP` (180 s), `SMOKE_CT_DELAY` (600 s), `SMOKE_CT_ALL` (1 = no caller filter),
`SMOKE_KILL_TIMEOUT` (300 s), `SMOKE_LEASE_TIMEOUT` (540 s), `SMOKE_DEPLOY_MAX` (60 s), `SMOKE_WARMUP_PROG` (330 s, scenarios 8 and 9),
`SMOKE_SAMPLE_MAX` (180 alias samples, one per 5 s, scenarios 8 and 9), `SMOKE_RUN_DIR`, `SMOKE_DD_REPO`.

## Scenarios, expected results, what each proves

| # | What it does | Expected | Proves |
|---|---|---|---|
| 0 | account check, `st` AVAILABLE, `go build` of the CLI, api clean with #10714, the 4 `live` aliases exist | all true | the environment is the right one |
| 1 | `--rollout direct --rollout-watch-seconds 0` with a body edit of `tracehttp`; `prepare` timed as the build, then `deploy` timed; `status`; GET `/trace` shows `http-smoke-s1` | exit 0, SUCCEEDED, deploy < 60 s (the real number is printed) | the normal path and its speed with 4 functions |
| 2 | the edit makes the health ping fail (`CheckHealthRequest` returns an error) | exit 1, FAILED, AVAILABLE, same generation, aliases unchanged | a bad version never takes traffic and the service stays free |
| 3 | (3b) a kill round (see 4), wait for the lease, `rollback` | exit 0 or 6 (informative healthcheck), aliases back to the previous versions, AVAILABLE | rollback of an open operation |
| 4 | canary deploy in the background; poll `status` and the ledger until the first `UPDATE_ALIAS` is CONFIRMED; `kill -9` the process; `status`; wait for `expired at` (5 min lease); `resume` with the same `GITHUB_SHA` and flags | state BUSY or BLOCKED after the kill, resume exit 0, AVAILABLE | a hard kill is recoverable |
| 5 | `deploy --function tracehttp` | exit 1 and `--function cannot be combined with HTTP API routes`, aliases untouched (see below) | main's parity check |
| 6 | traffic loop (~`SMOKE_RPS` req/s on GET `/trace`) for `SMOKE_WARMUP` s, then `--rollout canary --rollout-steps 10 --rollout-step-seconds 60 --rollout-metrics-delay-seconds 30 --rollout-evaluation-seconds 30` | exit 0, SUCCEEDED, no `degraded to direct` warning, one hold that ends at the early decision (cap 60 s); `canary-metrics` lines in the log | the canary really evaluates metrics |
| 7 | prints `parallel10: not implemented, needs owner approval` | SKIP | design stub, below |
| 8 | progressive rollout with traffic (run with `SMOKE_RPS=20`): `--rollout gradual --rollout-steps 5,20,50,75 --rollout-step-seconds 45` after `SMOKE_WARMUP_PROG` s of traffic; unique body edit | exit 0, SUCCEEDED, live alias on the new version with no split, new body, `trafficClass` `with_traffic`; per-stage durations printed | the progressive plan promotes a healthy version and reports how long each stage held |
| 9 | same flags and warm-up; the edit makes about 10% of the real requests return a Go error from the Lambda handler (the health ping still passes) | exit 3, ROLLED_BACK, aliases equal to before and not split, AVAILABLE, `trafficClass` `with_traffic`; stage, delay and reason of the revert printed | runtime errors counted by CloudWatch revert a progressive rollout |

Notes:

- Scenario 3 does its own kill round, so it runs alone; in `all` it follows 4 (it is "the rollback of an operation left by a kill -9", not of the
  exact operation of 4, which 4 already resumed). `kill -9` leaves the service BUSY (operation RUNNING) until the lease expires, not BLOCKED
  (BLOCKED comes from Ctrl-C, see S7 of the pilot runbook); the script accepts both and prints what it saw. `resume` has no `--request-id`
  flag: it finds the operation by itself; it needs the same `GITHUB_SHA` and rollout flags.
- Scenarios 3 and 4 use the canary with the traffic loop so the hold (up to the 60 s cap with the alias at 10%) is a wide kill window. `direct` finishes in
  seconds. The kill is sent when the ledger shows the first `UPDATE_ALIAS CONFIRMED` (only `tracehttp` changes, so it is the only one).
- Scenario 5: `platform-test` has HTTP API routes, and the code (`checkFunctionScope` in `internal/actions/deploy/deploy.go`) rejects
  `--function` for any service with routes, before anything is written. The scenario checks the rejection, not a one-function deploy.
  A one-function deploy needs a service without HTTP API routes (not part of this smoke).
- Scenario 6 minimum traffic: in dev the blue version enters the canary when it gathered at least `minInvocations` (50 by default) invocations in the traffic lookback; the stricter `rps_95` rule of `strategy.RequiredBlueInvocations` applies only to strict stages (see STRATEGIES.md). The scenario keeps the default minimum, so the hold decides at the first poll in which the new version has `minInvocations` invocations at the stage share. Keep the traffic loop (`SMOKE_RPS`, `SMOKE_WARMUP`) high enough for that and the 60 s lookback end delay covered; otherwise the result says `degraded to direct` or the hold ends inconclusive at the cap with a warning. The traffic loop is stopped by the exit trap.
- Build vs deploy time: the CLI does not print them separately. "build" is a `prepare` run (compile + upload); "deploy" is the `deploy` that follows,
  which prepares again with a warm Go build cache (so its number slightly overstates pure deploy time).
- Scenario 1 uses `--rollout direct` explicitly even though `service.pkl` already says it, and `--rollout-watch-seconds 0`: the dev default of `direct` is now a 60 s watch (healthcheck every 20 s) after 100%, which would be counted in the "deploy < 60 s" speed measure. Scenarios 2 and 5 never reach the watch (the new version fails before 100%, the `--function` rejection comes before any write); 3, 4 and 6 use the `canary` flags, which keep their meaning because `canary` stays opt-in with `--rollout canary`.

## Scenarios 8 and 9 (progressive rollout)

Both run only when asked (`SMOKE_RPS=20 ./smoke-dev.sh 8`, `... 9`), against `platform-test` in dev, with the same lease, run id and restore rules as the
other scenarios. The deploy flags are the array `PROGRESSIVE` in the script: `--rollout gradual --rollout-steps 5,20,50,75 --rollout-step-seconds 45`.

Traffic. The traffic loop must run at about 20 requests per second (`SMOKE_RPS=20`, the script warns when it is lower) and must have been running for at
least `SMOKE_WARMUP_PROG` seconds (default 330, independent of `SMOKE_WARMUP`) before the deploy starts, so the current version is classified as high
traffic over the 300 s lookback. The scenario reads the class from the `trafficClass` attribute of the ledger `FUNCTION` row of `tracehttp` (read from
DynamoDB after the deploy; the operation id comes from the result file) and, when the ledger has none, from the deploy log. It fails when neither shows it
or when the value is not `with_traffic`.

Scenario 8 (progressive ok). Checks exit 0, SUCCEEDED, the `live` alias of `tracehttp` on a new version with no routing split, the new body on GET `/trace`
and state AVAILABLE. Stage durations come from the ledger: each `UPDATE_ALIAS` step that ended CONFIRMED carries `confirmedAt` (Unix ms, store clock). For each
stage the script prints the time from its alias move to the next move (5 to 20, 20 to 50, 50 to 75, 75 to 100) and `early` when that is under 45 s (the
hold ended at an early decision) or `full-hold` otherwise. When the ledger rows have no `confirmedAt` the line says so (`n/a`) and points to the log and to
the alias samples. The `canary-metrics` and judgment lines of the deploy log are printed and saved in `8.judgment.txt`.

Scenario 9 (progressive broken). The edit (`edit_prog_broken`) adds `"math/rand"` and, right after the health branch, `if rand.Intn(10) == 0` returns a Go
error from the Lambda handler with a marker unique to the run. The health ping returns before that line, so the preflight passes; the returned error is an
invocation error for Lambda (counted in `Errors`), unlike an echo HTTP 500, which is a well formed response. The file is backed up and restored like the other
edits (also on exit and Ctrl-C); the edited copy is kept in `9.bootstrap.go.edited`. Expected: exit 3, ROLLED_BACK, aliases equal to before, last alias sample
without split, AVAILABLE. The report line gives:

- the stage at which it reverted and the time from the first alias move to the rollback move, both from the ledger (the last forward `UPDATE_ALIAS` and the
  first one that puts the previous version back);
- the reason, taken from the `rolled back:` line of the deploy log: `any-error-before-min-invocations` (green had errors before its rate could be judged),
  `rate-above-threshold-and-more-than-double-blue`, or `low-traffic-any-error`;
- the alias seen while the deploy ran: a sampler calls `get-alias` for `live` every 5 s and appends `{"v":version,"w":weights,"t":epoch}` to
  `<n>.alias-samples.jsonl` (`w` is null when there is no split). The report shows the number of samples, how many were split, the highest green weight and
  the last split seen, for example `357:{"358":0.2}@<epoch>`.

The samples are read-only AWS calls and stop at the end of the scenario (at most `SMOKE_SAMPLE_MAX` samples).

## Reading the final table

`scenario | expected | result | time | control-plane calls | throttles`. Time is wall clock of the scenario steps (scenario 1: build + deploy; 3 and 4
include the 5-minute lease wait; the per-step times are in the result text and in the log). Calls and throttles come from CloudTrail
`lookup-events` (EventSource `lambda.amazonaws.com`, window = start..end of the scenario, only events of the caller session name; `SMOKE_CT_ALL=1` removes
that filter), grouped by `eventName` and `errorCode` in `ct-<n>.tsv`; throttle = `TooManyRequestsException`. The throttle column also shows
`log hits`: lines in the CLI log matching TooManyRequests/Throttl. The CLI does NOT print limiter statistics (`ratelimit.Limiter.Stats` is only used by the
simulator), so there is no other source for the call count.

Known limits: CloudTrail `LookupEvents` allows 2 requests per second (the script sleeps 1 s between scenarios) and some events appear only 5-15 minutes
late, so `all` waits `SMOKE_CT_DELAY` (600 s) after the last step; if counts look low run `./smoke-dev.sh report <RUN_DIR>` later. Lookup only sees
management events, and the window includes any other Lambda API call made by the same session (other tools, the console). Throttles retried by the SDK
inside the CLI still appear as events with an error code. The traffic loop is approximate. A failed run can leave the service BUSY/BLOCKED:
use `status`, `resume`, `rollback` as in the runbook.

## Scenario 7 (`parallel10`): design stub, not implemented

Goal: measure throttles of the Lambda API when 10 deploys run in parallel (`--parallel-deploys 10`). It needs 10 disposable copies of a minimal service
(one small Go Lambda each, `service.pkl` with the prefix `smoke-`, for example `smoke-01` .. `smoke-10`, stage `dev`), created and deleted by the script
only with the owner's explicit yes, because creating them needs the first deploy (onboarding) of each and deleting them needs AWS delete calls, which this
script does not make today. The 10 deploys would start together, each with its own request id and run id, and the table would show calls and throttles
of the whole window. For now the script prints `parallel10: not implemented, needs owner approval`.
