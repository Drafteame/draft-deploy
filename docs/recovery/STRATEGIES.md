# Rollout strategies (recoverable mode)

Recoverable mode only. The classic path (no `--state-table` / `--package-bucket`) is unchanged: it refuses the
rollout FLAGS below (pattern F15) but IGNORES the `rollout` block of `service.pkl` with one warning line, so turning the
recoverable mode off keeps working for a service that declares its strategy.

## Strategies

| Strategy | What runs | Default |
|---|---|---|
| `direct` | preflight, alias 100%, final pings (3, `pingSpacingSeconds` apart: 7 s in dev and feature, 3 s elsewhere). Dev and feature have NO watch by default (`watchSeconds` 0): they get almost no traffic, so the only invocations CloudWatch could count are the pings, whose answer is already known; the deploy ends about 14 s after the code is live. A service can still ask for one (`watchSeconds` in `service.pkl`, or `--rollout-watch-seconds`) and a safe deploy turns it on (see "Safe deploy"). The watch is a healthcheck of the new version every `pingIntervalSeconds` (20 s in dev and feature); it runs only when some function has traffic or was not measured (the baseline classifies the blue version over the last 300 s; a safe deploy runs it whatever the class), and `--rollout-watch-seconds 0` turns it off. Refused in prod and every strict stage whatever its origin (`--rollout direct` or `rollout.strategy = "direct"` in service.pkl), before anything is deployed (see "Progressive plan"). | dev, feature |
| `gradual` | the PROGRESSIVE plan: preflight, steps `[5, 20, 50, 75]` then 100%, a 45 s hold per stage, healthcheck and cumulative judgment (see "Progressive plan"). Strict stages bake 120 s at 100% by default. Dev default when explicit: steps `[10, 50]`, step 45 s. | prod and every other stage |

An unknown strategy (flag or pkl) is an ERROR (it used to run `gradual` silently).

### The retired `canary`

`canary` (one step, one shared stage that ended at an early decision) was retired. `--rollout canary` and `rollout.strategy = "canary"` are refused before anything is deployed:

    the canary strategy was retired: use gradual (a one-step gradual replaces it: --rollout gradual --rollout-steps 10); to abandon a deploy that began as canary, run rollback

A one-step `gradual` (`--rollout gradual --rollout-steps 10`, or `strategy = "gradual"` with `steps = [10]`) replaces it; it dwells its hold, judges cumulatively and compares with the old version like every `gradual` plan. What changes for a service that used `canary`: the stage no longer ends at an early decision, the hold is `stepSeconds` (45 s by default, not delay + window), and not having enough data at the end of the hold is not a failure (see "Progressive plan").

Operations that began as canary: the ledger never recorded the strategy of an operation (OP and STEP rows have no such field), so an old row decodes exactly as before and `status`, `rollback`, `revert` and `adopt` do not read it. `resume` takes the strategy from the command and from the `service.pkl` of the release checkout (`GITHUB_SHA` of the operation), never from the ledger: when either still says `canary` the resume is refused with the message above before it touches AWS, and the way out is `rollback` (it restores the aliases the same way for every strategy). Resuming with `--rollout gradual` instead is possible: the stage is derived from AWS (an alias left at 10% resumes at the first plan stage at or above 10%), but it is a different plan from the one the deploy started with, so the safe choice is `rollback`.

The classic path (no recoverable mode) does not use these rules and still accepts `--rollout canary` as before.

## Configuration and precedence

`flag > service.pkl rollout block > default of the stage`. The defaults of the stage are: dev and feature, `direct` with no watch and the final pings 7 s apart; every other stage (prod), `gradual` with steps 5, 20, 50, 75 (then 100) and a 45 s hold per stage.

