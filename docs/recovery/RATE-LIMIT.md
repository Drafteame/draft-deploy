# Lambda API rate limiting for the recoverable deploy

Status: the limiter, its decorators and the read retries are wired into the recoverable production clients
(`productionClients`). The classic (no-flags) deploy is NOT untouched: its preflight, the classic deployer, the HTTP API adapter,
`plan`, `rollback` and `adopt` also build their Lambda client through the factory (section 3.1: every call through the process Limiter,
reads retried), and `internal/pkg/aws.LoadConfig` applies `awsclient.Tune` (10 attempts, 20 s backoff cap) to every non-Lambda service
and to the classic Lambda writes; the SDK default was 3 attempts. What the classic path keeps is its flags, its output and its write
semantics (below). The deploy was put on a call diet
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

| Call | Bucket | Before direct | After direct |
|---|---|---|---|
| `GetAlias` | control | 4 | 3 |
| `ListVersionsByFunction` | control | 4 | 2 |
| `GetProvisionedConcurrencyConfig` | control | 2 | 1 |
| `GetFunctionEventInvokeConfig` | control | 2 | 1 |
| `GetFunctionConcurrency` | control | 2 | 0 |
| `ListTags` (permission check, ONCE per deploy, not per function) | control | 2 | 0 (+1 per deploy) |
| `UpdateFunctionCode`, `PublishVersion` | control | 1 + 1 | 1 + 1 |
| `UpdateAlias` | control | 1 | 1 |
| **Control plane total per function** | 15 req/s | **19** | **10** (+1 per deploy) |
| `GetFunction` ($LATEST, published version, settle polls, existence checks) | GetFunction, 100 req/s | 13 | 13 |
| `GetPolicy` | GetPolicy, 15 req/s | 0 | 0 |

The `canary` strategy that used to sit in this table (11 control plane calls, 14 `GetFunction`) was retired; its figures are gone with it. A one-step `gradual` is the same code path as the progressive plan with one move instead of five (control plane 11 with one stage after the first move).

The 5-stage progressive plan of the strict stages (`sim.Progressive`, 5, 20, 50, 75, 100) adds four moves to `direct`: control plane per function `UpdateAlias` 5, `GetAlias` 3, `ListVersionsByFunction` 2, `UpdateFunctionCode` 1, `PublishVersion` 1, `GetProvisionedConcurrencyConfig` 1, `GetFunctionEventInvokeConfig` 1 = **14** (+1 `ListTags` per deploy), and `GetFunction` 17 (its own 100 req/s quota). The budget was 12.6 (parity with main) and is now **14**: the 5-stage plan needs it because it moves the alias five times (5 `UpdateAlias`), and `TestProgressiveCallProfile` pins the plan at exactly the budget (`maxControlCallsPerFunction`). Only control plane calls count against the cap and the 15 req/s: `GetFunction`, `GetPolicy` and `Invoke` are classified apart (`ratelimit.ClassOf`).

A strict stage (prod) never degrades a gradual plan to direct, so a service with no function with traffic also pays the 5-stage profile (and its stages read CloudWatch, which has its own quota and not the Lambda one): 4 more `UpdateAlias` per function than the direct exit it used to take (14 control plane calls per function instead of 10, plus 4 `GetFunction`). The budget (`maxControlCallsPerFunction` 14) already covers it and `TestProgressiveCallProfile` pins it. Over a release of 435 functions the control plane total goes from about 5594 to 7334 calls, so the floor at 15 req/s goes from about 6.2 to about 8.1 minutes if every call ran against the quota with no other wait; the extra calls land in the 45 s stage holds, so they are spread over time, not added to the final burst.

The owner's budget is at most 14 control plane calls per function (it was 12.6, the measured figure of main's legacy deployer with its extras, until the 5-stage progressive plan needed 14). Both strategies are inside it (`maxControlCallsPerFunction` in the profile test, which counts the per-function calls only: `ListTags` is once per deploy, so a deploy of ONE function pays it whole, 11 and 15 in total). `ListAliases` is not in the measured table: the fake has no `ListAliases` and the tests use a stub, so neither before nor after counts it. Before the diet the prune called it for every function (real before: 20 and 22); now it is called only when the version list leaves something to delete, so for a function that deletes nothing it is 0.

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
6. **Three further cuts**: the prune deletes patch the cached version list instead of dropping it (no re-list at the close); the second move of a staged rollout starts from the answer of the first `UpdateAlias` instead of a `GetAlias` (if someone else moved the alias during the hold, the RevisionId guard of `UpdateAlias` refuses the move: it never writes over a foreign change); the prune lists the aliases only when the version list leaves something to delete (the aliases can only protect versions).
7. **Tags come ONLY from the `GetFunction` WITHOUT qualifier** (T0 measured: with `Qualifier` = a version or an alias it returns neither Tags nor the Concurrency block). Audit: the observation reads them from the $LATEST response; the verifies of the runtime steps use the function ARN without qualifier. `GetFunction` also omits the tags silently when the role lacks `lambda:ListTags`, which would read as "no tags" (the deploy would remove them, or report drift): one `ListTags` per deploy, on the first function the plan observes (a run that only creates functions checks at the close), fails the deploy before it writes when it is denied or when it returns tags that GetFunction did not. It is one call per deploy because the permission belongs to the role, not to the function.
8. **`GetPolicy` is not cached on purpose**: its RevisionId is the one that guards `AddPermission` / `RemovePermission` and it moves with
   many other operations (T0: the alias RevisionId), so the steps read it right before each call. It is its own bucket (15 req/s) and 0.25
   per function by estimate.

