# Rollout strategies (recoverable mode)

Recoverable mode only. The classic path (no `--state-table` / `--package-bucket`) is unchanged: it refuses the
rollout FLAGS below (pattern F15) but IGNORES the `rollout` block of `service.pkl` with one warning line, so turning the
recoverable mode off keeps working for a service that declares its strategy.

## Strategies

| Strategy | What runs | Default |
|---|---|---|
| `direct` | preflight, alias 100%, final pings (3, 3 s apart), no metrics window. Optional `watch`. | dev, feature |
| `canary` | preflight, ONE step (`[10]`), ONE metrics window for the whole service, 100%. Hold = metrics delay + window = 120 s, bake 0. | prod and every other stage |
| `gradual` | preflight, steps (`[10, 50]`), a window per step, 100%, bake. Prod defaults: step 180 s, bake 180 s, window 120 s, delay 60 s. | explicit only |

An unknown strategy (flag or pkl) is an ERROR (it used to run `gradual` silently).

## Configuration and precedence

`flag > service.pkl rollout block > default of the stage`.

| `service.pkl` `rollout.` | Flag | Notes |
|---|---|---|
| `strategy` | `--rollout direct\|canary\|gradual` | |
| `steps` | `--rollout-steps` | canary: exactly one; a trailing 100 is implicit |
| `stepSeconds` | `--rollout-step-seconds` | hold of each step (canary: the shared hold) |
| `bakeSeconds` | `--rollout-bake-seconds` | gradual only |
| `watchSeconds` | `--rollout-watch-seconds` | direct only (`direct + watch`) |
| `evaluationSeconds`, `metricsDelaySeconds` | `--rollout-evaluation-seconds`, `--rollout-metrics-delay-seconds` | |
| `pingIntervalSeconds`, `pingSpacingSeconds` | | hold/watch pings (30 s); direct final pings (3 s) |
| `trafficLookbackSeconds` | `--rollout-traffic-lookback-seconds` | canary/gradual only: lookback of the baseline traffic classification (default 300 s, minimum 180 s); a read, not a wait, so the dev limits of the waits do not count it. Recoverable mode only (F15) |
| `pollSeconds` | | canary/gradual: how often a stage hold reads CloudWatch (default 15 s, >= 1 s) |
| `errorThreshold`, `minInvocations` | `--rollout-error-threshold`, `--rollout-min-invocations` | |
| `concurrency` | `--concurrency` | 1..25, default 10 |
| `parallelDeploys` | `--parallel-deploys` | rate limiter, see RATE-LIMIT.md |

A setting that does not apply to the strategy (steps with `direct`, bake with `canary`) is an error. A pkl value meant for another strategy is ignored when `--rollout` overrides the pkl strategy.

## Minimums per stage

- prod (and any stage that is not `dev` or `feature`), strict: evaluation window >= 60 s, metrics delay >= 60 s, hold >= delay + window, bake and watch zero or >= delay + window.
- dev and feature, relaxed: window >= 1 s, same hold rule, but no single wait above 60 s and at most 120 s of checks in total (steps x hold + bake + watch). `canary` IS allowed there (hold <= 60 s) so its path can be tested. Dev defaults: canary delay 30 s + window 30 s (hold 60 s); gradual step 45 s.

## Early decision of a stage hold (canary and gradual stages)

Evidence (real dev smoke): the CloudWatch metrics of the NEW version (dimension `ExecutedVersion`) arrive later than a fixed 30 s window, so
`no invocation datapoints for green` rolled back a healthy deploy. The judge therefore does not wait a fixed time. After the alias move, every
`pollSeconds` (default 15) the hold reads ONE batched `GetMetricData` for the whole service, from the move to now (no metrics delay), and
decides each function with traffic as soon as its new version has accumulated `minInvocations` invocations (default 50):

- error rate within `errorThreshold`: that function passes; above it: the service fails at once (atomic path, restore ALL, six close rules).
- The hold ends as soon as EVERY function with traffic is decided (or one is bad), not at the cap.
- The CAP is the hold of the step (`stepSeconds`; canary default = metrics delay + window: 60 s dev, 120 s prod; to be reviewed with the measured
  latency). Dev and feature keep their limits (each wait <= 60 s, <= 120 s in total); nothing was loosened.
- When the cap expires and a function with traffic has fewer than `minInvocations` (or no datapoint):
  - prod and every stage that is not dev/feature (strict): FAIL CLOSED, the deploy reverts (`ROLLED_BACK`).
  - dev and feature: INCONCLUSIVE. The function is judged by the healthcheck pings only (they run against the new version by qualifier during
    the whole hold), the result carries the warning `<function>: inconclusive: no metrics datapoints after the <cap> hold; judged by the healthcheck only`
    (or `N of M minimum invocations` when there was some data) and the deploy continues.
