# Lambda API rate limiting for the recoverable deploy

Status: the limiter and its decorators exist (`internal/recovery/ratelimit`) and are tested; they are
NOT wired into the executor yet (that happens in the pool branch, after the engine lanes land).
The simulation in this document answers the question that has to be answered before the pool is built, and
the answer is not a clean yes (section 6).

## 1. The quota is per account, not per process

Measured in the dev account (us-east-2):

| Class | Calls | Quota | Adjustable |
|---|---|---|---|
| Control plane | every Lambda API call except the two below and invocation (writes AND reads) | 15 req/s across all APIs | no |
| GetFunction | `GetFunction` (with or without Qualifier) | 100 req/s | - |
| GetPolicy | `GetPolicy` | 15 req/s | - |
| Data plane | `Invoke` (healthchecks) | not part of these quotas | - |

A prod release deploys a median of 46 services, 30 at a time as separate CI jobs. Every job is its own
process; none of them can see the others. The quota is shared by all of them (and by anything else that
calls the Lambda API in the account).

## 2. What the recoverable deploy calls

Measured by running the real executor against the fake Lambda (`run.TestRateLimitProfile`, which also
pins the numbers so they cannot drift). One function, code-only change:

| Call | Class | Direct | Canary |
|---|---|---|---|
| `GetAlias` | control | 4 | 5 |
| `ListVersionsByFunction` | control | 4 | 4 |
| `GetFunctionConcurrency`, `GetProvisionedConcurrencyConfig`, `GetFunctionEventInvokeConfig`, `ListTags` | control | 2 + 2 + 2 + 2 | same |
| `UpdateFunctionCode`, `PublishVersion` | control | 1 + 1 | 1 + 1 |
| `UpdateAlias` | control | 1 | 2 |
| `GetFunction` (observation, steps and settle reads) | GetFunction | 13 | 14 |
| **Control plane total** | | **19** | **21** |

Two full observations of the function (`observe.Observe` at the plan and at the close: 6 control plane reads
each) are 12 of the 19. Real functions add calls that a code-only fixture does not have (estimates, not
measured): `UpdateFunctionConfiguration` (assumed 30 percent of the functions), the version prune (3: ListAliases,
ListVersionsByFunction, DeleteFunction), triggers (1 `ListEventSourceMappings` for half of the functions: the
api repo has 197 SQS, 184 httpApi and 50 schedule events over 687 functions) and `GetPolicy` for a quarter. With
those, about 22.8 control plane calls per function (direct) and 24.8 (canary).

Main's legacy deployer (`internal/deployer`, read from the code, not measured) makes about 12.6 per function
(UpdateCode, UpdateConfiguration, ListTags, DeleteFunctionConcurrency, GetAlias x2, GetProvisionedConcurrencyConfig,
PublishVersion, UpdateAlias, plus the same extras): about half. Its function parallelism is `--parallel`,
default `runtime.NumCPU()` (4 on the `blacksmith-4vcpu` runner); the recoverable design uses a pool of C = 10.

How the clients retry today matters for the limiter:

- The client of the steps (UpdateCode, Publish, UpdateAlias, GetFunction polls, triggers) is built with
  `RetryMaxAttempts = 1`; the engine retries a throttle with its `Policy` (6 attempts, 200 ms base, about 5 s in
  total) and then closes the step FAILED.
- The reader client (observations, prune, aliases, lifecycle reads) uses the SDK default retryer: 3 attempts,
  a throttle backoff of rand x 1 s then rand x 2 s, a retry token bucket of 500. After that the plan or close aborts.
- `ResourceConflictException` (function busy) is a retry for the engine, but it is NOT a throttle: it does not
  mean the account is over quota.

## 3. The limiter

Package `internal/recovery/ratelimit`. One `Limiter` per process, shared by every worker; one bucket per class.

```
R0 = clamp(quota / parallelDeploys, floor, cap)

no throttle for IncreaseEvery, and the bucket was in use   ->  rate += step          (up to cap)
first throttle of a congestion event                       ->  rate  = max(floor, rate x 0.5)
Retry-After (TooManyRequestsException.RetryAfterSeconds
  or the HTTP header)                                      ->  the class is paused until it expires (max 30 s)
```

Proposed numbers (the owner tunes them):