Real functions add calls that a code-only fixture does not have (estimates, not measured): `UpdateFunctionConfiguration` (assumed 30
percent of the functions), the version prune (2: ListAliases, DeleteFunction; the deletes patch the cached list), triggers (1 `ListEventSourceMappings` for half of the functions: the api repo has 197 SQS, 184 httpApi and 50
schedule events over 687 functions) and `GetPolicy` for a quarter. With those, about 12.8 control plane calls per function (direct, 5594 over a
435-function release) and 16.9 (progressive, 7334), against 22.8 / 24.8 before the diet and **12.6 for main's legacy deployer** (read from the code,
not measured: UpdateCode, UpdateConfiguration, ListTags, DeleteFunctionConcurrency, GetAlias x2, GetProvisionedConcurrencyConfig, PublishVersion,
UpdateAlias, plus the same extras; 5484 over the same release). So the measured code-only figure is under the budget, and with the estimated extras the recoverable deploy is 0.2 calls above legacy for direct (12.8 against 12.6, +2 percent) and above it for the progressive plan in the release totals (7334 against 6354, +15 percent: four more moves per function, each with its `GetFunction`). The extras are estimates (every function assumed to prune one version); a function that deletes nothing saves the `ListAliases` too.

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
  (`MinUtilization`). A process waiting in a stage hold, or with fewer calls than its rate, proves nothing about
  the quota and does not grow.
- The limiter itself paces and learns; it does not retry. The retries live in the decorators of section 3.1 (reads) and in the engine (writes), and every attempt goes through the limiter again, by then slower and, if AWS said so, paused.
- Never sleeps under its lock; all time comes from an injected `Clock` (same method set as `engine.Clock`).
- `ParallelDeploys` comes from configuration: `service.pkl` `rollout.parallelDeploys`, flag `--parallel-deploys`,
  environment variable `DRAFT_DEPLOY_PARALLEL_DEPLOYS` (`ratelimit.ParallelDeploysEnv`), default 1. The CI knows its
  matrix size. `ratelimit.ForParallelDeploys(n)` builds the config. Precedence: flag, then environment, then pkl, then 1 (a deploy of one
  service). The flag and the pkl setting exist ONLY for the recoverable mode: outside it they are refused before anything is touched (pattern
  F15, `--parallel-deploys needs --state-table and --package-bucket (the recoverable mode)`; same for `rollout.parallelDeploys`); the environment
  variable is ignored there (a CI shares it between steps). Resume reads the same environment variable; `rollback`, `adopt` and the preflight share the process Limiter through `awsclient` (section 3.1).

### 3.1 Every call goes through the factory

`internal/pkg/awsclient` is the ONLY place that builds an AWS service client. `TestNoBareClientConstructors` (an AST walk over every
non-test Go file) fails the build of anyone who calls `lambda.NewFromConfig`, `<service>.NewFromConfig` / `.New` or `config.LoadDefaultConfig`
anywhere else (the real-AWS parity harness is the one allowed exception). `TestEveryMethodOfFullGoesThroughTheLimiter` (reflection over
`ratelimit.Full`, the production Lambda client interface) fails when a method is added and not decorated.

The default deploy path may not depend on `internal/recovery/...` (`TestDefaultDeployPathDoesNotDependOnRecovery`), so the factory is in two layers:
`internal/pkg/awsclient` (no recovery dependency: `Tune`, the constructors of every service, `LambdaSDK`, `LambdaSingleAttempt`, the `LambdaAPI` interface) and
`internal/recovery/lambdaclient` (the Lambda client behind the process Limiter, `ProcessLimiter`, `LimiterFor`). `internal/actions` and `cmd` build the
limited client and hand it to the classic deployer (`deployer.NewWithLambda`), to the HTTP API adapter (`httpapi.NewAWSClientWithLambda`) and to `plan`.
`deployer.New(cfg)` keeps the plain SDK client.

Lambda: `lambdaclient.Lambda` returns a `ratelimit.Client` over a client with the SDK retryer OFF (`RetryMaxAttempts=1`, `NopRetryer`: an SDK retry
happens inside the call, where the Limiter neither paces nor sees it). EVERY call goes through the process Limiter (`lambdaclient.ProcessLimiter`,
sized by `lambdaclient.LimiterFor(parallelDeploys)` before the first call of `deploy`, so the preflight is paced too):

| Call | Attempts | Retry |
|---|---|---|
| Read (`GetFunction`, `GetAlias`, `ListVersionsByFunction`, `GetFunctionConcurrency`, `GetProvisionedConcurrencyConfig`, `GetFunctionEventInvokeConfig`, `ListTags`, `ListAliases`, `ListEventSourceMappings`, `GetPolicy`) | 12 | only a throttle (429, `TooManyRequestsException`, `ThrottlingException`); equal jitter 200 ms .. 20 s (cap per wait), at least the Retry-After; each attempt through the Limiter |
| Write, recoverable mode | 1 at the transport | the ENGINE decides (INTENT, 12 attempts for a throttle, Verify reads through the retrying reader, never a blind repeat of a timeout or a 5xx) |
| Write, classic deployer (`lambdaclient.ClassicLambda`, no engine above it) | SDK retryer of the config (`Tune`: 10) | what the classic deploy always had, so a write the SDK repeats (a throttle, but also a 5xx or a timeout) CAN be sent again, `PublishVersion` included: a timeout on it may publish a second version (the recoverable mode never does that: one attempt, the engine decides); the first attempt goes through the Limiter, a repeat inside the SDK does not. `ratelimit.WithWriteRetry` (throttle-only repeat, never a timeout or a 5xx) exists for a caller with neither engine nor SDK retryer; nothing uses it today |
| `Invoke`, recoverable mode (data plane, `ClassUnlimited`: not paced) | 1 at the transport | the healthcheck (`steps/alias/health.go`) owns a bounded loop of 12 attempts, ONLY for a throttle, waiting at least the Retry-After (capped at 1 minute per wait); a 5xx or a timeout is a failed healthcheck, never a second invocation |
| `Invoke`, classic deployer (`ClassicLambda`) | the SDK default: 3 attempts in all | what it had before the factory (`awsclient.LambdaSDKDefault`: not the 10 of `Tune`); the SDK repeats a throttle, a 5xx and a timeout, invisible to the Limiter after the first attempt. Pinned by `TestClassicInvokeKeepsTheSDKDefaultOfThreeAttempts` |

