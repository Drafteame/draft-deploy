# Lambda API rate limiting for the recoverable deploy

Status: the limiter, its decorators and the read retries are wired into the recoverable production clients
(`productionClients`, recoverable mode only; the no-flags path is untouched). The deploy was put on a call diet
(section 2): about half of the control plane calls per function it made before. The simulation (sections 4 to 6) is
re-run with the new call profile and with other callers on the account quota.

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

Measured by running the real executor against the fake Lambda (`run.TestRateLimitProfile`, which also pins the
numbers and the budget so they cannot drift). One function, code-only change. BEFORE is the tree of `61e5a91` (the limiter
branch, before the diet); AFTER is this branch. Calls per function, by quota bucket:

| Call | Bucket | Before direct | After direct | Before canary | After canary |
|---|---|---|---|---|---|
| `GetAlias` | control | 4 | 3 | 5 | 4 |
| `ListVersionsByFunction` | control | 4 | 2 | 4 | 2 |
| `GetProvisionedConcurrencyConfig` | control | 2 | 1 | 2 | 1 |
| `GetFunctionEventInvokeConfig` | control | 2 | 1 | 2 | 1 |
| `GetFunctionConcurrency` | control | 2 | 0 | 2 | 0 |
| `ListTags` | control | 2 | 0 | 2 | 0 |
| `UpdateFunctionCode`, `PublishVersion` | control | 1 + 1 | 1 + 1 | 1 + 1 | 1 + 1 |
| `UpdateAlias` | control | 1 | 1 | 2 | 2 |
| **Control plane total** | 15 req/s | **19** | **10** | **21** | **12** |
| `GetFunction` ($LATEST, published version, settle polls, existence checks) | GetFunction, 100 req/s | 13 | 13 | 14 | 14 |
| `GetPolicy` | GetPolicy, 15 req/s | 0 | 0 | 0 | 0 |

The owner's budget is at most 12.6 control plane calls per function (the measured figure of main's legacy deployer, about
12.6 with its extras). Both strategies are inside it (`maxControlCallsPerFunction` in the profile test).

What was done, in the order of its weight:

1. **GetFunction carries what it can.** The observation takes the tags and the reserved concurrency from the `GetFunction` of
   `$LATEST` it already made (no `ListTags`, no `GetFunctionConcurrency`: 4 of the 12 calls of the two observations), and the
   verifies of the runtime steps (reserved concurrency, tags set and removed) do the same. The published-version configuration was
   already a `GetFunction`. Only what `GetFunction` does not return stays on the control plane: `GetAlias`, the provisioned
   concurrency config, the async (event invoke) config, and the policy (`GetPolicy` bucket).
2. **A per-deploy read cache (`internal/recovery/readcache`)** shared by the observation, the publish step and the prune. It
   caches `ListVersionsByFunction` (dropped by `PublishVersion`, `DeleteFunction`, `CreateFunction`, `UpdateFunctionCode` with
   publish), the async config and its absence (dropped by Put/Delete of it) and only the ABSENCE of provisioned concurrency
   (a config that exists changes by itself, so it is read every time; dropped by Put/Delete). A write drops the entry of its
   function before and after it is sent, whatever its outcome, and a read that started before a write is not stored. It does NOT cache
   `GetFunction`, `GetAlias` or `GetPolicy`. One list per function between publishes: 2 for a function that publishes (the one
   before the publish, shared by the plan and the publish step; the one after, shared by the prune and the close).
3. **The alias Baseline does not read the alias again**: it takes the alias the plan observed seconds before (`alias.Params.Observed`). The
   move reads it again right before it writes (the RevisionId guard), as before.
4. **The final observation (the baseline of the next generation) is NOT the plan's**: it asks AWS again (`GetFunction` for $LATEST with tags
   and reserved concurrency, `GetFunction` for the published version, `GetAlias`), and takes from the cache only what nothing could have
   changed: the version list (after the prune), "no async config" and "no provisioned concurrency" (a step that sets one drops the answer;
   one that exists is read). Test: `TestCallDietFinalObservationIsFreshNotThePlans`.