- Functions that never had traffic (low class) are never waited for: pings only, as before.
- Caution: `minInvocations` now applies to the NEW version, which at 10% gets a tenth of the traffic. A function with, say, 100 invocations per
  minute in the baseline reaches 50 on the new version only after several minutes, so a strict stage with a 120 s cap would fail closed. Review
  `minInvocations` and the cap together with the measured data.
- KNOWN LIMITATION: `minInvocations` is compared with the invocations of the NEW version, which at the stage percentage gets only that share of the traffic, while the classification that sends a function down the canary path only asks the BLUE version for `minInvocations` over the whole lookback. Verified numbers (prod defaults: `minInvocations` 50, strict, fail closed):
  - Classification today: Invocations Sum, period 60, over the last `trafficLookback` (default 300 s, minimum 180 s) ending 60 s before now; "with traffic" when there is at least one datapoint and the total is `>= minInvocations`. The lowest blue rate that passes is 50 / 300 s = 0.17 rps (10 per minute); 0.28 rps with the 180 s minimum lookback.
  - Feasibility: `rps * stagePercent * (cap - ingestionP95) >= minInvocations`. The latency to subtract is the bucket-complete one (a 1-minute bucket holding >= 50 invocations: p50 62 s, p95 64 s), because only complete buckets are counted. The first-datapoint latency (p50 14 s, p95 18 s) is optimistic: a first datapoint is not yet the count. With the 15 s polling, whole buckets visible by the cap are 1 for a 120 s cap (the second is visible at about 124 s) and 2 for a 180 s hold, i.e. 60 s and 120 s of traffic: the same order as cap - 64 s (56 s and 116 s).
  - Minimum total rps (blue rate, before the split) that can reach 50 invocations of the new version, with the 18 s first-datapoint latency (optimistic) and the 64 s bucket latency (right one):

    | prod plan | stage | cap | min rps (18 s) | min rps (64 s) | per minute (64 s) |
    |---|---|---|---|---|---|
    | canary [10] | 10% | 120 s | 4.90 | 8.93 | 536 |
    | gradual [10,50] | 10% | 180 s | 3.09 | 4.31 | 259 |
    | gradual [10,50] | 50% | 180 s | 0.62 | 0.86 | 52 |

    The owner estimate of about 6 rps for the canary sits between the two columns; with the bucket latency it is 8.9 rps, and that is the mean: with Poisson arrivals reaching 50 with 95% probability needs a mean of about 62, i.e. about 11 rps. The earlier figure of 250 invocations per minute (4.2 rps) ignored ingestion. For gradual, the 10% stage is the binding one.
  - The gap: any blue rate between 0.17 rps and 8.93 rps (canary [10]) is classified "with traffic", enters the canary and fails closed in prod on every deploy (dev ends inconclusive). Pinned by `TestKnownLimitationMinInvocationsNeverReachedAtTenPercent`, `TestKnownLimitationClassificationAcceptsRatesThatCannotBeFeasible` and `TestMinFeasibleRPSTable`.
  - PROPOSAL, awaiting an owner decision (NOT implemented; the classification and the judgment are unchanged): classify a function "with traffic" only when its blue rate can satisfy the condition at the FIRST stage, i.e. `blueInvocations(lookback) >= ceil(MinFeasibleRPS(firstStagePercent, cap, ingestionP95 = 64 s, minInvocations) * lookback)`. With the defaults that is about 2679 invocations in the 300 s lookback for canary [10] (cap 120 s) and about 1293 for gradual [10,50] (hold 180 s); functions below it would be judged by the healthcheck only, as low traffic. `MinFeasibleRPS` exists only as an unexported helper used by tests (`internal/recovery/strategy/feasibility.go`).
  - Other options: (a) scale the minimum of the new version by the stage percentage (e.g. `minInvocations * pct`, so 5 at 10%), which keeps the classification but weakens the sample; (b) raise the classification threshold to the proposal above without changing `minInvocations`; (c) in prod, degrade to the healthcheck instead of failing closed when the minimum is not reached (weaker guarantee, no spurious rollbacks); (d) raise the prod cap (about 5 minutes at 10% lets 2 rps through) at the cost of a longer exposure.
- Polling covers the stages. The bake after 100% and the `direct` watch keep the fixed evaluation window.

Measurement (feeds the CloudWatch ingestion latency study, p50/p95): one line per function with traffic and stage, in `Report.Measurements`
(result file key `measurements`) and in the deploy log:

    canary-metrics function=<aws function name> firstDatapointAfterSec=<n|none> minInvocationsAfterSec=<n|none> invocations=<n> errors=<n> stage=<pct>

`firstDatapointAfterSec` and `minInvocationsAfterSec` are the seconds from the end of the alias moves to the poll that FIRST saw a datapoint and the
minimum of invocations (so they have the resolution of `pollSeconds`); `none` when it never happened; `invocations`/`errors` are the last read.