**IAM propagation.** Right after a role is created or its trust policy changes, Lambda refuses `CreateFunction` and `UpdateFunctionConfiguration` with `InvalidParameterValueException` ("The role defined for the function cannot be assumed by Lambda."). Both clients (`Lambda` and `ClassicLambda`) send exactly those two calls again, and only for that message, with `ratelimit.RolePropagationPolicy`: 6 attempts, equal-jitter waits of 1 s to 8 s (about 30 s at most), each attempt through the Limiter and counted in the retry budget. AWS refuses the call before running it, so the repeat cannot duplicate an effect, which is why the engine's client gets it too. Any other `InvalidParameterValueException` is returned at once; a role that does not propagate in time fails with the AWS error and the deploy can be re-run.

Total waiting cap: every layer that retries a call (the read retries of the limiter, the engine retries around them, the healthcheck loop does not count) draws
from ONE `ratelimit.Budget` carried in the context (`ratelimit.WithBudget`, `ratelimit.DefaultWaitCap` = 3 minutes of waiting, set by the outermost layer; the
nested ones share it). Each retry takes its wait from the budget before sleeping; when it is spent the last throttle is returned as it is and the retries are
exhausted. So a throttle that lasts costs about 3 minutes in all, never 12 x 12 attempts. Details that follow from the code:

- A wait that does not fit in what is left FAILS the `Take` and sets the budget to 0: one long Retry-After (say 100 s with 60 s left) ends the retries of every layer of the chain, including the ones that would have waited 200 ms.
- The read retries (`ReadPolicy.delay`) are bounded ONLY by the budget: a Retry-After is honoured as given (a 170 s Retry-After is slept once; one above the budget is not slept and the throttle is returned). The engine (`delayAfter`) and the healthcheck loop cap the Retry-After they honour at 1 minute per wait; the limiter's own pause (`Acquire`) caps it at `MaxHold` = 30 s.
- The Verify reads of a step do not run under the step's budget (it is set around the Call): each read call that goes through the decorator starts a budget of its own, so Verify reads draw from no shared budget.
- The retries of a DynamoDB write (`RunWrite`) draw nothing from the budget and ignore Retry-After; they keep the default 6 attempts. The budget counts planned waits, not the clock (it works the same with
an injected clock); the limiter's own pacing (`Acquire`) is not part of it. When the budget is spent, the failure policy below applies.

Every other service (CloudWatch, API Gateway, DynamoDB, S3, STS, IAM, SSM, CloudWatch Logs, CloudFormation, EventBridge) keeps the SDK retryer with the
settings of `awsclient.Tune`: standard mode, 10 attempts, backoff capped at 20 s, no client side retry quota. `internal/pkg/aws.LoadConfig` applies it, and
every constructor of the factory applies it to a config that did not choose its own retryer. EventBridge writes keep their per call
`RetryMaxAttempts=1`; ENSURE_IAM uses `resources.NewAWSIAMSingleAttempt` (the engine owns its writes; its reads put the retrying retryer back per call).
(`steps/iam.NewClient` was never used by the production wiring, which built `resources.NewAWSIAM` and so left ENSURE_IAM mutations on the SDK retryer; it is deleted.)

The lease renewal does not depend on the Limiter: it writes DynamoDB (`store`), never Lambda, so a call waiting for a slot or for a Retry-After cannot delay it.

Where each layer was before (`throttle-inventory`) and is now:

| Call site | Before | Now |
|---|---|---|
| preflight `ObserveRole` (3 reads per function) | SDK, 3 attempts, no Limiter | Limiter + 12 read attempts |
| `steps/alias` `getAlias`, `move()` `GetFunction` (before `engine.Run`) | Limiter, 1 attempt | Limiter + 12 read attempts |
| Verify closures, `lambda/wait.go`, `revision.go`, onboarding reads, `lifecycle` | Limiter, 1 attempt | Limiter + 12 read attempts |
| observe, engine verifier, prune listing, close, resume probes | Limiter + 12 attempts | unchanged |
| writes of the steps | Limiter, 1 attempt (engine retries) | unchanged |
| `rollback` (Lambda, reader) | no Limiter, 1 attempt / SDK 3 | Limiter + 12 read attempts |
| `adopt`, `deploy --adopt-drift` reader | SDK 3, no Limiter | Limiter + 12 read attempts |
| `plan`, classic deployer, HTTP API adapter (Lambda part) | SDK 3, no Limiter | Limiter + 12 read attempts; writes keep the SDK retryer (10 attempts) |
| healthcheck `Invoke`, recoverable | raw client, 3 attempts | via the factory, 1 attempt at the transport + the healthcheck loop (12 attempts, throttle only, Retry-After) |
| healthcheck `Invoke`, classic deployer | raw client, 3 attempts | 3 attempts (SDK default, unchanged), through the Limiter for the first one |
| CloudWatch, API Gateway, DynamoDB, S3, STS, SSM, IAM, Logs, CFN, EventBridge | SDK default (3 attempts) | SDK, 10 attempts, 20 s backoff cap |
| API Gateway (HTTP API) READS, recoverable deploy (`httpapi.NewClient` builds the config with the SDK retryer off) | 1 attempt: a `TooManyRequestsException` in the preflight failed the step (`VERIFIED_NOT_APPLIED`, DEV-1396) | per call `awsclient.ReadRetryer` (10 attempts, 20 s backoff cap, no Limiter, no shared budget); WRITES stay at 1 attempt for the engine |