| | Control | GetFunction | GetPolicy | Why |
|---|---|---|---|---|
| quota | 15 | 100 | 15 | measured |
| floor | 0.5 | 3 | 0.5 | `quota / 30`: with the 30-job matrix the floors add up to exactly the quota, so a process that has been halved all the way down still cannot, together with 29 others, exceed it. Above 30 parallel deploys the floors alone exceed the quota and only Retry-After and the engine retries remain |
| cap | 10 | 50 | 5 | a lone deploy never takes the whole account: 5 req/s are left for anything else |
| step per 5 s | +0.25 | +1 | +0.25 | from 0.5 to the cap takes 190 s, slow enough that 30 processes ramping up do not overshoot in one step |
| decrease | x 0.5 | x 0.5 | x 0.5 | classic AIMD |
| burst | 1 | 1 | 1 | a process does not bunch its calls |

Details that are decisions, not obvious:

- One decrease per congestion event: a throttle of a call that was sent before the last decrease does not halve
  the rate again (like one decrease per round trip in TCP). Otherwise ten workers that were throttled by the
  same burst would take the rate to the floor at once.
- The increase needs use: the bucket must have served at least half of its rate during the quiet window
  (`MinUtilization`). A process waiting in a canary hold, or with fewer calls than its rate, proves nothing about
  the quota and does not grow.
- The limiter paces and learns; it does not retry. The throttled error goes back to the engine untouched
  and the engine's retry goes through the limiter again, by then slower and, if AWS said so, paused.
- Never sleeps under its lock; all time comes from an injected `Clock` (same method set as `engine.Clock`).
- `ParallelDeploys` comes from configuration: `service.pkl` `rollout.parallelDeploys`, flag `--parallel-deploys`,
  environment variable `DRAFT_DEPLOY_PARALLEL_DEPLOYS` (`ratelimit.ParallelDeploysEnv`), default 1. The CI knows its
  matrix size. `ratelimit.ForParallelDeploys(n)` builds the config. Only the parsing helpers exist; the flag and the
  pkl field are added in the pool branch, because both touch the config surface of the no-flags path.

Decorators (`wrap.go`) sit in front of EVERY call, the same way the fault injector wraps the interfaces:
`WrapLambda` (`awsapi.Lambda`), `WrapAliasLister`, `WrapPermissions`, `WrapTriggers` (event source mappings and
`GetPolicy`), and `Wrap`, which returns one value that satisfies all of them plus `steps/triggers.PermissionAPI`. Invoke is
data plane and is not wrapped. The wiring is: build one `Limiter` per process and put `Wrap(limiter, client)` in
every `run.Clients` field that holds a Lambda client.

Classification (`ClassOf`): `GetFunction` -> GetFunction; `GetPolicy` -> GetPolicy; `Invoke*` -> unlimited; anything
else (including `GetFunctionConfiguration`, `GetAlias`, `ListVersionsByFunction`, `ListTags`, concurrency, tags,
permissions, event source mappings, `DeleteFunction`) -> control plane.

## 4. Simulation

`internal/recovery/ratelimit/sim`. Run the numbers again with
`go test -v -run TestReleaseTable ./internal/recovery/ratelimit/sim`.

- A fake Lambda account with token buckets of 15 / 100 / 15 req/s (burst = 1 s of quota) that answers
  `TooManyRequestsException` with `RetryAfterSeconds = 1` and does not charge rejected calls.
- 30 simulated deploy processes at a time (CI `max-parallel: 30`), each with its own limiter, running on a
  `testing/synctest` bubble: real `time` package, virtual clock, no sleeps. The engine's real `Policy.Delay` computes the
  retry waits.
- 46 services drawn at random from the api repo, counted read-only with `git ls-files`: 71 services, 685 functions
  (a `lambda-config.yml` is a function; the nearest `deploy.yml` owns it). Median 5 functions per service, largest
  `services/admins` 76 and `projects/main-api/cmd/main-api` 67. Five samples (431, 312, 460, 483, 435 functions); the
  tables show the median and, in brackets, the range over the samples.
- The recoverable script does exactly the measured calls of section 2 plus the estimated extras; its non-API time is
  design.md 7.1 (assumptions, not measured: build 8 s per function, alias move 1.2 s, validations, settle, close).
  Direct: observe, UpdateCode, (config), Publish, preflight, barrier, alias move, validations, observe, prune, close.
  Canary adds one hold of 120 s per SERVICE and a second move.
- Main's legacy is modeled from `internal/deployer`: 4 functions at a time, each one serial, SDK default retries
  (3 attempts, throttle backoff, retry token bucket), `sleepWithBackoff` polls that retry throttles forever,
  `updateAliasWithRetry`, and for `gradual`/canary 3 minutes per step and 3 minutes of bake PER FUNCTION.