| `service.pkl` `rollout.` | Flag | Notes |
|---|---|---|
| `strategy` | `--rollout direct\|gradual` | `canary` is retired and refused (see above) |
| `steps` | `--rollout-steps` | a trailing 100 is implicit; gradual needs at least one step below 100 (one step is a valid plan) |
| `stepSeconds` | `--rollout-step-seconds` | dwell of each step (gradual in a strict stage: at least 30 s) |
| `bakeSeconds` | `--rollout-bake-seconds` | gradual only. Default: 0 in dev (the 100% step is the end of the plan); in a strict stage 120 s (`StrictDefaultBake`, or delay + window when that is longer), and only when a function of the plan had traffic (a plan with none is direct). `0` turns it off |
| `watchSeconds` | `--rollout-watch-seconds` | direct only (`direct + watch`; default 0 everywhere: no watch in dev and feature, 60 s with a safe deploy) |
| `evaluationSeconds`, `metricsDelaySeconds` | `--rollout-evaluation-seconds`, `--rollout-metrics-delay-seconds` | |
| `pingIntervalSeconds`, `pingSpacingSeconds` | | hold/watch pings (20 s in dev and feature, 30 s in strict stages); direct final pings (7 s in dev and feature, 3 s in strict stages) |
| `trafficLookbackSeconds` | `--rollout-traffic-lookback-seconds` | gradual only: lookback of the baseline traffic classification (default 300 s, minimum 180 s); a read, not a wait, so the dev limits of the waits do not count it. Recoverable mode only (F15) |
| `pollSeconds` | | gradual: how often a stage hold reads CloudWatch (default 15 s, >= 1 s) |
| `errorThreshold`, `minInvocations` | `--rollout-error-threshold`, `--rollout-min-invocations` | |
| `concurrency` | `--concurrency` | 1..25, default 10 |
| `parallelDeploys` | `--parallel-deploys` | rate limiter, see RATE-LIMIT.md |

A setting that does not apply to the strategy (steps with `direct`, bake with `direct`) is an error. A pkl value meant for another strategy is ignored when `--rollout` overrides the pkl strategy.

### Safe deploy (dev and feature)

`--safe-deploy` (or `DRAFT_DEPLOY_SAFE_DEPLOY=true`; the flag wins, the variable is read when the flag is absent) turns the 60 s watch back on for that one
deploy in dev and feature, so a developer who releases something to try can test it during the watch. Every function is judged by its CloudWatch
errors during the watch, whatever its traffic class: with low traffic any error of the new version fails the judgment, so an error from the developer's own
tests rolls the release back like any other failed validation (aliases restored, exit 3). It only fills in a watch that is not set: an explicit
`--rollout-watch-seconds` or `watchSeconds` in `service.pkl` keeps its value (`--rollout-watch-seconds 0` is no watch at all). It has no effect in prod or any
strict stage, which always roll out progressively. Recoverable mode only (F15). Without it a function that returns errors while its healthcheck passes does not
stop a dev deploy; the errors show up in Datadog afterwards.

## Deploy log

The deploy log writes one `[INFO]` line when each phase ends, with its time, named like the trace spans (`deploy.package`, `deploy.prepare`, `deploy.publish`,
`deploy.traffic_swap`, `deploy.finalize`), and, during upload, publish and traffic swap, one progress line about every 10 functions or zips instead of one per item:

```
[INFO] upload: 70 zips, 720 MB
[INFO] upload: 40/70 zips, 410/720 MB
[INFO] package: 70 zips uploaded in 3.1s
[INFO] prepare: verify done in 2.0s
[INFO] prepare: lease done in 0.4s
[INFO] prepare: observed 30/70 functions
[INFO] prepare: observe done in 28.9s
[INFO] prepare: plan done in 0.2s
[INFO] prepare: traffic baselines 30/70 functions
[INFO] prepare: baselines done in 3.1s
[INFO] prepare: lease, verify, observe, plan in 35.2s
[INFO] Rollout: strategy=direct (configured gradual: every function is low traffic: judged by the healthcheck only, direct)
[INFO] publish: 30/70 functions
[INFO] publish: 70/70 in 68.8s
[INFO] traffic swap: 70 aliases at 100%, live at 144s
[INFO] traffic swap: validated in 14.0s
[INFO] finalize: triggers, deletes, prune, close in 3.2s
```

A service with 20 functions or more reports every 10 functions observed or measured (the traffic baselines are read one function at a time). The verify of ZIPs already in S3 reports like the upload (`verify: 40/70 zips, 410 MB`). `live at` counts from the start of the deploy. A watch announces itself (`traffic swap: watching CloudWatch for 1m0s`) so its wait does not look like a hang. The `Rollout:` line shows the strategy that RUNS, written after the traffic check; the configured one is the line before the package.