Failure policy under throttling (`internal/recovery/run`): a throttle that ran out its retries is a DEFINITE REJECTION (AWS refused the call before running it; the engine only
repeats a call after a throttle or a busy function, never after a timeout or a 5xx, so an exhausted throttle never hides an applied attempt). With no alias
moved the operation closes FAILED (`VERIFIED_NOT_APPLIED`, service free); with aliases moved they are restored atomically and it closes ROLLED_BACK. That holds
for a read that gave up (the pre-`Run` read of an alias move included) and for an engine step whose retries ran out. "A 429 never rolls back" holds only while
retries remain. Which throttles are NOT definite, and why:

- a throttle of a DynamoDB WRITE (`engine.WriteError`, `ErrWriteRetriesExhausted`): the state store may or may not hold the row, and that is not an AWS call being refused: BLOCKED as before
  (chaos CH03.5);
- a step left UNKNOWN because its Verify read could not tell (a timeout or lost response first): the step may have applied: BLOCKED `AWS_RESULT_UNKNOWN`;
- a retry that ran out on a busy function (`ResourceConflictException`) rather than a throttle;
- a multi-call step (SYNC_TRIGGERS, RECONCILE_HTTP_API, ENSURE_IAM) that ran out of retries after some of its calls applied: it may be partially applied, so it BLOCKS.

The throttle of each failed lane is written to its FUNCTION row (`failureCause`) and `status` prints it (`laneFailures` in `--json`).

#### Throttling that stays BLOCKED: three multi-call steps

Most throttling is harmless. A call that AWS keeps refusing with 429 after the retries and the 3 minute waiting cap ran out is treated as a definite rejection: nothing was applied, so the operation closes FAILED when no alias moved, or ROLLED_BACK when some did. Three steps are the exception: ENSURE_IAM (the execution role and its policies), RECONCILE_HTTP_API (the API definition, permissions and the stage promotion) and SYNC_TRIGGERS (event source mappings, EventBridge rules and targets). Each makes several calls in a row, so a throttle that exhausts the retries in the middle can leave part of the step applied (for example the role created with one of its policies, the API definition reimported but the stage not promoted, or the queue mapping created but the schedule target missing). That is a real partial state, not a clean rejection, so the operation ends BLOCKED with reason AWS_ERROR and the service stays reserved. `status` shows the cause: for ENSURE_IAM and RECONCILE_HTTP_API a line "step N failure: throttle: ..." under the failed step, and for SYNC_TRIGGERS a "lane failure <function>: throttle: ..." line (also `failureCause` and `laneFailures` in `status --json`). The way out depends on how far the release got. ENSURE_IAM runs before any function is touched, so `resume` runs it again (every call is idempotent) and finishes the release as SUCCEEDED with the same AWS state as an uninterrupted deploy. RECONCILE_HTTP_API and SYNC_TRIGGERS run after the aliases moved; the run already restored them to the previous version, and `resume` refuses that state on purpose (it would otherwise read the restore as a finished rollout), so run `rollback` (or `adopt` if the current state is the one to keep).

ENSURE_IAM: the IAM client is `resources.NewAWSIAMSingleAttempt` (one attempt per write, because the engine owns the INTENT/Verify semantics of a mutation). Its throttled
writes are retried by the ENGINE (12 attempts with backoff, more than the 3 of the SDK retryer it had before, and within the shared waiting cap); a 5xx or a timeout of a write goes to Verify,
as for every other step. Its reads keep the retrying SDK retryer per call (10 attempts). Pinned by `TestEnsureIAMUnderThrottlingStillCreatesTheRole` and
`TestSingleAttemptIAMStillRetriesItsReads`.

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
  Progressive adds four holds of 45 s per SERVICE and four more moves. The script follows the call diet: the plan's observation reads 4
  control plane calls, the final one 1 (GetAlias; the rest is cached), the Baseline reads nothing.
- Background traffic (`Scenario.Background`): OTHER callers of the account (other CI, humans, other tools) use 20 percent (3 req/s) or
  40 percent (6 req/s) of the 15 req/s control plane for the whole release, at random (Poisson arrivals), through the same bucket;
  their calls are never retried and are left out of every counter of the tables, and the quota floor is computed on what is left of the
  quota. They share the quota, not the limiter: nothing tells the deploys about them but the throttles.
- Main's legacy is modeled from `internal/deployer`: 4 functions at a time, each one serial, SDK default retries
  (3 attempts, throttle backoff, retry token bucket), `sleepWithBackoff` polls that retry throttles forever,
  `updateAliasWithRetry`, and for `gradual` 3 minutes per step and 3 minutes of bake PER FUNCTION.