- Jobs: a job spends `(210 s + 8 s x functions) x lognormal(sigma 0.5)` before its deploy ("calibrated"; the median
  service then takes about 6 minutes end to end, the owner's manual redeploy median), or less ("tight"), or nothing
  ("no build": the worst case, all 30 deploys start at the same instant).

Designs: `a` fixed 10 req/s per process (the old design, no Retry-After); `b` the AIMD limiter with
`parallelDeploys = 30`, engine unchanged; `b2` = b with the engine at 12 attempts and honoring Retry-After; `b3` = b2
plus the reader client's retries moved from the SDK into the gate (section 7); `c` no limiter, engine unchanged;
`d` main's legacy; `d0` legacy with an account with no quota (what "today" would take if it were never throttled).
"False FAILED" = a service that ends FAILED because of throttling alone (nothing was wrong with the change).

## 5. Results

Direct strategy. Release wall-clock includes the build in the first two tables (same builds in every row, so the
rows compare). "svc p50 / p95" is the deploy time of one service WITHOUT the build.
Floor = control plane calls / 15 per second: the least time that many calls take under the quota.

Calibrated build stagger (closest to production):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m34s [11m37s-51m3s] | - | 27s | 1m10s | 0 | 0 | 9898 |
| a fixed 10/s | 27m3s [11m53s-52m18s] | 6m57s | 26s | 1m0s | 712 | 25 | 6253 |
| b AIMD | 28m23s [13m36s-54m39s] | 9m42s | 1m10s | 3m10s | 171 | 9 | 8736 |
| b2 AIMD + engine 12 + Retry-After | 28m23s [13m18s-54m39s] | 9m49s | 1m12s | 3m15s | 165 | 11 | 8833 |
| b3 b2 + reads through the gate | 28m24s [13m18s-54m47s] | 11m0s | 1m24s | 4m48s | 95 | 0 | 9898 |
| c no limiter | 23m50s [11m17s-49m19s] | 3m22s | 23s | 30s | 867 | 24 | 3036 |
| d main legacy | 28m57s [11m47s-53m58s] | 5m59s | 30s | 2m41s | 255 | 9 | 5383 |
| d0 legacy, no quota | 28m49s [11m47s-53m59s] | - | 31s | 2m41s | 0 | 0 | 5484 |

Tight build stagger (heavy overlap of the deploy phases):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m21s [4m43s-11m3s] | - | 27s | 1m10s | 0 | 0 | 9898 |
| a fixed 10/s | 6m21s [4m50s-12m13s] | 2m48s | 22s | 40s | 959 | 34 | 2521 |
| b AIMD | 10m36s [8m4s-14m16s] | 6m53s | 1m8s | 2m44s | 463 | 24 | 6201 |
| b2 | 10m10s [7m25s-14m14s] | 6m19s | 1m7s | 2m58s | 415 | 26 | 5680 |
| b3 | 15m21s [10m58s-16m8s] | 11m0s | 2m38s | 7m4s | 610 | 0 | 9898 |
| c no limiter | 6m5s [4m19s-9m18s] | 2m13s | 20s | 29s | 1068 | 37 | 1997 |
| d main legacy | 10m32s [5m40s-13m57s] | 5m8s | 30s | 2m48s | 1066 | 34 | 4622 |
| d0 legacy, no quota | 10m36s [5m39s-13m48s] | - | 31s | 2m43s | 0 | 0 | 5484 |

No build, all 30 deploys at t=0 (worst case):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 2m7s [1m11s-2m20s] | - | 27s | 1m10s | 0 | 0 | 9898 |
| a fixed 10/s | 28s [25s-29s] | 15s | 7s | 21s | 996 | 46 | 221 |
| b AIMD | 2m26s [2m0s-5m15s] | 1m34s | 53s | 1m22s | 950 | 42 | 1417 |
| b2 | 1m56s [1m48s-2m28s] | 1m27s | 56s | 1m22s | 961 | 44 | 1301 |
| b3 | 13m0s [9m13s-14m21s] | 11m0s | 3m35s | 9m50s | 1366 | 0 | 9898 |
| c no limiter | 28s [28s-36s] | 15s | 8s | 21s | 1005 | 46 | 229 |
| d main legacy | 4m57s [2m18s-4m59s] | 2m53s | 16s | 2m8s | 1357 | 46 | 2594 |
| d0 legacy, no quota | 5m21s [2m51s-5m28s] | - | 31s | 2m41s | 0 | 0 | 5484 |

Reading a row with false FAILED above zero: the services that failed stopped early, so the release "finished" sooner
and made fewer calls; its wall-clock is not comparable with a release that finished every service. Only rows with
0 (the ideal, d0 and b3) are complete releases.

Canary strategy (calibrated stagger): b 31m39s (6 false FAILED), b3 31m39s (0), ideal 27m40s, legacy 3h19m (3 minutes
per step and per function, 4 functions at a time: a 76-function service alone takes over 3 hours). Release time with
the recoverable canary is dominated by builds and by the single service-level hold, and it beats legacy by hours.

One large service alone in the account (`services/admins`, 76 functions, direct): AIMD with `parallelDeploys = 1`
3m37s, AIMD with `parallelDeploys = 30` (starts at 0.5 req/s and has to climb) 4m55s, legacy 5m27s.

## 6. What the numbers say

The owner's rule was: if the release time of the recoverable deploy with the AIMD limiter comes out above today's,
stop and report. It does, in the regimes where the quota is what limits the release:

1. The recoverable deploy makes about 1.8 times the control plane calls of main (22.8 against 12.6 per function; 19
   against 9 for a code-only function). The minimum wall-clock of a median release (435 functions) at 15 req/s is
   about 11 minutes for direct (9898 calls) and 12 for canary (10768), against about 6 minutes for legacy (5484).
   No limiter can go below that floor.
2. When the deploy phases of the 30 jobs overlap a lot (tight: 15m21s for the complete recoverable release, b3, against
   10m32s for legacy; no build: 13m0s against a legacy that only "finishes" in 4m57s because all 46 services fail with
   throttling), the recoverable release is slower than today's.
3. With the calibrated overlap the release wall-clock is a tie (28m23s against 28m57s, inside the spread of the samples)
   because 20+ minutes of it are build. But the deploy of one service is 2 to 3 times slower than legacy's (p50 1m10s against
   30s; p95 3m10s against 2m41s) because the limiter holds each process to its share of the quota.