5. **Not stopped reading what the manifest does not declare**: the async config, the provisioned concurrency, the reserved concurrency and the
   tags are still read (once; main removes them when they exist), the data is reused where it is safe.
6. **`GetPolicy` is not cached on purpose**: its RevisionId is the one that guards `AddPermission` / `RemovePermission` and it moves with
   many other operations (T0: the alias RevisionId), so the steps read it right before each call. It is its own bucket (15 req/s) and 0.25
   per function by estimate.

Real functions add calls that a code-only fixture does not have (estimates, not measured): `UpdateFunctionConfiguration` (assumed 30
percent of the functions), the version prune (3: ListAliases, one ListVersionsByFunction that the close then repeats because the delete dropped
the cached list, DeleteFunction), triggers (1 `ListEventSourceMappings` for half of the functions: the api repo has 197 SQS, 184 httpApi and 50
schedule events over 687 functions) and `GetPolicy` for a quarter. With those, about 13.8 control plane calls per function (direct, 5983 over a
435-function release) and 15.8 (canary), against 22.8 / 24.8 before the diet and **12.6 for main's legacy deployer** (read from the code,
not measured: UpdateCode, UpdateConfiguration, ListTags, DeleteFunctionConcurrency, GetAlias x2, GetProvisionedConcurrencyConfig, PublishVersion,
UpdateAlias, plus the same extras; 5484 over the same release). So the measured code-only figure is under the budget, and with the estimated
extras the recoverable deploy is still about 1.2 calls (9 percent) above legacy for direct. What would close it, none done (they are outside the
decisions taken): patch the cached version list on a delete instead of dropping it (-1 on the functions that prune), take the second `GetAlias` of a
canary from the `UpdateAlias` answer (-1 for canary), skip the `ListAliases` of the prune when nothing is deleted.

Its function parallelism is `--parallel`, default `runtime.NumCPU()` (4 on the `blacksmith-4vcpu` runner) for main; the recoverable design uses a
pool of C = 10.

How the clients retry (this is what changed in the wiring):

- The Lambda client of the steps (UpdateCode, Publish, UpdateAlias, GetFunction polls, triggers) is built with `RetryMaxAttempts = 1`; the
  engine retries a throttle with its `Policy` and then closes the step FAILED.
- The READ client (observations, prune, aliases, lifecycle reads) used the SDK default retryer (3 attempts, a throttle backoff of rand x 1 s then rand x 2 s):
  its retries happened INSIDE the call, where the limiter neither paces nor sees them. It now makes one SDK attempt and `ratelimit.WrapReads` retries a
  throttle THROUGH the gate: 12 attempts, equal jitter (200 ms to 20 s), at least the Retry-After AWS gave, every attempt acquiring a slot and
  reporting its answer (variant `b3` of the simulation).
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
  matrix size. `ratelimit.ForParallelDeploys(n)` builds the config. Precedence: flag, then environment, then pkl, then 1 (a deploy of one
  service). The flag and the pkl setting exist ONLY for the recoverable mode: outside it they are refused before anything is touched (pattern
  F15, `--parallel-deploys needs --state-table and --package-bucket (the recoverable mode)`; same for `rollout.parallelDeploys`); the environment
  variable is ignored there (a CI shares it between steps). Resume reads the same environment variable; `rollback` builds its own clients and is not limited.

Decorators (`wrap.go`) sit in front of EVERY call, the same way the fault injector wraps the interfaces:
`WrapLambda` (`awsapi.Lambda`), `WrapAliasLister`, `WrapPermissions`, `WrapTriggers` (event source mappings and
`GetPolicy`), and `Wrap`, which returns one value that satisfies all of them plus `steps/triggers.PermissionAPI`. Invoke is
data plane and is not wrapped. The wiring (`productionClients`): one `Limiter` per process, `Wrap(limiter, client)` in `Lambda`, `Triggers` and `Permissions`,
`WrapReads(limiter, client, ReadPolicy{})` (the same plus the retries through the gate) in `Reader`, `Aliases` and `Lifecycle`; the healthcheck
`Invoker` keeps the raw client (data plane).