- Jobs: a job spends `(210 s + 8 s x functions) x lognormal(sigma 0.5)` before its deploy ("calibrated"; the median
  service then takes about 6 minutes end to end, the owner's manual redeploy median), or less ("tight"), or nothing
  ("no build": the worst case, all 30 deploys start at the same instant).

Designs: `a` fixed 10 req/s per process (the old design, no Retry-After); `b` the AIMD limiter with
`parallelDeploys = 30`, engine unchanged; `b2` = b with the engine at 12 attempts and honoring Retry-After; `b3` = b2
plus the reader client's retries moved from the SDK into the gate (section 2; this is the wired design); `c` no limiter, engine unchanged;
`d` main's legacy; `d0` legacy with an account with no quota (what "today" would take if it were never throttled).
"False FAILED" = a service that ends FAILED because of throttling alone (nothing was wrong with the change).

## 5. Results

All numbers are the model's (section 8). Direct strategy unless it says progressive. Release wall-clock includes the build in the first
two tables (same builds in every row, so the rows compare). "svc p50 / p95" is the deploy time of one service WITHOUT the build.
Floor = control plane calls / quota available to the release: the least time that many calls take under the quota.
Five samples of 46 services (431, 312, 460, 483, 435 functions); the tables show the median and, in brackets, the range.

### 5.1 The account alone (no background traffic)

Calibrated build stagger (closest to production):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m26s [11m35s-50m56s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 25m55s [11m41s-51m28s] | 4m46s | 26s | 47s | 364 | 11 | 4285 |
| b AIMD | 27m5s [12m46s-53m15s] | 6m13s | 59s | 2m42s | 24 | 0 | 5594 |
| b2 AIMD + engine 12 + Retry-After | 27m6s [12m46s-53m15s] | 6m13s | 59s | 2m41s | 18 | 0 | 5594 |
| b3 b2 + reads through the gate | 27m3s [12m45s-53m15s] | 6m13s | 59s | 2m41s | 15 | 0 | 5594 |
| c no limiter | 25m35s [11m35s-51m6s] | 3m41s | 22s | 35s | 728 | 15 | 3318 |
| d main legacy | 28m57s [11m49s-53m56s] | 6m1s | 30s | 2m40s | 233 | 6 | 5413 |
| d0 legacy, no quota | 28m49s [11m48s-53m55s] | - | 31s | 2m41s | 0 | 0 | 5484 |

Tight build stagger (heavy overlap of the deploy phases):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m13s [4m40s-10m55s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 6m52s [4m46s-11m16s] | 3m10s | 23s | 40s | 782 | 26 | 2853 |
| b AIMD | 8m52s [6m30s-13m15s] | 5m21s | 1m2s | 2m56s | 214 | 8 | 4816 |
| b2 AIMD + engine 12 + Retry-After | 8m52s [6m29s-13m25s] | 5m38s | 1m0s | 2m45s | 224 | 8 | 5063 |
| b3 b2 + reads through the gate | 9m28s [7m10s-13m37s] | 6m13s | 1m19s | 3m47s | 135 | 0 | 5594 |
| c no limiter | 6m11s [4m41s-10m59s] | 2m23s | 22s | 31s | 1038 | 26 | 2142 |
| d main legacy | 10m36s [5m44s-13m57s] | 5m12s | 29s | 2m45s | 1073 | 33 | 4678 |
| d0 legacy, no quota | 10m41s [5m38s-13m52s] | - | 31s | 2m41s | 0 | 0 | 5484 |

No build, all 30 deploys at t=0 (worst case):

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 1m59s [1m7s-2m12s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 31s [27s-35s] | 17s | 8s | 22s | 1003 | 46 | 255 |
| b AIMD | 2m21s [1m55s-4m9s] | 1m31s | 50s | 1m24s | 796 | 38 | 1364 |
| b2 AIMD + engine 12 + Retry-After | 2m31s [1m59s-3m32s] | 1m39s | 56s | 1m27s | 816 | 36 | 1485 |
| b3 b2 + reads through the gate | 7m48s [6m9s-8m17s] | 6m13s | 2m6s | 6m9s | 687 | 0 | 5594 |
| c no limiter | 30s [29s-36s] | 17s | 8s | 23s | 1022 | 45 | 249 |
| d main legacy | 4m43s [2m23s-5m8s] | 2m50s | 16s | 2m12s | 1329 | 46 | 2547 |
| d0 legacy, no quota | 5m23s [2m51s-5m27s] | - | 31s | 2m43s | 0 | 0 | 5484 |

Progressive strategy (5, 20, 50, 75, 100), calibrated build stagger:

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 38m40s [27m41s-1h7m14s] | - | 8m28s | 9m15s | 0 | 0 | 7334 |
| a fixed 10/s | 38m25s [27m47s-1h6m43s] | 6m6s | 8m29s | 8m53s | 236 | 7 | 5495 |
| b AIMD | 40m57s [29m5s-1h10m1s] | 8m9s | 9m12s | 11m8s | 5 | 0 | 7334 |
| b2 AIMD + engine 12 + Retry-After | 40m57s [29m5s-1h10m0s] | 8m9s | 9m13s | 11m7s | 15 | 0 | 7334 |
| b3 b2 + reads through the gate | 40m57s [29m5s-1h9m59s] | 8m9s | 9m12s | 10m56s | 3 | 0 | 7334 |
| c no limiter | 33m53s [26m29s-1h6m8s] | 4m45s | 8m24s | 8m40s | 648 | 11 | 4271 |
| d main legacy | 3h19m12s [1h40m57s-3h41m11s] | 7m4s | 18m25s | 1h32m19s | 9 | 0 | 6354 |
| d0 legacy, no quota | 3h19m10s [1h40m58s-3h41m5s] | - | 18m26s | 1h32m11s | 0 | 0 | 6354 |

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
| ideal, no quota | 25m26s [11m35s-50m56s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 25m55s [11m40s-51m27s] | 5m49s | 26s | 51s | 413 | 13 | 4182 |
| b AIMD | 27m4s [12m47s-53m15s] | 7m35s | 1m0s | 2m43s | 90 | 3 | 5460 |
| b2 AIMD + engine 12 + Retry-After | 27m6s [12m45s-53m11s] | 7m16s | 1m0s | 2m39s | 85 | 3 | 5230 |
| b3 b2 + reads through the gate | 27m5s [12m43s-53m11s] | 7m46s | 1m0s | 2m52s | 34 | 0 | 5594 |
| c no limiter | 23m49s [11m16s-50m34s] | 3m9s | 22s | 32s | 689 | 18 | 2271 |
| d main legacy | 28m54s [11m48s-54m3s] | 7m15s | 31s | 2m40s | 512 | 15 | 5216 |
| d0 legacy, no quota | 28m54s [11m45s-53m53s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, tight build stagger, background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m13s [4m40s-10m55s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 7m42s [4m41s-11m15s] | 3m39s | 22s | 39s | 803 | 30 | 2623 |
| b AIMD | 9m27s [6m1s-13m26s] | 6m9s | 1m4s | 2m47s | 298 | 13 | 4422 |
| b2 AIMD + engine 12 + Retry-After | 9m15s [6m56s-13m17s] | 6m14s | 1m2s | 2m57s | 363 | 15 | 4486 |
| b3 b2 + reads through the gate | 10m57s [8m22s-13m40s] | 7m46s | 1m34s | 4m33s | 298 | 0 | 5594 |
| c no limiter | 6m30s [4m38s-10m26s] | 2m34s | 22s | 30s | 986 | 31 | 1846 |
| d main legacy | 10m46s [5m46s-13m49s] | 6m8s | 27s | 2m47s | 1296 | 36 | 4417 |
| d0 legacy, no quota | 10m41s [5m39s-13m51s] | - | 31s | 2m43s | 0 | 0 | 5484 |

**DIRECT, no build (all 30 at t=0), background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 1m59s [1m7s-2m12s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 30s [27s-38s] | 20s | 8s | 21s | 994 | 46 | 235 |
| b AIMD | 2m14s [1m42s-4m8s] | 1m34s | 52s | 1m24s | 908 | 40 | 1122 |
| b2 AIMD + engine 12 + Retry-After | 2m19s [1m48s-4m41s] | 1m43s | 55s | 1m23s | 880 | 37 | 1240 |
| b3 b2 + reads through the gate | 9m19s [6m58s-9m33s] | 7m46s | 2m31s | 6m59s | 989 | 0 | 5594 |
| c no limiter | 29s [26s-35s] | 19s | 8s | 23s | 996 | 46 | 223 |
| d main legacy | 4m42s [2m38s-5m7s] | 3m25s | 17s | 2m16s | 1442 | 46 | 2457 |
| d0 legacy, no quota | 5m19s [2m51s-5m30s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**PROGRESSIVE, calibrated build stagger, background 20%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 38m40s [27m41s-1h7m14s] | - | 8m28s | 9m15s | 0 | 0 | 7334 |
| a fixed 10/s | 38m25s [27m25s-1h6m42s] | 6m52s | 8m28s | 8m51s | 383 | 13 | 4944 |
| b AIMD | 40m56s [29m5s-1h9m58s] | 9m57s | 9m8s | 11m9s | 52 | 1 | 7167 |
| b2 AIMD + engine 12 + Retry-After | 40m57s [29m5s-1h10m1s] | 10m11s | 9m12s | 11m7s | 25 | 0 | 7334 |
| b3 b2 + reads through the gate | 40m56s [29m5s-1h10m0s] | 10m11s | 9m12s | 11m8s | 14 | 0 | 7334 |
| c no limiter | 28m32s [26m1s-1h5m16s] | 4m32s | 8m24s | 8m35s | 652 | 16 | 3260 |
| d main legacy | 3h19m9s [1h40m57s-3h41m10s] | 8m50s | 18m26s | 1h32m19s | 19 | 0 | 6354 |
| d0 legacy, no quota | 3h19m9s [1h41m1s-3h41m2s] | - | 18m26s | 1h32m11s | 0 | 0 | 6354 |

**DIRECT, calibrated build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 25m26s [11m35s-50m56s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 25m26s [11m36s-51m25s] | 7m5s | 23s | 45s | 576 | 18 | 3822 |
| b AIMD | 27m5s [12m42s-53m11s] | 9m51s | 1m0s | 2m49s | 130 | 3 | 5319 |
| b2 AIMD + engine 12 + Retry-After | 27m4s [12m43s-53m12s] | 9m17s | 59s | 2m40s | 135 | 3 | 5015 |
| b3 b2 + reads through the gate | 27m3s [12m45s-53m15s] | 10m22s | 1m7s | 3m25s | 78 | 0 | 5594 |
| c no limiter | 23m50s [11m28s-49m21s] | 3m56s | 22s | 29s | 714 | 21 | 2125 |
| d main legacy | 28m57s [11m48s-53m57s] | 9m17s | 31s | 2m41s | 636 | 16 | 5012 |
| d0 legacy, no quota | 28m57s [11m47s-53m56s] | - | 31s | 2m43s | 0 | 0 | 5484 |

**DIRECT, tight build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 7m13s [4m40s-10m55s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 6m10s [4m36s-10m57s] | 3m31s | 21s | 31s | 912 | 33 | 1903 |
| b AIMD | 10m30s [6m17s-13m13s] | 6m56s | 1m1s | 2m41s | 458 | 21 | 3740 |
| b2 AIMD + engine 12 + Retry-After | 9m58s [6m53s-13m12s] | 8m2s | 1m6s | 2m56s | 544 | 21 | 4334 |
| b3 b2 + reads through the gate | 13m17s [9m17s-14m22s] | 10m22s | 2m0s | 5m50s | 617 | 0 | 5594 |
| c no limiter | 6m7s [4m22s-9m21s] | 2m48s | 19s | 29s | 940 | 33 | 1509 |
| d main legacy | 10m40s [5m26s-13m54s] | 7m38s | 28s | 2m39s | 1455 | 40 | 4126 |
| d0 legacy, no quota | 10m44s [5m39s-13m48s] | - | 31s | 2m41s | 0 | 0 | 5484 |

**DIRECT, no build (all 30 at t=0), background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 1m59s [1m7s-2m12s] | - | 26s | 1m6s | 0 | 0 | 5594 |
| a fixed 10/s | 34s [30s-38s] | 25s | 8s | 21s | 987 | 45 | 224 |
| b AIMD | 2m8s [1m36s-3m23s] | 1m57s | 51s | 1m25s | 988 | 43 | 1052 |
| b2 AIMD + engine 12 + Retry-After | 2m2s [1m39s-5m32s] | 2m2s | 57s | 1m25s | 1017 | 39 | 1101 |
| b3 b2 + reads through the gate | 11m9s [7m51s-12m46s] | 10m22s | 3m16s | 8m32s | 1568 | 0 | 5594 |
| c no limiter | 30s [29s-36s] | 25s | 8s | 22s | 1022 | 46 | 223 |
| d main legacy | 4m47s [2m47s-5m8s] | 4m8s | 17s | 2m3s | 1462 | 46 | 2228 |
| d0 legacy, no quota | 5m19s [2m51s-5m27s] | - | 31s | 2m40s | 0 | 0 | 5484 |

**PROGRESSIVE, calibrated build stagger, background 40%**

| Design | Release wall-clock | Quota floor | svc p50 | svc p95 | Throttles | False FAILED (of 46) | Control calls |
|---|---|---|---|---|---|---|---|
| ideal, no quota | 38m40s [27m41s-1h7m14s] | - | 8m28s | 9m15s | 0 | 0 | 7334 |
| a fixed 10/s | 31m27s [27m5s-1h6m45s] | 8m3s | 8m26s | 8m52s | 513 | 13 | 4348 |
| b AIMD | 41m19s [29m5s-1h9m55s] | 12m26s | 9m11s | 11m10s | 68 | 1 | 6714 |
| b2 AIMD + engine 12 + Retry-After | 42m1s [29m0s-1h10m19s] | 13m35s | 9m12s | 11m52s | 64 | 1 | 7334 |
| b3 b2 + reads through the gate | 40m57s [29m5s-1h10m44s] | 13m35s | 9m16s | 12m29s | 44 | 0 | 7334 |
| c no limiter | 25m43s [25m19s-55m39s] | 4m56s | 8m24s | 8m32s | 797 | 20 | 2662 |
| d main legacy | 3h19m8s [1h40m59s-3h37m20s] | 11m45s | 18m26s | 1h32m17s | 67 | 2 | 6346 |
| d0 legacy, no quota | 3h19m10s [1h40m57s-3h41m16s] | - | 18m26s | 1h32m20s | 0 | 0 | 6354 |

## 6. What the numbers say

The owner's rule: if the release time of the recoverable deploy with the AIMD limiter comes out above today's, stop and report.

1. **The call diet moved the quota floor.** The control plane calls of a median release (435 functions, with the estimated extras) went from
   9898 to 5594 (direct) against 5484 for main's legacy: the least time they take at 15 req/s is now 6m13s against 6m1s for legacy (it was 11m
   against 6m). The recoverable deploy still makes about 2 percent more calls than legacy (12.8 against 12.6 per function; section 2); the progressive plan makes more (7334 against 6354: four more moves per function).
2. **Calibrated overlap (closest to production): a little better, with no false FAILED.** `b3` (the design that is wired) takes 27m3s
   against 28m57s for legacy, inside the spread of the samples, because 20+ minutes of it are build; with 20 percent of the quota used by others
   27m5s against 28m54s, with 40 percent 27m3s against 28m57s. The deploy of one service is slower than legacy's (p50 59s to 1m7s against 30s,
   p95 2m41s to 3m25s against 2m40s) because the limiter holds each process to its share. Legacy fails services with throttling in the same
   runs (6 of 46 alone, 15 with 20 percent, 16 with 40 percent); `b3` fails none. Progressive: 40m54s to 40m57s for `b3` against 3h19m for legacy.
3. **When the deploy phases of the 30 jobs overlap a lot, the recoverable release can be slower than the legacy release that is never throttled
   (`d0`).** Tight: `b3` 9m28s alone (10m57s with 20 percent background, 13m17s with 40) against `d0` 10m41s; no build: 7m48s (9m19s, 11m9s) against 5m23s.
   Legacy itself does not finish those releases (`d`: 33 to 46 of 46 services fail with throttling, so its "4m43s" is a release that stopped early),
   and `a` and `c` fail even more; only `b3` completes every service. This is the model's worst case (all 30 deploy at the same instant) and the
   regime in which the floor (6m13s to 10m22s at the available quota) is what limits the release: nothing goes under it but fewer calls.
4. **AIMD with the reads through the gate (`b3`) is the variant that does not fail services**: 0 false FAILED in every regime and background level,
   where `b` and `b2` (the SDK retries inside the read client, not paced) still lose services in the overlapping regimes (see the tables). That is why the reads moved into the gate (wired).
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
2. (done) `rollback` and `adopt` build their Lambda client with `lambdaclient.Lambda` and share the process Limiter.
3. The real size of the `Retry-After` header in prod has not been observed (the simulation assumes 1 s).
4. Parity WITH the extras for direct (12.8 against 12.6) would need one more call cut per function.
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

## 9. AWS facts the call diet relies on (T0 run of the new scenario)

`getfunction_carries_tags_and_concurrency` was run on AWS (dev) by the owner:

1. `GetFunction` WITHOUT qualifier returns the tags (and they equal `ListTags` right after a `TagResource`) and the
   `Concurrency` block (the reservation, an explicit 0 as a present 0, nothing when there is none): MEASURED.
2. `GetFunction` WITH `Qualifier` = a version or an alias returns NEITHER Tags NOR the Concurrency block: MEASURED (it was assumed
   otherwise; the fake was wrong and is fixed). The deploy reads tags and reserved concurrency ONLY from the unqualified call.
3. `GetFunction` omits the tags silently when the role lacks `lambda:ListTags` (documented by AWS and relied on by `run/stackcheck.go`;
   NOT measured). The deploy guards it (section 2, item 7): one `ListTags` per deploy, a hard failure before any write.

Nothing new to run on AWS: the scenario's expectations are now all measured values. `tags` and `reserved_concurrency` were clean.

## The tail of a parallel deploy (prune, final observation) and the call table of a real-shaped deploy

Measured on a real dev smoke (4 functions, direct, CloudTrail by caller): the tail after the alias moves took about 36 s (HTTP API about 14 s, triggers a few
seconds, the prune with 6 serial `DeleteFunction` calls about 1 s each, the final observation about 9 s). Two parts of it now use the pool of the run
(`Input.Concurrency`) and the limiter clients:

- **The prune (X9)** runs in the pool: first the decision of every function (version list, aliases only if there is something to delete, baseline), then every
  delete of every function, at most `Concurrency` calls in flight (`prune.PruneN`). X9 writes no ledger step, so it is not a lane and no contract-15 rule orders its
  deletes; the decision of a function is complete before its first delete, so what is deleted is what the serial pass deletes (a refused delete stays, a NotFound is
  success, a canceled context sends nothing more). `Concurrency` 1 is the serial pass of before. The deletes patch the read cache as before (under its lock).
- **The observations** (the plan's, the final one and every re-observation of the stability wait) read up to `Concurrency` functions at once (`observe.ObserveWith`;
  with `Concurrency` 1 the old default of 4), all through the limiter clients. The waits of the final observation (a function still Pending, provisioned
  concurrency IN_PROGRESS) are unchanged and are not parallel work.

Not parallelized, on purpose: `RECONCILE_HTTP_API` (see the proposal in the review notes: it needs a contract-15 change), `SYNC_TRIGGERS` and `DELETE_FUNCTION` steps
(lane steps with ledger rows: not asked and not in the evidence).

Calls of the scenario of the real smoke (profile test `TestTailProfile`: 4 functions, code and memory change on each, tags and an SQS trigger on one, an HTTP API with a
route per function, 6 versions to prune; the fake Lambda counts what reaches AWS after the read cache), by call site:

| Call site | Calls | Class | Why it stays |
|---|---|---|---|
| plan observation: `GetAlias` | 4 | control | decides the plan |
| the move (`alias.moveStart`): `GetAlias` | 4 | control | RevisionId of `UpdateAlias` and the drift check against the alias the plan saw |
| final observation: `GetAlias` | 4 | control | the final observation must be fresh (never the plan's) |
| plan observation: `ListVersionsByFunction` | 4 | control | shared with the publish step |
| prune: `ListVersionsByFunction` | 4 | control | list AFTER the publish; the close reuses it (patched by the deletes); it decides the deletes |
| plan observation: `GetProvisionedConcurrencyConfig`, `GetFunctionEventInvokeConfig` | 4 + 4 | control | read once per function; main removes them when they exist |
| prune: `ListAliases` | 3 | control | aliases protect versions; only for the functions with something to delete |
| triggers: `ListEventSourceMappings` (apply, remove stale) | 1 + 1 | control | the stale list decides a deletion |
| triggers: `ListEventSourceMappings` of the unqualified function (only the first deploy after the onboarding) | 1 | control | a mapping Serverless created can still be Enabled there next to the alias mapping; it is disabled (DEV-1390). Normal deploys never read it |
| `ListTags` | 1 | control | the tags permission check, once per deploy |
| writes: `UpdateFunctionCode`, `UpdateFunctionConfiguration`, `PublishVersion`, `UpdateAlias` | 4 each | control | the deploy |
| prune `DeleteFunction` | 6 | control | the deploy |
| `TagResource`, `UpdateEventSourceMapping` | 1 + 1 | control | the deploy |
| HTTP API permissions: `AddPermission` | 4 | control | first deploy of the routes (0 once the statements exist); not through the limiter in production (`httpapi.NewClient` has its own Lambda client) |
| `GetPolicy` (HTTP API permissions) | 4 | GetPolicy | read before each add |
| `GetFunction` | 57 | GetFunction | observations (function, published version, existence checks), settle polls, move, revision reads |

Total 63 control plane calls (15.75 per function; 28 are writes), 57 `GetFunction`, 4 `GetPolicy`: the real smoke made 61, 74 and 2. No call in the table is a
redundancy that can be removed without changing what the system reads or decides, so the 12.6 budget holds for the code-only profile (`TestRateLimitProfile`) and not for
this scenario. Candidates that would move the number, each one a decision and not a free cut: the move taking the plan's alias state instead of its own `GetAlias`
(-1 per function; a foreign move during the build would fail the `UpdateAlias` with a 412 instead of `ErrAliasDrift` before the write), and patching the version list
with the published version instead of listing after the publish (-1 per function; the prune would decide with a list read before the publish).

## Budgets of control-plane calls per function (owner's decision)

- **Steady state:** at most 14 per function (12.6 was parity with `main`; the 5-stage progressive plan of the strict stages needs 14). Pinned by `TestRateLimitProfile` (code-only profile: 10 in `direct`, 14 in the progressive plan, plus one `ListTags` per deploy) and 12.5 in the tail scenario without the `AddPermission` of the HTTP API.
- **First deploy of a service** (permissions of the HTTP API, tags, trigger mappings, versions to prune): at most 15.75 per function (63 calls for 4 functions: the 62 of the real smoke, 61 measured, 0 throttles, plus the one read of the unqualified function that only this deploy makes; DEV-1390). The steady-state budgets do not change. Pinned by `TestTailProfile`.
- Declined, because they change decisions: reading the alias of the plan in the move (a foreign move would fail as a 412 instead of `ErrAliasDrift`) and patching the cached version list at publish (the prune would decide with a list older than the publish). Reading again what decides a deletion is not negotiable.