4. Where the recoverable deploy wins: canary (hours), and one big service deploying alone (3m37s against 5m27s), where
   `parallelDeploys` should say 1.

The same model says that today's legacy also fails services with throttling when the deploys overlap (9 of 46
calibrated, 34 tight). Whether that matches production is not known (no failure rate was given); if production
shows far fewer, the real overlap of the deploy phases is lower than modeled. The relative result between the
designs does not depend on it; the absolute numbers do.

## 7. What has to change before the pool (not done here)

1. Throttles are not absorbed by the limiter alone: b still has 9 false FAILED. The cause is not the engine (b2, with
   12 attempts and Retry-After, has 11): it is the reader client. Its SDK retries (3 attempts, about 3 s of patience)
   happen INSIDE the call, so the limiter neither paces nor learns from them, and the observation, prune or close that
   exhausts them aborts the operation. In b3 the reader client has `RetryMaxAttempts = 1` (like the client of the
   steps) and the retries go through the gate with the engine's policy: 0 false FAILED in every regime. Changing
   `productionClients` (`internal/actions/deploy/recovery.go`) is in the pool branch.
2. Engine retry policy: attempts 6 -> 12 and waiting at least `Retry-After` between attempts changes little with the
   limiter in front (b2 against b); it is cheap insurance for the throttles that the limiter cannot predict (other
   jobs, other accounts' bursts), at about 60 s of total patience instead of 5 s. A step that is retried because of a
   throttle must still read AWS before it is declared FAILED (unchanged).
3. Reduce the calls. The floor is proportional to them, and 12 of the 19 per-function calls are two full observations.
   Candidates, none decided: reuse the plan observation as the baseline for the close when nothing else touched the
   function; do not read provisioned concurrency, async config, concurrency and tags when the manifest does not change
   them; one `ListVersionsByFunction` instead of four.
4. `parallelDeploys` is the lever: R0 is its fair share, so the matrix size has to reach the process (flag or
   environment), and a single service deploy must say 1 (R0 = 10 req/s, the cap).
5. Wire `Wrap(limiter, client)` over every Lambda client of the process and add the telemetry (`limiter.wait_ms`
   per step, decreases, rate) from `Limiter.Stats`. `Retry-After` is read from `TooManyRequestsException` and from the
   HTTP header; the real size of the header in prod has not been observed (the simulation assumes 1 s).

## 8. Limits of this study

- The Lambda account bucket (burst of one second, rejection charges nothing, Retry-After 1 s) is an assumption; the
  measured fact is the 15 req/s.
- Latencies and waits are the design's unmeasured parameters; the call counts are measured (code-only, fake Lambda,
  one page of versions), the extras are estimates.
- Job overlap is a model (build time) tuned to one data point (the 6 minute redeploy median); the 23 minute release
  median (build included) is reproduced only by some samples because it depends on whether the large services are drawn.
- Rollbacks after a false FAILED add calls and are not simulated, so every failing row is optimistic.
- Other users of the account's Lambda API (other CI, humans) are not simulated; they make the real quota smaller.