### The log never goes silent

A heartbeat (`internal/pkg/heartbeat`) writes one line whenever 15 s pass without any other line, with the current phase, its counters and how long it has been running. When something holds the deploy back, the line says what it waits for and why:

```
[INFO] traffic swap: 22/70 aliases (95.3s in this phase, 4m10.0s since the start), waiting on the Lambda quota: 31 throttles, rate 0.5 req/s (reads 3.3 req/s), 2m41s of calls held
[INFO] waiting for deploy op-1a2b of this service, 2m10s of 15m
```

The Lambda quota cause appears when, since the previous line, the rate limiter held a call back or AWS throttled one (`run.QuotaWaits`, from the limiter of the process). The wait for the lease (`--wait-busy`) writes its own line at every poll (15 s). `TestLogNeverGoesSilentWhileThrottled` pins the rule with a Lambda fake that throttles and stalls the alias moves.

The lines come from `run.Deps.Progress`, the upload and the package line are written by the deploy action, which owns that phase. A gradual rollout writes the phase lines but no
per-alias progress, and a resumed operation and the sequential executor (`--concurrency 1`) write only the `prepare` line (or none); the heartbeat runs in every case.

## Minimums per stage

Refused before anything is deployed. The deploy reports every problem at once, one per line, each naming the setting
(`service.pkl rollout.<field>` or the flag) and how to fix it; only an unknown strategy and `direct` on a strict stage stop the
check early. `draft-deploy plan --check-rollout --service-dir <dir>` runs the same checks for `dev` and `prod` without AWS
credentials and prints `<file>:<stage>: <message>` per problem (exit 1 on any), so a pre-commit hook catches prod mistakes too:

- prod (and any stage that is not `dev` or `feature`), strict: `direct` is refused, from the flag AND from the pkl `strategy` (the check runs on the resolved strategy); evaluation window >= 60 s, metrics delay >= 60 s; a `gradual` plan needs at least one step below 100 and a hold of at least 30 s (and one poll interval); bake zero or >= delay + window. The direct watch has no such rule: any value >= 0 is accepted (0 disables it) in every stage; where `direct` exists (dev and feature) the relaxed limits below still apply, so a watch above 60 s is rejected there by the "no wait above 60 s" rule.
- There is no `hold >= delay + window` rule (it only applied to the retired `canary`). A `gradual` stage is judged from polled, cumulative reads, not from a window of its own, so its hold only has to cover a poll (and the 30 s floor in strict stages); the delay and the window belong to the bake. This is what lets the 45 s hold exist.
- dev and feature, relaxed: window >= 1 s, no single wait above 60 s and at most 240 s of checks in total (steps x hold + bake + watch; the 5-stage plan of prod, 4 x 45 s, fits). The default `direct` (no watch) fits them; a safe deploy adds a 60 s watch, which fits too. Dev defaults: gradual steps `[10, 50]`, step 45 s, delay 20 s, window 20 s.

## Progressive plan (`gradual`, the prod default)

Prod rolls out 5, 20, 50, 75 and 100 percent. Every stage holds 45 s (polled every 15 s) then a 120 s bake at 100% (default; `bakeSeconds` sets it, `0` disables it, >= delay + window; it only exists when a function of the plan had traffic). Every stage runs the healthcheck (a ping of the NEW version by number every `pingIntervalSeconds`, and the VALIDATE_STAGE row) and reads the new version's metrics. The stage holds its whole time (no early end).

Judgment, cumulative across the stages (CloudWatch holds the counters: every poll reads the new version, one batched `GetMetricData` for the service, FROM THE MOVE OF THE FIRST STAGE):