## Resume of a stage hold (prod and dev)

When `resume` finds a canary/gradual stage whose hold was cut, it judges the stage immediately from the data accumulated since the moment the
step was CONFIRMED (`Step.ConfirmedAt`, the UPDATE_ALIAS step of that stage), not from the resume time and not by waiting a new hold.

- Enough data (every function with traffic has `minInvocations` on the new version, or one is above `errorThreshold`): decided as in the
  early decision above.
- Not enough data:
  - prod and every stage that is not dev/feature (strict): FAIL CLOSED, the deploy reverts (`ROLLED_BACK`).
  - dev and feature: INCONCLUSIVE; the result carries the warning and the deploy continues, judged by the healthcheck pings only.
- A ledger written before `ConfirmedAt` existed has no confirmation time: the window restarts at the resume time.

## Healthcheck

`direct` needs none in dev and feature. `canary` and `gradual` need one at any stage. In prod (and any other strict stage) EVERY function needs one, `direct` included. A function without one is an input error raised before `prepare` and before any AWS call. `allowUnsafeDeploy: true` on the function is the exception in all cases.

## Low traffic

In canary and gradual the baseline is classified over its OWN lookback (`trafficLookbackSeconds`, default 300 s, minimum 180 s), independent of `evaluationSeconds`, `metricsDelaySeconds` and `stepSeconds`: the Invocations Sum (period 60) of the blue version over the last lookback, ending 60 s before now (ingestion), summed over the lookback. Evidence: reading a ~30 s window through 1-minute buckets made the canary-vs-direct decision flaky (the same traffic degraded to direct in 5 of 8 smoke runs). `Baseline.Traffic/Invocations` are persisted as before and `WindowS` is now the lookback. Direct and the classic deploy keep the evaluation window.

A function is LOW when its baseline has no datapoints or fewer invocations than `minInvocations`
(`strategy.ClassifyTraffic`, the rule `alias.Controller.Baseline` persists in `FunctionRow.TrafficClass`).
A function with no recorded class (new alias) counts as low. `strategy.Build(rollout, traffic)` returns the `Plan`:

- canary/gradual and EVERY function low (or none): the plan is `direct`, no window (`Degraded`, with a reason).
- at least one function with traffic: stages hold once for the service with a window; low functions are judged by the healthcheck only.
- direct with watch: the window exists only if some function has traffic.

The executor consumes `strategy.Resolver` (`Default{}`) with `Input{Config, Traffic}`.

## What the parallel executor does with the plan

The executor (`run.executeParallel`, `Input.Concurrency > 1`) builds the `strategy.Plan` after the baselines are persisted
(`Input.Resolved` is the effective `strategy.Rollout`; without it the per-function `Input.Strategy` applies) and runs:

| Plan | Release |
|---|---|
| `direct` | every alias to 100% in the pool, then `FinalPings` rounds spaced `PingSpacing` that ping the NEW version by qualifier, then, if `Watch` is set, one shared hold (pings every `PingInterval`) and, when the plan has a metrics window, one evaluation. |
| `canary` / `gradual` | barrier B2: every function with an alias moves to the stage percentage together (functions with provisioned concurrency or a new alias flip at 100%); ONE hold for the whole service that DOES NOT wait a fixed time (see "Early decision" below), pinging the new versions by qualifier every `PingInterval` (a non-mutating wait that gives way to the stop; the renewer keeps running and `GuardCall` runs before each ping); every `PollInterval` ONE batched `GetMetricData` (2 queries per function, up to 250 functions per call, more are split) for the functions judged by `metrics` that are not decided yet; one VALIDATE_STAGE row per function per stage (functions judged by `healthcheck` only need their pings); then the next percentage, 100%, and the bake (one more shared window when `Bake > 0`). |
| degraded (`Plan.Degraded`) | runs as `direct` (no stage, no window); the warning `rollout canary degraded to direct: <reason>` is in the result. |

Any function failing its ping or its judgment, or a window that cannot be read, takes the atomic path: stop, restore every moved alias,
close by the six rules of CONTRACTS.md. B2 is not a ledger step: a cut in the hold leaves no open step and every alias at the stage
percentage. `resume` of a canary/gradual operation re-derives the stage from AWS (aliases at the stage percentage; the highest stage any alias is at, `100` meaning every stage was passed), moves the stragglers to it in the pool (a move already done is not repeated), runs the SAME `stageHold` again (cap, polling, early decision, pings by qualifier) and continues to 100% and the tail as the uncut run. A plan degraded to direct, and direct, resume as before (sequential).
A `Metrics` client that is not a `BatchMetrics` (no `GetMetricData`) is read function by function.
The baseline classification still reads one function at a time at the start (not batched yet).