Classification (`ClassOf`): `GetFunction` -> GetFunction; `GetPolicy` -> GetPolicy; `Invoke*` -> unlimited; anything
else (including `GetFunctionConfiguration`, `GetAlias`, `ListVersionsByFunction`, `ListTags`, concurrency, tags,
permissions, event source mappings, `DeleteFunction`) -> control plane.

## 4. Simulation

`internal/recovery/ratelimit/sim`. Run the numbers again with
`go test -v -run TestReleaseTable ./internal/recovery/ratelimit/sim` (the account alone) and
`go test -v -run TestReleaseTableBackground ./internal/recovery/ratelimit/sim` (with other callers on the quota).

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
  Canary adds one hold of 120 s per SERVICE and a second move. The script follows the call diet: the plan's observation reads 4
  control plane calls, the final one 1 (GetAlias; the rest is cached), the Baseline reads nothing.
- Background traffic (`Scenario.Background`): OTHER callers of the account (other CI, humans, other tools) use 20 percent (3 req/s) or
  40 percent (6 req/s) of the 15 req/s control plane for the whole release, at random (Poisson arrivals), through the same bucket;
  their calls are never retried and are left out of every counter of the tables, and the quota floor is computed on what is left of the
  quota. They share the quota, not the limiter: nothing tells the deploys about them but the throttles.
- Main's legacy is modeled from `internal/deployer`: 4 functions at a time, each one serial, SDK default retries
  (3 attempts, throttle backoff, retry token bucket), `sleepWithBackoff` polls that retry throttles forever,
  `updateAliasWithRetry`, and for `gradual`/canary 3 minutes per step and 3 minutes of bake PER FUNCTION.