- A function with traffic whose complete 1-minute buckets (strict: those that started at least 64 s ago) hold `minInvocations` (default 50) cumulatively: the cumulative error rate (partial buckets included, so a burst in the last minute is seen) rolls back ONLY if it exceeds `errorThreshold` (default 0.75%) AND is more than double the old version's rate over the same range (so new 1% with old 0% rolls back; new 1% with old 2%, or new 1% with old 0.8%, passes). The old (blue) version is read in the same batched `GetMetricData` of the poll (`ExecutedVersion` = the blue version, 2 more queries per function: 4 per function, at most 125 functions per call), summed from the same first-stage move as the new one: errors and invocations of both are cumulative sums across the stages, and the old rate is `sum(errors) / sum(invocations)` of that range. If the old version has no data in it, the threshold alone judges. (The pre-deploy traffic classification read is unchanged: it only needs the invocations of the lookback before the deploy.)
- A function that has not reached `minInvocations` yet is judged as low traffic at that stage: the healthcheck and any error of the new version (an error count only grows, so a stage sees its own errors in partial buckets) means rollback.
- A function below the feasible rate (low traffic) is judged the same way: healthcheck and any error.
- Having no data is NOT a failure, not even in prod (a stage without data for a function with traffic is judged as low traffic); an error datapoint is. The deploy reverts when CloudWatch could not be read in ANY poll of a strict stage (real traffic is not approved blind); a failed poll that is followed by a good one in the same stage is tolerated.
- Strict data grace (DEV-1019): after the last stage (with `bakeSeconds` 0; with the default bake the bake IS this wait: one hold, not two, with the same cap and the same `final_check`), a strict stage whose pre-deploy baseline is `traffic_class=with_traffic` keeps polling the new version for up to `StrictDataGrace` (180 s), stopping as soon as every metric-judged function shows a datapoint. If one still has none, the deploy rolls back (`rolled_back.no_data`). A `low` baseline never waits: the healthcheck decides. The check always leaves a trace, whether it waited or not: the event `final_check` on the rollout, one per metric-judged function, with `validation.decision` = `data_present` (the function showed data in an earlier stage, so the grace did not wait for it), `waited_<n>s` (its first datapoint arrived n seconds into the grace) or `no_data` (the grace ran out), and `validation.grace_waited_ms`; the report carries the same as a `final-check` line. Dev and feature stages are not strict and keep the fail-open rule above.
- `minInvocations` 50 is the minimum of cumulative invocations: with 5% of the traffic of a function that passed the classification (11.1 rps) the first stage alone gathers about 25 invocations in 45 s, 125 by the end of the second and about 750 over the plan, so the minimum is reached in the second stage (a function right at the threshold, with fewer, is judged as low traffic until it does); a smaller number would judge a rate on too few samples (one error in 20 is 5%).
- The FIRST stage waits for the first datapoint. Evidence (real dev run): the 5% stage (45 s hold, polled every 15 s) saw no datapoint at all for the new version; CloudWatch showed the first datapoint of the new version series only about 65 s after the first alias move (a new `ExecutedVersion` series becomes visible later than an existing one, although the data already existed for the minute bucket), so a broken version was not detected at 5% and was reverted at 20%. Rule: when the hold of the first stage elapses, the stage does not advance until the first datapoint (`Datapoints > 0` on the new version's `Invocations`) has been seen for EVERY function judged by metrics (classified with traffic), with a maximum of `strategy.FirstDatapointMaxWait` = 90 s counted from the first alias move of that stage (not 90 s extra). After the maximum, "no data is not a failure" applies and the plan continues, the function being judged as low traffic for that stage (healthcheck and any error is rollback). A hold longer than 90 s dominates (a configured hold is never shortened). Only the first stage changes: later stages keep their normal hold, and functions judged by the healthcheck only (low traffic) never wait. It applies in every stage type (dev, feature and strict) because the delay is the metric's own latency. The 90 s is a fixed constant, NOT configurable. The poll that first sees data is judged before the stage can end, so an error in the first datapoint rolls back at the first stage (any error before the minimum) and no second move happens. With the numbers of that run (first datapoint at 65 s, polls at 15 s): the 5% stage polls at 15, 30, 45 and 60 s without data, the poll at 75 s sees it and is judged, and the stage ends there (75 s instead of 45 s); the other stages dwell 45 s. The extra polls are CloudWatch reads: the Lambda call budget does not change.

The classification does not follow the plan: the first stage (5%) and the 45 s hold are below the 64 s ingestion latency, so a rate derived from them would be infinite. It uses the fixed DEV-930 reference below.

Resume of a hold in this plan: the stage is derived from AWS (the highest percentage an alias is at), the stage hold continues from its CONFIRMED move time (a hold inside the first stage applies the first-datapoint wait above, counted from that same confirmed time; if the first stage is already over nothing changes), and the cumulative reads start at the earliest CONFIRMED move of the first stage in the ledger (a fresh run starts them before the first move), so the counters are the ones the dead process was reading. Stages already passed are not repeated.

Call budget of the 5-stage plan (code-only change, per function; measured by `TestProgressiveCallProfile`, which also pins it against `sim.MeasuredProfile(sim.Progressive)`): 4 more `UpdateAlias` (control plane) and 4 more `GetFunction` than `direct`; `GetAlias` is cached. Lambda quota classes: the control plane shares 15 req/s across every call EXCEPT `GetFunction` (own 100 req/s quota, not adjustable), `GetPolicy` (own 15 req/s) and `Invoke` (data plane); only control plane calls count against the 14 steady-state cap. Control plane per function: direct 10, progressive 14 (plus one `ListTags` per deploy). The budget (`maxControlCallsPerFunction`) is 14, raised from 12.6 because the progressive plan needs it (5 `UpdateAlias`); `TestProgressiveCallProfile` pins the plan at exactly the budget and `TestRateLimitProfile` keeps direct and the progressive plan within it. `GetFunction` per function: direct 13, progressive 17 (against 100 req/s); `GetPolicy` 0. CloudWatch reads and healthchecks are not Lambda control plane calls.

## Classification of the blue version and the stage hold reads

Evidence (real dev smoke): the CloudWatch metrics of the NEW version (dimension `ExecutedVersion`) arrive later than a fixed 30 s window, so
`no invocation datapoints for green` rolled back a healthy deploy. A stage hold therefore does not read one fixed window: every
`pollSeconds` (default 15) it reads ONE batched `GetMetricData` for the whole service, from the move of the first stage to now (no metrics delay),
and judges as described in "Progressive plan". The dev and feature limits (each wait <= 60 s, <= 240 s in total, so that the 5-stage plan can run in dev) apply.

- The blue rate required to enter a gradual rollout, in strict stages only (prod and every stage that is not dev or feature; `Rollout.Strict`). It is computed with FIXED reference inputs (`strategy.ReferenceStagePct` 10, `strategy.ReferenceCap` 120 s) whatever the plan that runs: 3331 invocations in a 300 s lookback and 1999 in 180 s (`rps_95` 11.10), also for the progressive plan (5%, 45 s holds, which would give an infinite requirement). `minInvocations` is compared with the invocations of the NEW version, which at the stage percentage gets only that share of the traffic, so a function enters a gradual rollout only if its blue version can reach it in time. In the traffic lookback the blue version must have gathered at least

      required = max(minInvocations, ceil(rps_95 * lookbackSeconds))

  invocations; otherwise the function is classified low traffic (healthcheck only, the behavior of any low-traffic function; if every function is low the plan degrades to direct in dev and feature; a strict stage never degrades, see "Low traffic"). `rps_95` is the mean total rate (blue invocations per second, before the split) at which the new version reaches `minInvocations` within the cap of the reference stage (above, not the plan that runs) with 95% probability under Poisson arrivals: the smallest `lambda` such that

      P( Poisson(lambda * stagePct/100 * (cap - 64 s)) >= ceil(minInvocations) ) >= 0.95

  - `cap` is the hold of the first stage of the reference (the fixed 120 s above, not the plan that runs) and 64 s is the p95 ingestion latency of a complete 1-minute bucket of the new version (a bucket holding >= 50 invocations: p50 62 s, p95 64 s). Only complete buckets count, so the first-datapoint latency (p50 14 s, p95 18 s) would be optimistic. Whole-bucket granularity: with the 15 s polling, 1 whole bucket is visible by a 120 s cap and 2 by a 180 s hold, 60 s and 120 s of traffic, the same order as cap - 64 s (56 s and 116 s), which is what is used. For `minInvocations` 50 the Poisson mean needed is 62.17 (not 50); `rps_95 = 62.17 / (stagePct/100 * (cap - 64 s))`.
  - It is computed exactly in pure Go (`strategy.ReachableRPS95`, `strategy.RequiredBlueInvocations` in `internal/recovery/strategy/feasibility.go`): bisection on the Poisson tail. Unreachable cases (no share, or `cap <= 64 s`) give an infinite requirement: always low traffic. `minInvocations` 0 gives requirement 0. Without a lookback (classic path) the requirement is `minInvocations`.
  - Prod defaults (`minInvocations` 50, strict, fail closed unchanged):

    | prod plan | first stage | cap | rps_95 | invocations in 300 s | invocations in 180 s |
    |---|---|---|---|---|---|
    | reference stage (all strict plans) | 10% | 120 s | 11.10 | 3331 | 1999 |
    | gradual [10,50] | 10% (the binding one) | 180 s | 5.36 | 1608 | 965 |
    | gradual stage 50% alone | 50% | 180 s | 1.07 | 322 | 193 |

    The deterministic mean-rate bound (`rps * pct * (cap - 64 s) >= 50`) is 8.93, 4.31 and 0.86 rps; the 95% Poisson margin raises it to 11.10, 5.36 and 1.07. A blue version at 5 rps (1500 in 300 s) is low traffic under the reference stage (10%, 120 s cap), and a prod deploy of that function is judged by the healthcheck pings only instead of failing closed on every deploy. Pinned by `TestRequiredBlueInvocationsTable`, `TestClassificationRequiresARateThatCanBeFeasible`, `TestBaselineTrafficTotalOverTheLookback` and `TestClassificationRuleByStage`.
  - dev and feature (relaxed) are unchanged and do not use this rule: the requirement is `minInvocations` (no `rps_95` term) because their caps are at most 60 s, below the 64 s ingestion latency, so the rule would give an infinite requirement and a dev gradual could never classify with traffic. There a function with at least `minInvocations` blue invocations in the lookback enters the rollout with a hold of at most 60 s, and when the new version does not reach the minimum it is judged as low traffic (healthcheck and any error). Pinned by `TestClassificationRuleAppliesToStrictStagesOnly` and `TestBaselineClassificationRuleByStage`. The classic non-recoverable deploy keeps its own rule (`minInvocations` over the evaluation window).
  - Other options not taken: (a) scale the minimum of the new version by the stage percentage, which weakens the sample; (c) in prod, degrade to the healthcheck instead of failing closed when the minimum is not reached; (d) raise the prod cap (about 5 minutes at 10% lets 2 rps through) at the cost of a longer exposure.
- The bake shows in the trace as `deploy.stage` with `stage.kind=bake` at 100%; a rollback there says `errors started at 100%` (catalog `rolled_back.errors`). Polling covers the stages. The bake after 100% and the `direct` watch keep the fixed evaluation window.

Measurement (feeds the CloudWatch ingestion latency study, p50/p95): one line per function with traffic and stage, in `Report.Measurements`
(result file key `measurements`) and in the deploy log:

    stage-metrics function=<aws function name> firstDatapointAfterSec=<n|none> minInvocationsAfterSec=<n|none> invocations=<n> errors=<n> stage=<pct>

`firstDatapointAfterSec` and `minInvocationsAfterSec` are the seconds from the end of the alias moves to the poll that FIRST saw a datapoint and the
minimum of invocations (so they have the resolution of `pollSeconds`); `none` when it never happened; `invocations`/`errors` are the last read.

## Resume of a stage hold

When `resume` finds a gradual stage whose hold was cut, it re-derives the stage from AWS and goes on with the same cumulative judgment, as described at the end of "Progressive plan": the stage hold continues from the CONFIRMED time of the move (`Step.ConfirmedAt`, the UPDATE_ALIAS step of that stage), the cumulative reads start at the earliest CONFIRMED move of the first stage, and nothing waits a new hold from zero. A ledger written before `ConfirmedAt` existed has no confirmation time: the hold restarts at the resume time. A resume whose strategy still resolves to the retired `canary` is refused (see "The retired `canary`").

## Healthcheck

`direct` needs none in dev and feature. `gradual` needs one at any stage. In prod (and any other strict stage) EVERY function needs one, `direct` included. A function without one is an input error raised before `prepare` and before any AWS call. `allowUnsafeDeploy: true` on the function is the exception in all cases.

## Low traffic

In gradual the baseline is classified over its OWN lookback (`trafficLookbackSeconds`, default 300 s, minimum 180 s), independent of `evaluationSeconds`, `metricsDelaySeconds` and `stepSeconds`: the Invocations Sum (period 60) of the blue version over the last lookback, ending 60 s before now (ingestion), summed over the lookback. Evidence: reading a ~30 s window through 1-minute buckets made the staged-vs-direct decision flaky (the same traffic degraded to direct in 5 of 8 smoke runs). `Baseline.Traffic/Invocations` are persisted as before and `WindowS` is now the lookback. Direct and the classic deploy keep the evaluation window.

A function is LOW when its baseline has no datapoints or fewer invocations than the required count of the first stage (`max(minInvocations, ceil(rps_95 * lookback))`, see "The blue rate required to enter a gradual rollout" above)
(`strategy.ClassifyTraffic`, the rule `alias.Controller.Baseline` persists in `FunctionRow.TrafficClass`).
A function with no recorded class (new alias) counts as low. `strategy.Build(rollout, traffic)` returns the `Plan`:

- gradual and EVERY function low (or none), in dev and feature: the plan is `direct`, no window (`Degraded`, with a reason).
- gradual and EVERY function low (or none), in a strict stage (prod, `Rollout.Strict`): the plan NEVER degrades to direct. It runs the full stages (5, 20, 50 and 75%, `stepSeconds` each, then 100%); every function is judged by the healthcheck and ANY error of the new version (`JudgeHealthcheck`). Each stage reads CloudWatch like any other (the same batched `GetMetricData` every `pollSeconds`, `Stage.Window` and `MetricsWindow` true) and any error rolls the release back; only the comparison of the error rate with the old version does not apply. The bake does not run (`Bake` 0): it only runs when some function has traffic. If CloudWatch cannot be read by the end of a strict stage, the stage fails closed, as in any strict plan.
- at least one function with traffic: stages hold once for the service with a window; low functions are judged by the healthcheck only.
- direct with watch: the window exists only if some function has traffic; a safe deploy reads it for every function.

The executor consumes `strategy.Resolver` (`Default{}`) with `Input{Config, Traffic}`.

## What the parallel executor does with the plan

The executor (`run.executeParallel`, `Input.Concurrency > 1`) builds the `strategy.Plan` after the baselines are persisted
(`Input.Resolved` is the effective `strategy.Rollout`; without it the per-function `Input.Strategy` applies) and runs:

| Plan | Release |
|---|---|
| `direct` | every alias to 100% in the pool, then `FinalPings` rounds spaced `PingSpacing` that ping the NEW version by qualifier, then, if `Watch` is set, one shared hold (pings every `PingInterval`) and, when the plan has a metrics window, one evaluation. |
| `gradual` | barrier B2: every function with an alias moves to the stage percentage together (functions with provisioned concurrency or a new alias flip at 100%); ONE hold for the whole service that dwells its hold and judges cumulatively (see "Progressive plan"), pinging the new versions by qualifier every `PingInterval` (a non-mutating wait that gives way to the stop; the renewer keeps running and `GuardCall` runs before each ping); every `PollInterval` ONE batched `GetMetricData` (4 queries per function, the blue ones included, up to 125 functions per call; more are split) for every function of the stage; one VALIDATE_STAGE row per function per stage (functions judged by `healthcheck` only need their pings); then the next percentage, 100%, and the bake (one more shared window when `Bake > 0`). |
| degraded (`Plan.Degraded`, dev and feature only) | runs as `direct` (no stage, no window); the warning `rollout gradual degraded to direct: <reason>` is in the result. A strict stage never reaches this row. |

Any function failing its ping or its judgment, or a window that cannot be read, takes the atomic path: stop, restore every moved alias,
close by the six rules of CONTRACTS.md. B2 is not a ledger step: a cut in the hold leaves no open step and every alias at the stage
percentage. `resume` of a gradual operation re-derives the stage from AWS (aliases at the stage percentage; the highest stage any alias is at, `100` meaning every stage was passed), moves the stragglers to it in the pool (a move already done is not repeated), runs the SAME `stageHold` again (dwell, cumulative polling, pings by qualifier) and continues to 100% and the tail as the uncut run. A plan degraded to direct (dev and feature), and direct, resume as before (sequential).
A `Metrics` client that is not a `BatchMetrics` (no `GetMetricData`) is read function by function.
The baseline classification still reads one function at a time at the start (not batched yet).