- Jobs: a job spends `(210 s + 8 s x functions) x lognormal(sigma 0.5)` before its deploy ("calibrated"; the median
  service then takes about 6 minutes end to end, the owner's manual redeploy median), or less ("tight"), or nothing
  ("no build": the worst case, all 30 deploys start at the same instant).

Designs: `a` fixed 10 req/s per process (the old design, no Retry-After); `b` the AIMD limiter with
`parallelDeploys = 30`, engine unchanged; `b2` = b with the engine at 12 attempts and honoring Retry-After; `b3` = b2
plus the reader client's retries moved from the SDK into the gate (section 2; this is the wired design); `c` no limiter, engine unchanged;
`d` main's legacy; `d0` legacy with an account with no quota (what "today" would take if it were never throttled).
"False FAILED" = a service that ends FAILED because of throttling alone (nothing was wrong with the change).

## 5. Results

All numbers are the model's (section 8). Direct strategy unless it says canary. Release wall-clock includes the build in the first
two tables (same builds in every row, so the rows compare). "svc p50 / p95" is the deploy time of one service WITHOUT the build.
Floor = control plane calls / quota available to the release: the least time that many calls take under the quota.
Five samples of 46 services (431, 312, 460, 483, 435 functions); the tables show the median and, in brackets, the range.

### 5.1 The account alone (no background traffic)

Calibrated build stagger (closest to production):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m27s [11m35s-50m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 26m2s [11m41s-51m32s] | 5m5s | 26s | 48s | 367 | 13 | 4580 |
| b AIMD | 27m13s [12m47s-53m23s] | 6m39s | 1m2s | 2m57s | 30 | 1 | 5981 |
| b2 AIMD + engine 12 + Retry-After | 27m13s [12m47s-53m23s] | 6m35s | 58s | 2m36s | 23 | 0 | 5922 |
| b3 b2 + reads through the gate | 27m13s [12m49s-53m23s] | 6m39s | 58s | 2m52s | 15 | 0 | 5983 |
| c no limiter | 25m13s [11m36s-51m10s] | 3m36s | 23s | 37s | 838 | 14 | 3240 |
| d main legacy | 28m49s [11m47s-53m58s] | 6m0s | 30s | 2m41s | 290 | 9 | 5403 |
| d0 legacy, no quota | 28m57s [11m49s-53m59s] | - | 31s | 2m43s | 0 | 0 | 5484 |

Tight build stagger (heavy overlap of the deploy phases):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m14s [4m40s-10m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 6m58s [4m30s-11m22s] | 3m14s | 23s | 41s | 804 | 29 | 2910 |
| b AIMD | 9m1s [6m41s-13m12s] | 5m35s | 1m0s | 2m38s | 256 | 11 | 5024 |
| b2 AIMD + engine 12 + Retry-After | 8m59s [6m54s-13m27s] | 5m23s | 1m3s | 2m34s | 232 | 11 | 4851 |
| b3 b2 + reads through the gate | 9m52s [7m45s-13m39s] | 6m39s | 1m20s | 3m56s | 147 | 0 | 5983 |
| c no limiter | 6m47s [4m33s-10m41s] | 2m54s | 22s | 32s | 1027 | 30 | 2613 |
| d main legacy | 10m33s [5m38s-13m54s] | 5m10s | 26s | 2m48s | 1083 | 30 | 4654 |
| d0 legacy, no quota | 10m36s [5m39s-13m46s] | - | 31s | 2m43s | 0 | 0 | 5484 |

No build, all 30 deploys at t=0 (worst case):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 2m0s [1m7s-2m13s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 32s [31s-34s] | 16s | 8s | 22s | 972 | 45 | 233 |
| b AIMD | 2m8s [2m0s-4m20s] | 1m27s | 53s | 1m20s | 782 | 36 | 1309 |
| b2 AIMD + engine 12 + Retry-After | 2m22s [2m11s-3m43s] | 1m34s | 51s | 1m25s | 750 | 36 | 1410 |
| b3 b2 + reads through the gate | 8m17s [6m42s-8m45s] | 6m39s | 2m16s | 6m2s | 726 | 0 | 5983 |
| c no limiter | 28s [27s-32s] | 14s | 8s | 21s | 967 | 45 | 217 |
| d main legacy | 4m39s [2m28s-5m9s] | 2m57s | 17s | 2m8s | 1268 | 46 | 2662 |
| d0 legacy, no quota | 5m19s [2m51s-5m26s] | - | 31s | 2m40s | 0 | 0 | 5484 |

Canary strategy, calibrated build stagger:

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 27m32s [15m37s-55m2s] | - | 2m26s | 3m9s | 0 | 0 | 6853 |
| a fixed 10/s | 28m18s [15m44s-55m16s] | 6m2s | 2m27s | 2m55s | 391 | 13 | 5428 |
| b AIMD | 29m29s [16m55s-57m42s] | 7m29s | 3m7s | 4m52s | 41 | 1 | 6734 |
| b2 AIMD + engine 12 + Retry-After | 29m30s [16m58s-57m42s] | 7m31s | 3m7s | 4m48s | 38 | 0 | 6763 |
| b3 b2 + reads through the gate | 29m30s [16m58s-57m42s] | 7m37s | 3m6s | 4m58s | 17 | 0 | 6853 |
| c no limiter | 27m25s [15m5s-54m12s] | 4m7s | 2m23s | 2m36s | 917 | 17 | 3698 |
| d main legacy | 3h19m4s [1h41m1s-3h41m17s] | 7m4s | 18m26s | 1h32m16s | 8 | 0 | 6354 |
| d0 legacy, no quota | 3h19m10s [1h40m57s-3h41m17s] | - | 18m26s | 1h32m16s | 0 | 0 | 6354 |

Reading a row with false FAILED above zero: the services that failed stopped early, so the release "finished" sooner
and made fewer calls; its wall-clock is not comparable with a release that finished every service. Only rows with 0 (the ideal, d0, b3
and, when it shows 0, b2) are complete releases.

One large service alone in the account (`services/admins`, 76 functions, direct): see `TestLargeServiceAlone`; with `parallelDeploys = 1`
the limiter starts at the cap, with 30 it starts at 0.5 req/s and has to climb.

### 5.2 With other callers on the account quota

Same releases with other callers using 20 percent (3 req/s) and 40 percent (6 req/s) of the control plane (every row sees the same background):

**DIRECT, calibrated build stagger, background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m27s [11m35s-50m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 26m2s [11m41s-51m23s] | 6m10s | 24s | 47s | 499 | 15 | 4441 |
| b AIMD | 27m13s [12m46s-53m22s] | 8m1s | 1m1s | 2m45s | 80 | 2 | 5770 |
| b2 AIMD + engine 12 + Retry-After | 27m13s [12m46s-53m21s] | 7m56s | 57s | 2m45s | 107 | 3 | 5717 |
| b3 b2 + reads through the gate | 27m11s [12m50s-53m23s] | 8m19s | 1m3s | 3m20s | 38 | 0 | 5983 |
| c no limiter | 23m48s [11m16s-50m35s] | 4m13s | 22s | 36s | 880 | 19 | 3037 |
| d main legacy | 28m49s [11m49s-54m4s] | 7m17s | 31s | 2m41s | 441 | 13 | 5242 |
| d0 legacy, no quota | 28m54s [11m49s-53m58s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, tight build stagger, background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m14s [4m40s-10m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 7m1s [4m41s-11m21s] | 3m39s | 22s | 33s | 822 | 32 | 2624 |
| b AIMD | 10m4s [6m0s-13m30s] | 6m39s | 1m2s | 2m43s | 403 | 14 | 4793 |
| b2 AIMD + engine 12 + Retry-After | 8m28s [5m59s-13m27s] | 6m7s | 1m1s | 2m44s | 367 | 14 | 4402 |
| b3 b2 + reads through the gate | 11m28s [9m7s-14m5s] | 8m19s | 1m45s | 4m51s | 366 | 0 | 5983 |
| c no limiter | 6m9s [4m17s-10m25s] | 2m20s | 20s | 29s | 977 | 31 | 1678 |
| d main legacy | 10m39s [5m40s-13m54s] | 6m6s | 27s | 2m38s | 1229 | 35 | 4395 |
| d0 legacy, no quota | 10m36s [5m38s-13m50s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, no build (all 30 at t=0), background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 2m0s [1m7s-2m13s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 28s [27s-33s] | 18s | 7s | 21s | 972 | 46 | 212 |
| b AIMD | 2m13s [1m47s-3m22s] | 1m39s | 54s | 1m22s | 858 | 38 | 1186 |
| b2 AIMD + engine 12 + Retry-After | 2m48s [1m34s-4m40s] | 1m43s | 53s | 1m24s | 900 | 39 | 1231 |
| b3 b2 + reads through the gate | 9m42s [7m29s-10m39s] | 8m19s | 2m42s | 8m6s | 1132 | 0 | 5983 |
| c no limiter | 28s [27s-29s] | 18s | 8s | 21s | 1001 | 46 | 212 |
| d main legacy | 4m53s [2m34s-5m3s] | 3m29s | 17s | 2m27s | 1389 | 46 | 2505 |
| d0 legacy, no quota | 5m19s [2m51s-5m20s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**CANARY, calibrated build stagger, background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 27m32s [15m37s-55m2s] | - | 2m26s | 3m9s | 0 | 0 | 6853 |
| a fixed 10/s | 28m17s [15m13s-55m7s] | 6m44s | 2m26s | 2m51s | 545 | 15 | 4850 |
| b AIMD | 31m7s [16m55s-57m41s] | 9m0s | 3m7s | 4m43s | 80 | 3 | 6482 |
| b2 AIMD + engine 12 + Retry-After | 30m24s [16m59s-57m42s] | 9m7s | 3m4s | 4m39s | 82 | 1 | 6567 |
| b3 b2 + reads through the gate | 30m45s [16m57s-57m41s] | 9m31s | 3m11s | 4m58s | 38 | 0 | 6853 |
| c no limiter | 26m9s [14m30s-52m5s] | 4m12s | 2m23s | 2m34s | 879 | 18 | 3023 |
| d main legacy | 3h18m59s [1h40m57s-3h41m16s] | 8m50s | 18m26s | 1h32m15s | 21 | 0 | 6354 |
| d0 legacy, no quota | 3h19m3s [1h41m1s-3h41m17s] | - | 18m26s | 1h32m15s | 0 | 0 | 6354 |

**DIRECT, calibrated build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m27s [11m35s-50m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 25m23s [11m40s-51m33s] | 6m18s | 24s | 45s | 585 | 18 | 3402 |
| b AIMD | 27m11s [12m49s-53m23s] | 9m53s | 1m1s | 2m45s | 125 | 4 | 5338 |
| b2 AIMD + engine 12 + Retry-After | 27m38s [12m46s-53m15s] | 10m3s | 1m2s | 2m45s | 140 | 5 | 5430 |
| b3 b2 + reads through the gate | 27m11s [13m32s-53m27s] | 11m5s | 1m10s | 3m40s | 105 | 0 | 5983 |
| c no limiter | 25m14s [11m17s-49m28s] | 4m1s | 22s | 29s | 759 | 22 | 2173 |
| d main legacy | 28m46s [11m46s-53m58s] | 9m27s | 31s | 2m49s | 665 | 15 | 5104 |
| d0 legacy, no quota | 28m49s [11m48s-53m55s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, tight build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m14s [4m40s-10m56s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 6m6s [4m46s-11m22s] | 3m20s | 21s | 32s | 818 | 32 | 1796 |
| b AIMD | 10m18s [6m22s-13m14s] | 7m32s | 1m3s | 2m31s | 522 | 20 | 4067 |
| b2 AIMD + engine 12 + Retry-After | 10m8s [7m35s-13m32s] | 7m33s | 1m4s | 3m21s | 518 | 22 | 4075 |
| b3 b2 + reads through the gate | 14m5s [9m32s-15m8s] | 11m5s | 2m20s | 6m36s | 702 | 0 | 5983 |
| c no limiter | 6m6s [4m22s-10m24s] | 3m5s | 20s | 30s | 986 | 33 | 1662 |
| d main legacy | 10m40s [5m38s-13m49s] | 7m45s | 28s | 2m37s | 1463 | 39 | 4183 |
| d0 legacy, no quota | 10m36s [5m38s-13m48s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, no build (all 30 at t=0), background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 2m0s [1m7s-2m13s] | - | 26s | 1m7s | 0 | 0 | 5983 |
| a fixed 10/s | 28s [27s-32s] | 23s | 8s | 21s | 973 | 46 | 209 |
| b AIMD | 1m46s [1m38s-4m0s] | 1m46s | 52s | 1m22s | 953 | 42 | 956 |
| b2 AIMD + engine 12 + Retry-After | 1m46s [1m42s-2m49s] | 1m50s | 52s | 1m23s | 946 | 41 | 989 |
| b3 b2 + reads through the gate | 11m46s [8m32s-13m0s] | 11m5s | 3m27s | 9m9s | 1638 | 0 | 5983 |
| c no limiter | 28s [26s-34s] | 22s | 8s | 20s | 988 | 45 | 196 |
| d main legacy | 4m47s [2m45s-5m2s] | 4m7s | 16s | 2m10s | 1535 | 46 | 2227 |
| d0 legacy, no quota | 5m20s [2m51s-5m27s] | - | 31s | 2m43s | 0 | 0 | 5484 |

**CANARY, calibrated build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 27m32s [15m37s-55m2s] | - | 2m26s | 3m9s | 0 | 0 | 6853 |
| a fixed 10/s | 23m52s [15m2s-54m23s] | 6m7s | 2m24s | 2m48s | 487 | 19 | 3302 |
| b AIMD | 30m48s [17m12s-57m42s] | 11m25s | 3m2s | 5m2s | 131 | 4 | 6167 |
| b2 AIMD + engine 12 + Retry-After | 29m14s [16m57s-57m25s] | 10m36s | 3m7s | 4m36s | 124 | 5 | 5723 |
| b3 b2 + reads through the gate | 31m34s [16m57s-57m53s] | 12m41s | 3m15s | 5m56s | 75 | 0 | 6853 |
| c no limiter | 25m56s [14m28s-50m43s] | 4m31s | 2m23s | 2m30s | 786 | 19 | 2440 |
| d main legacy | 3h19m17s [1h40m58s-3h37m28s] | 11m45s | 18m26s | 1h32m22s | 60 | 1 | 6344 |
| d0 legacy, no quota | 3h19m10s [1h41m1s-3h41m16s] | - | 18m26s | 1h32m17s | 0 | 0 | 6354 |

## 6. What the numbers say

The owner's rule: if the release time of the recoverable deploy with the AIMD limiter comes out above today's, stop and report.

1. **The call diet moved the quota floor.** The control plane calls of a median release (435 functions, with the estimated extras) went from
   9898 to 5983 (direct) against 5484 for main's legacy: the least time they take at 15 req/s is now 6m39s against 6m0s for legacy (it was 11m
   against 6m). The recoverable deploy still makes about 9 percent more calls than legacy (13.8 against 12.6 per function; section 2).
2. **Calibrated overlap (closest to production): a tie or a little better, with no false FAILED.** `b3` (the design that is wired) takes 27m13s
   against 28m49s for legacy, inside the spread of the samples, because 20+ minutes of it are build; with 20 percent of the quota used by others
   27m11s against 28m49s, with 40 percent 27m11s against 28m46s. The deploy of one service is slower than legacy's (p50 58s to 1m10s against 30s,
   p95 2m52s to 3m40s against 2m41s to 2m49s) because the limiter holds each process to its share. Legacy fails services with throttling in the same
   runs (9 of 46 alone, 13 with 20 percent, 15 with 40 percent); `b3` fails none. Canary: 29m30s to 31m34s for `b3` against 3h19m for legacy.
3. **When the deploy phases of the 30 jobs overlap a lot, the recoverable release is slower than the legacy release that is never throttled
   (`d0`).** Tight: `b3` 9m52s (11m28s with 20 percent background, 14m05s with 40) against `d0` 10m36s; no build: 8m17s (9m42s, 11m46s) against 5m19s.
   Legacy itself does not finish those releases (`d`: 30 to 46 of 46 services fail with throttling, so its "4m39s" is a release that stopped early),
   and `a` and `c` fail even more; only `b3` completes every service. This is the model's worst case (all 30 deploy at the same instant) and the
   regime in which the floor (6m39s to 11m at 15 req/s) is what limits the release: nothing goes under it but fewer calls.
4. **AIMD with the reads through the gate (`b3`) is the variant that does not fail services**: 0 false FAILED in every regime and background level,
   where `b` and `b2` (the SDK retries inside the read client, not paced) still lose 0 to 5 services in the calibrated regime and 11 to 42 in the tight
   and aligned ones. That is why the reads moved into the gate (wired).
5. **`parallelDeploys` matters.** A single-service deploy says 1 and starts at the cap (10 req/s); a release of 30 starts each process at 0.5 req/s and
   climbs. The CI has to pass its matrix size (`--parallel-deploys`, `DRAFT_DEPLOY_PARALLEL_DEPLOYS` or `rollout.parallelDeploys`).

The same model says that today's legacy also fails services with throttling when the deploys overlap. Whether that matches production is not
known (no failure rate was given); if production shows far fewer, the real overlap of the deploy phases is lower than modeled. The relative
result between the designs does not depend on it; the absolute numbers do.

## 7. What is done and what is left

Done in this branch: the call diet (section 2), the limiter and the read retries wired into the recoverable clients, `parallelDeploys` from the flag,
the environment and the pkl setting, the sim with background traffic. The engine retry policy (12 attempts for a throttle, wait at least Retry-After)
is a separate small commit on top (`internal/recovery/engine/retry.go`).

Left:

1. Telemetry from `Limiter.Stats` (`limiter.wait_ms` per step, decreases, rate) is not wired.
2. `rollback` builds its own clients (`cmd/commands/rollback`) and is not limited; it runs alone on a service, so it has no fair-share problem.
3. The real size of the `Retry-After` header in prod has not been observed (the simulation assumes 1 s).
4. Reduce calls further if parity WITH the extras is wanted (section 2: patch the cached version list on a delete, the second `GetAlias` of a canary
   from the `UpdateAlias` answer, skip `ListAliases` when nothing is deleted).
5. The T0 scenarios of section 9 have to be re-run by the owner.

## 8. Limits of this study

- The Lambda account bucket (burst of one second, rejection charges nothing, Retry-After 1 s) is an assumption; the
  measured fact is the 15 req/s.
- Latencies and waits are the design's unmeasured parameters; the call counts are measured (code-only, fake Lambda,
  one page of versions), the extras are estimates.
- Job overlap is a model (build time) tuned to one data point (the 6 minute redeploy median); the 23 minute release
  median (build included) is reproduced only by some samples because it depends on whether the large services are drawn.
- Rollbacks after a false FAILED add calls and are not simulated, so every failing row is optimistic.
- The other callers of the account are a constant share of the control plane quota with Poisson arrivals; real ones are bursty
  and unknown (20 and 40 percent are the two levels asked for, not measurements).
- The read cache is only as good as its invalidation: a change made by someone else DURING a deploy to something the cache holds (a version
  published or deleted outside, an async config or a provisioned concurrency created outside) is not seen until the next deploy. The plan
  reads it fresh; the close reads fresh what it must (GetAlias, GetFunction, a provisioned concurrency that exists) and takes the rest from what
  this deploy last saw.

## 9. AWS assumptions the call diet makes, and the T0 scenarios to re-run

1. `GetFunction` without Qualifier carries the tags: MEASURED by T0 (scenario `tags`, `get.tagK2`), but with a role that has `lambda:ListTags`;
   without it AWS omits `Tags` silently (run/stackcheck.go reads `ListTags` on purpose for that reason). The role of the deploy must have it: an
   observation that reads no tags would see every tag as removed, where `ListTags` failed loudly with AccessDenied.
2. `GetFunction` (no Qualifier) carries `Concurrency.ReservedConcurrentExecutions` when there is a reservation, an explicit 0 as a present 0, and
   nothing when there is none: NOT measured (scenario `getfunction_carries_tags_and_concurrency`, `unsure`).
3. The tags and the concurrency of `GetFunction` are as fresh as `ListTags` / `GetFunctionConcurrency` right after a write (no extra lag): NOT
   measured (the same scenario, `latest.tagsEqualListTags`).
4. `GetFunction` with `Qualifier` = a version or an alias: the diet does not rely on it (the observation reads the published version by its number,
   after reading the alias); the scenario records what it returns, `unsure`. T0 already measured the RevisionId of `GetFunction(Qualifier = alias)`
   and of `GetAlias` (`revision_id_changing_operations`).

To re-run on AWS (the owner runs the AWS half): the new `getfunction_carries_tags_and_concurrency` (`-run 'TestParity/getfunction_carries_tags_and_concurrency'`);
`tags` and `reserved_concurrency` are the reference it is compared with (they read the same data through `ListTags` and `GetFunctionConcurrency`) and are
worth re-running in the same session. Every other T0 scenario calls the API directly and does not depend on what the deploy now reads.
