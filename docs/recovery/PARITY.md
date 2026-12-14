# Parity of the recoverable mode with draft-deploy `main` (M1-0)

Scope: capability parity between `origin/main` of draft-deploy (4d77f5f) and the
recoverable mode of `rd/integration-pilot` (09ef82c), plus the usage patterns of the
team. Docs only. Every claim cites code read on those two commits.

Conventions:

- "main" paths are on `origin/main`. "rec" paths are on the integration branch.
- "classic" is the deploy without `--state-table` and `--package-bucket`. It is
  what main does. The comparison against goldens of main ran green on 5ac7bb0 and was retired because nobody uses draft-deploy. The guards that remain
  (`internal/recovery/regression`: importers allowlist, default path without recovery,
  disabled config, `Exec` signature) pin that the no-flags path does not reach the recovery code. Only the recoverable mode can differ.
- Status: COVERED, DIFFERS (behaves differently, described), GAP (lost or refused),
  NEEDS_NICO (changed or lost without a product decision on record).
- Tasks: M1-1 parallel functions, M1-2 strategies, M1-3 `--function`, M1-4 timing tests,
  M1-5 full run, M1-6 pilot, M1-7 runbook.
- Not verifiable here: backend-ci (`deploy.yml`, `setup_deploy.yml`, C1/C3 scripts) is
  not in these repos. Which flags it passes to `draft-deploy deploy` is unknown.

How the recoverable mode is entered: `cmd/commands/deploy/deploy.go:88-95` wires the hook;
it is on only when both a state table and a package bucket resolve
(`internal/actions/deploy/deploy.go:131,211`). In that mode `prepare` builds and
uploads the package (`cmd/commands/deploy/recovery.go:37`) and `deploy` applies it
through the ledger (`internal/actions/deploy/recovery.go:127`).

## 1. Regressions of #81 versus main

| # | Regression | Evidence | Severity | Task |
|---|---|---|---|---|
| R1 | Functions run strictly one after another. Main runs min(NumCPU, N) at once. | rec `internal/recovery/run/exec.go:128` (one `for` over `plan.Steps`); engine holds a mutex for the whole step (`engine/engine.go:328`); no goroutine in `run/` except the lease renewer. Main `actions/deploy/deploy.go:354-386`. `--parallel` is accepted and ignored (rec `deploy.go:445` is reached only by the classic path). | High | M1-1 |
| R2 | With the default policy each function pays 10% (3 min), 50% (3 min), 100% bake (3 min) in series: about 9 min times N. Main pays that once per batch of parallel functions. | rec `steps/alias/rollout.go:71-87`; `deployer/bluegreen.go:18-26,49-62` | High | M1-1, M1-2 |
| R3 | `--function` is refused in recoverable mode. Message: `--function cannot be combined with the recoverable mode: the package holds the whole service` | rec `actions/deploy/recovery.go:128-129`; test `TestRecoveryRefusesFunction` | High | M1-3 |
| R4 | Unknown event types (`http` REST, `sns`, `s3`, ...) are refused at the SYNC_TRIGGERS step, after the aliases already moved. Main skips them with a log line. The failure then rolls back every moved function after the full rollout windows. | rec `steps/triggers/triggers.go:263,306-308`; no plan-time check (`run/plan.go:340-354`). Main `deployer/events.go:114` | Medium | M1-1 (validate at plan time) |
| R5 | FIXED. The HTTP API preflight (domain exists, mapping key free) ran only inside RECONCILE_HTTP_API, after the role and the functions. `actions/deploy/deploy.go` now runs it before the recoverable hook, as the default deploy does, and the step still runs it again (the world can change in between). A taken key fails before the first write. | `actions/deploy/deploy.go` (`httpapi.Preflight` before `Recovery.exec`); `TestTakenMappingKeyFailsTheRecoverableDeployBeforeTheFirstWrite`, `TestTakenMappingKeyFailsTheDefaultDeployBeforeTheFirstWrite` | Medium | done |
| R6 | `--rollout <typo>` silently runs the slowest path (gradual). Main rejects an unsupported strategy. | rec: no validation in `steps/alias`, `run/session.go:67`; main `deployer/bluegreen.go:299-301` | Low | M1-2 |
| R7 | `--source` is accepted and ignored: an invalid value is no longer rejected and the summary line is gone. `--parallel` likewise. | rec has no `ParseDeploySource` call outside `function.go:76` (classic path) | Low | M1-2 |
| R8 | A service+stage is one lease. A second deploy of the same service+stage gets BUSY (exit 5) for the whole duration of the first. Main only fails in the rollout window (`alias ... has split traffic`). Dev pushes use a per-run concurrency group, so two merges can overlap. | rec `run/session.go:719`, `run/result.go:19-47`; api `deploy_services.yml` concurrency `deploy-dev-<run_id>` | Medium | NEEDS_NICO (N3) |
| R9 | The recoverable mode runs only in CI (`GITHUB_RUN_ID`, `GITHUB_RUN_ATTEMPT`, `GITHUB_SHA` required). A developer deploying from a laptop must use the classic path. | rec `actions/deploy/recovery.go:226-250`; `TestRecoveryRefusesOutsideCI` | Low | none (by design) |
| R10 | `prepare` compiles every function (hard-coded 4 at a time) and the package covers the whole service. A one-function change rebuilds N functions. | rec `actions/prepare/prepare.go:178,221` | Medium (cost grows with N) | M1-1/M1-3 |
| R11 | A function whose code and config did not change is NOOP: no new version, no rollout. Main publishes a version for every function on every deploy. A manual "redeploy" of the same ref now does nothing for unchanged functions. | rec `planner/classify.go:356` | Low, but a semantic change | NEEDS_NICO (N2) |
| R12 | Functions that left `service.pkl` are DELETED (after validation). Main never deletes a function. | rec `planner/classify.go:242-247,454`; main `actions/plan/plan.go:80` ("Lambda deletion is not proposed") | High if unintended | NEEDS_NICO (N1) |
| R13 | AWS that differs from the baseline (drift, e.g. a console edit) BLOCKS the deploy until `adopt` or `--adopt-drift --reason`. Main overwrites. | rec `run/session.go:560-575` | Medium | NEEDS_NICO (N4) |
| R14 | IAM permission removals are refused unless the deploy is a separate `--allow-iam-removal --reason` deploy. Main replaces the policy documents. | rec `steps/iam/iam.go` doc, `TestADeployOnlyAddsPermissions` | Medium | NEEDS_NICO (N5) |

## 2. Capability matrix

Main lines are `origin/main`. Rec lines are the integration branch.

| # | Capability | Main behavior | Recoverable mode today | Status | Test that proves it | Action |
|---|---|---|---|---|---|---|
| C1 | `--service-dir` / `--service-name`, mutually exclusive, one required | `cmd/commands/deploy/deploy.go:43-44,61-62`; `actions/deploy/resolve.go:21-44` (name search from git root, ambiguity error) | same code, runs before the hook (`deploy.go:148`) | COVERED | `TestNoFlagsExecMatchesMain` (default path); none specific to the hook | none |
| C2 | `-w/--working-dir` | `cmd/commands/root.go:23`, `common/common.go:13` | `root.go` keeps it; `run()` calls `common.ChDir` (`cmd/commands/deploy/deploy.go:76`) | COVERED | none | none |
| C3 | `--stage` (default dev; feature, dev, prod) | `deploy.go:46`; passed to pkl env and `FunctionAWSName` (`config/service.go:152`) | same; no stage gate in the mode (grep: no `IsProd`) | COVERED | none | none |
| C4 | `--profile` | `deploy.go:47`; `pkg/aws/config.go:15` | same (`deps.LoadAWSConfig`, `deploy.go:153`) | COVERED | `TestHalfConfiguredRecoveryFailsBeforeAnyAWSCall` (flags layer) | none |
| C5 | `--function <key>` | `selectFunctions` `deploy.go:340-352`; one function, no goroutine. Rejected if the service has HTTP API routes (`deploy.go:126-128`) | refused: `--function cannot be combined with the recoverable mode: the package holds the whole service` (`actions/deploy/recovery.go:128`) | GAP | `TestRecoveryRefusesFunction` pins the refusal | M1-3 |
| C6 | `--function` on a service with HTTP API routes | rejected on main too: `--function cannot be combined with HTTP API routes; deploy the service to reconcile the complete API` | same refusal, earlier (`actions/deploy/deploy.go:208`) | COVERED (same limit) | none | M1-3 must keep it |
| C7 | Parallel function deploy, `--parallel`, default min(NumCPU, N) | `actions/deploy/deploy.go:354-386` (semaphore + WaitGroup; single function skips the pool) | serial; flag ignored | GAP | none (no test of wall clock) | M1-1, M1-4 |
| C8 | `--dry-run` | `dryrun.go:10-51`, returns before any write (`deploy.go:96-98`) | same: returns at `actions/deploy/deploy.go:178-180`, before the hook. Does not show ledger, drift, lock or the recoverable plan. | COVERED (config print only) | none | none; see GAP-P1 for a plan preview |
| C9 | `plan` command (read-only compare, exit 0/2/1, `--json`, `--otel-config`) | `cmd/commands/plan/plan.go`, `actions/plan/plan.go:42`, `docs/plan.md` | files unchanged on the branch (not in the diff). Compares PKL with AWS, not with the baseline. | COVERED (unchanged) | existing plan tests | none |
| C10 | Role compatibility check (role change blocked, split alias blocked) | `deploy.go:105-117`; `deployer/role_compatibility.go:41` | same code before the hook (`actions/deploy/deploy.go:187-199`) | COVERED | `TestNoFlagsExecMatchesMain` (golden `role-*`) | none |
| C11 | Execution role from `resources.role` (ensure role, trust, policies) | `resources.EnsureRole` `deploy.go:136-147`; `resources/iam.go:41` | ENSURE_IAM step; add-only rule | DIFFERS (removals refused, R14) | `TestEnsureIAMCreatesTheRoleAsARecordedStep`, `TestADeployOnlyAddsPermissions` (`steps/iam`) | NEEDS_NICO N5 |
| C12 | SSM refs `ssm:<name>` in env, batched by 10, decrypted | `pkg/aws/ssm.go:26-71`; called for the selected functions only (`deploy.go:151`) | resolved in memory for every function of the manifest (`run/session.go:620-640`; `recovery.go:198`); the manifest keeps the raw ref | COVERED (all functions, not only selected) | `TestSSMReferencesAreResolvedInMemoryOnly` (`run/run_test.go`) | none |
| C13 | App config (`config/app/app.pkl` into `.app-config.yaml` and `embed/`) | `pkg/build/prebuild.go:16`; `deploy.go:157` | done by `prepare` (`actions/prepare/prepare.go:143`) | COVERED | none | none |
| C14 | Build (`go build`, tags, arch, zip) | `pkg/build/build.go:36-76`; one per function inside `deployFunction` | `prepare`, 4 at a time, `-trimpath -buildvcs=false`, normalized zip, content-addressed package | DIFFERS (all functions, reproducible, fixed concurrency 4, R10) | `TestAFirstRunCompiles`, `TestARerunUsesTheExistingPackageAndNeverCompiles` | M1-3 (build only the selected function) |
| C15 | Build tags and architecture (arm64 default, x86_64) | `deployer/deployer.go:84-90`; `config/service.go:192` | same resolver, in the manifest (`prepare.go:310-359`) | COVERED | classify tests (`planner`), none end to end | none |
| C16 | Create function (runtime, handler `bootstrap`, role, code, env, VPC, layers, tags, wait Active) | `deployer.go:166-215` | CREATE_FUNCTION step, strict verifier | COVERED | `TestExecuteCreateFunction` (`run/exec_test.go`), `TestResumeResolvesCreateFunctionWithTheStrictVerifier` | none |
| C17 | Update code, wait ready, update config (timeout, memory, role, env, VPC, layers) | `deployer.go:217-302` | UPDATE_CODE / UPDATE_PUBLISHED_CONFIG / PUBLISH_VERSION with RevisionId | COVERED | `TestPreserveKeepsLayersAndEnvironmentWhenOtherFieldsChange` (`steps/lambda/review_test.go`) | none |
| C18 | Env/VPC/layers can only be set, never cleared (guards `len>0`) | `deployer.go:284-297` | same (manifest sets layers/env only when non empty, `prepare.go:332-345`) | COVERED | none | none |
| C19 | Reserved concurrency set; removed when not declared on an existing function | `deployer.go:100-110` | UPDATE_UNPUBLISHED_FIELD (reserved); `remove` in the manifest when undeclared (`prepare.go:329`) | COVERED | `TestReservedConcurrencyIsAppliedAndVerified` (`steps/runtime`) | none |
| C20 | Provisioned concurrency: forces a direct flip, waits READY up to 15 min | `bluegreen.go:364-383`; `provisioned.go:16` | direct for functions that declare it (`run/plan.go:144-150`); close waits up to 15 min | COVERED | `TestExecuteProvisionedConcurrencyFlipsDirectlyThenAppliesTheField`, `TestPlanUsesPerFunctionHealthAndDirectForProvisioned` | none |
| C21 | Async destinations (onSuccess/onFailure) | `deployer.go:364-386` | asyncInvoke field on the alias | COVERED | `TestAsyncInvokeIsAppliedToTheAliasAndVerified`, `TestAsyncInvokeRemoval` | none |
| C22 | Tags (set changed, remove non `aws:`) | `deployer.go:313-362` | tags field | COVERED | `TestTagsAreAppliedAndRemovedAndVerified` | none |
| C23 | Alias `live` (platform default): publish version, preflight, move, triggers bind to the alias | `deployer.go:611-651`; `bluegreen.go:290-446` | PUBLISH_VERSION, PREFLIGHT, UPDATE_ALIAS, VALIDATE_STAGE | COVERED | `TestUpdateAliasSequenceMatchesControllerRollout` | none |
| C24 | Rollout `gradual` (default): steps 10,50,100; 3 min interval; 3 min bake; 2 min window; 1 min metrics delay; error threshold 0.75%; min 50 invocations | `bluegreen.go:18-26,49-62,401-446`; `actions/deploy/deploy.go:311-316` | same constants via `deployer.DefaultRolloutConfig`; bake is one 3 min window | COVERED for semantics; DIFFERS in time (serial, R1/R2) | `TestHealthyGradualRolloutWaitsAndChecksLikeBlueGreen` (`steps/alias/more_test.go`) | M1-1, M1-2 |
| C25 | Rollout `direct`: preflight, flip 100%, 3 alias pings, rollback on failure | `bluegreen.go:359-361,448-468` | `steps/alias/rollout.go:60` | COVERED | `TestDirectStrategyWithAnExistingAliasEndsWithServiceValidation` | M1-2 (make it the dev default) |
| C26 | Rollout `canary` | accepted as a name; falls into the gradual loop (no separate code, `bluegreen.go:299,401`) | refused with a message that names `gradual` (the strategy was retired, see STRATEGIES.md); the classic path above is unchanged | DIFFERS (refused, DEV-938) | `TestParseStrategyRefusesTheRetiredCanary`, `TestResolveErrors` | a service that sets `canary` moves to `gradual` before it uses the recoverable mode |
| C27 | Rollout flags `--rollout`, `--rollout-steps`, `-step-seconds`, `-bake-seconds`, `-error-threshold`, `-min-invocations`, `-evaluation-seconds`, `-metrics-delay-seconds` with validation | `deploy.go:221-306` | same `buildRolloutPolicy` (`actions/deploy/deploy.go:200`) feeds `run.Input.Rollout`; strategy value not validated (R6) | DIFFERS (typo in `--rollout` not rejected) | `TestExecCoversEveryGoldenScenario` covers classic only | M1-2 |
| C28 | Low traffic (blue < min invocations): judged by healthcheck, no healthcheck means refused | `bluegreen.go:311-321` | same rule | COVERED | `TestChaos_CH06_3_LowTrafficIsValidatedByTheHealthcheckBeforeAnyTraffic`, `TestLowTrafficWithoutHealthcheckIsRejectedBeforePublishing` | none |
| C29 | Healthcheck per handler: HTTP always supported; framev2 engine or decorator any trigger; otherwise SQS-only functions; SNS and other triggers need a marker or `allowUnsafeDeploy` | `actions/deploy/function.go:72-90,153-183,200-237` | `functionHealth` recomputes it exactly (`actions/deploy/recovery.go:315-327`) | COVERED | `TestServiceHealthIsTheDeploysCalculation` | none |
| C30 | Health payload per framework: `{}` plus ClientContext `isHealth`; framev2 HTTP gets `GET /.health` v1 (`http`) or v2 (`httpApi`) | `bluegreen.go:593-625` | same constants repeated in `steps/alias/health.go` | COVERED (copy, kept by hand) | `TestNonJSONResponseWithRequiredHTTPStatusFails`, `TestMoveAliasRequiresPassedHealthcheckForThatVersion` | none |
| C31 | `allowUnsafeDeploy` and "gradual requires a healthcheck" | `function.go:83-89,153-158` | same via `validateHealthPolicy` | COVERED | none direct | none |
| C32 | Event sources SQS (batch, window, response type, max concurrency), Kinesis, EventBridge rule, schedule (+input), stale ESM/rule removal | `deployer/events.go:46-131,133-497` | SYNC_TRIGGERS apply plus RemoveStale after validation; list paging fixed | DIFFERS (stale removal after validation; order by type) | `TestParityWithSyncEvents`, `TestParityStaleRuleRemovalOrder`, `TestParityUpdateOfExistingMappingsAndDefaults`, `TestKinesisIsCreatedUpdatedAndVerified` (`steps/triggers`) | none |
| C33 | SNS trigger | not implemented: unknown type skipped, logged (`events.go:114`) | refused as unknown type (`triggers.go:306-308`) | GAP (R4) | `TestAnUnknownEventTypeIsRefusedBeforeAnyMutation` pins the refusal | M1-1: either skip like main or validate at plan time. NEEDS_NICO N6 |
| C34 | REST `http` event | skipped in sync; counts as HTTP for the healthcheck (`function.go:239-249`) | refused as unknown (only `httpApi` is skipped, `triggers.go:263`) | GAP (R4) | `TestHTTPEventsAreSkippedAndAloneDoNothing` covers `httpApi` only | M1-1, NEEDS_NICO N6 |
| C35 | HTTP API reconcile (compile routes, preflight, reimport, deployment, promote `$default`, domain mapping, permissions), not promoted if a function fails | `actions/deploy/deploy.go:122-135,165-185`; `httpapi/reconcile.go:31-70` | RECONCILE_HTTP_API step after all function steps; RestoreStage on rollback | DIFFERS (preflight late, R5; rollback restores the stage) | `TestPlanReconcilesTheHTTPAPIAfterTheFunctionSteps` (`run/exec_test.go`), `TestRestoreStageGoesBackWithOneCallAndIsIdempotent` | M1-1 |
| C36 | Log retention (`logRetentionDays` service or function), after deploy, missing group skipped, failure only warns | `deployer/loggroup.go:31-59`; `docs/log-retention.md` | `applyLogRetention` after the last step, before the close (`run/exec_close.go:28,264-296`); `deployer.SetLogRetention` shares the call | COVERED | `TestExecuteAppliesLogRetentionAfterASuccessfulDeploy`, `...SkipsAMissingGroup`, `...FailureIsAWarningNotAFailure` (`run/exec_logretention_test.go`) | none |
| C37 | Prune old versions, `--keep-versions` (default 5, 0 disables), never alias or weighted versions | `deployer.go:135-142,396-505` | X9 prune before the close; also protects the baseline version | COVERED (stricter) | `TestExecutePrunesOldVersionsAndKeepsBaselineAndAliasVersions`, `TestExecuteDoesNotPruneWhenKeepVersionsIsZero` (`run/exec_close_test.go`) | none |
| C38 | Throttling backoff (1 to 5 s with jitter; alias update retry x3) | `deployer.go:585-609`; `deployer/alias_retry.go` | engine retry with backoff; Lambda client built with 1 attempt (`recovery.go:351`) | COVERED for serial | `TestProductionClientsSplitTheSingleAttemptMutatorFromTheRetryingReader` | M1-1 (rate under concurrency) |
| C39 | Tags on create/update from `tags` | `deployer.go:199-201,241` | tags field in the manifest | COVERED | see C22 | none |
| C40 | Function delete | none (plan only warns `lambda-delete-unverified`) | DELETE_FUNCTION after VALIDATE_SERVICE, only names under `<service>-<stage>-` | DIFFERS (new behavior, R12) | `TestChaos_CH10_1_DeathAfterTheDeleteAppliedResumeConfirmsTheStep` and siblings | NEEDS_NICO N1 |
| C41 | Result summary per function (version, size, duration, config line) and exit code 1 on any failure | `actions/deploy/summary.go:11-100`; `cmd/commands/deploy/deploy.go:112-114` | one report line plus result file; exit codes 0..5 (`run/result.go:19-47`); `DRAFT_DEPLOY_RESULT_FILE` JSON for backend-ci C3 | DIFFERS (richer; no per-function table) | `TestExitErrorNeverCarriesCodeZero`, `exit_codes_test.go` | M1-1 should print a per-function summary |
| C42 | Slack / Datadog event emission | none in draft-deploy main (grep: no match). Slack, DORA events, release manifest and snapshot are workflow steps in api and backend-ci. | OTel spans and events with Datadog-compatible error convention (`telemetry/errors.go`); trace id in the result file | COVERED (CI side unchanged; draft-deploy adds telemetry) | `telemetry` tests | N7 for the release-snapshot overlap |
| C43 | Stage `$LATEST` handling | not mentioned in main | warns on `$LATEST` triggers; blocks rollback close if a trigger is on `$LATEST` | DIFFERS (new safety) | `TestAppliedCodeUpdateBlocksWhenATriggerPointsAtLatest` | none |
| C44 | Partial failure: other functions keep going | functions are independent; HTTP API is not promoted if any failed (`deploy.go:176-178`); exit 1 | one failed step after any alias moved restores every moved function in reverse order, then ROLLED_BACK / BLOCKED / FAILED | DIFFERS (service is atomic by design) | `TestExecuteRestoresEveryMovedAliasInReverseOrderEvenIfOneFails`, `TestFailedStepClosesRolledBackUnlessItTouchedTrafficTheAPIOrTriggers` | M1-1 |
| C45 | Idempotent re-run, resume, rollback, adopt, cancel, takeover, status | none | new commands (ledger) | COVERED (new, additive) | chaos suite (`run/chaos_*_test.go`) | M1-5 |
| C46 | Exit codes of `plan` (0, 2, 1) | `docs/plan.md` | unchanged | COVERED | existing | none |

## 2b. Scope of `--function` on main (what unselected functions see)

Read on `origin/main`. "Selected" is the one key given; "unselected" is every other
function of the service.

| Aspect | Selected function | Unselected functions | Evidence |
|---|---|---|---|
| Functions processed | Full deploy flow (build, update, publish, alias, events, retention, prune) | Not read, not built, not touched in AWS | `selectFunctions` returns one key (`actions/deploy/deploy.go:339-352`); every later loop iterates `funcs` |
| Delete | n/a | Never deleted: main has no function delete at all (also without `--function`) | `actions/plan/plan.go:80` |
| Unknown key | Error `function "<k>" not found in service config (available: [...])` | n/a | `deploy.go:347-349` |
| Role compatibility check | Checked | Not checked | `deploy.go:105-117` |
| Service-level IAM role (`resources.role`) | Ensured (service-wide, not per function) | Same role is created or updated; it is shared | `deploy.go:136-147` |
| SSM refs | Service env plus the selected function env | Not resolved | `config/service.go:159-171`, `deploy.go:151` |
| App config | Service-wide local files (`.app-config.yaml`, every `bootstrap.go` embed dir) | Written too (local files only, no AWS) | `pkg/build/prebuild.go:16-65` |
| Event sources (SQS, Kinesis, rules, schedule) | Synced; stale ESMs and stale EventBridge rules of THIS function are removed (queries are scoped to `<fn>:<alias>` and its policy) | Untouched, including their stale triggers | `deployer/events.go:46-131,361,470` |
| HTTP API | If the service declares ANY route (any function), `--function` is rejected: `--function cannot be combined with HTTP API routes; deploy the service to reconcile the complete API`. The check is service-wide, not per selected function. | Same | `deploy.go:122-128` (`httpapi.Compile` covers all functions, `httpapi/desired.go:38-`) |
| HTTP API with `service.httpApi` set but zero routes | `hasHTTPAPI` is true (`deploy.go:165`), so a reconcile runs after the one function. Edge case, not exercised here. | n/a | `deploy.go:165-185` |
| Log retention | Set for the selected function | Not set | `deployer.go:131-133`; `docs/log-retention.md` ("Single function deploys set it too") |
| Version prune | Selected function only | Not pruned | `deployer.go:135-142` |
| Tags, concurrency, destinations | Applied to the selected function | Not applied | `deployer.go:100-110,241,364` |
| Summary and exit code | Lists and counts only the selected function | Not listed | `summary.go:11`, `deploy.go:192-194` |
| Baselines / state | None exist in main | None | no state store in main |
| `plan` command | Has no `--function`; always compares every function | n/a | `cmd/commands/plan/plan.go:31-36` |

Consequence for M1-3: main's semantics are "touch exactly one function and its own
triggers; never delete; never touch the API". In recoverable mode the package, the
baseline and the generation are whole-service: `prepare` builds all functions
(`prepare.go:178`), a plan built from the whole manifest would classify unselected
functions (NOOP, CHANGE or DELETE) and drift detection reads the whole baseline. A
`--function` run therefore needs (a) a plan restricted to the selected key, (b) no
DELETE and no RemoveStale for other functions, (c) the baseline rewritten with only the
selected function updated and the rest carried over, (d) the same service-wide HTTP API
rejection.

Gaps that are not a main capability but matter for the pilot:

- GAP-P1: no way to preview the recoverable plan (classification, drift, lock state)
  without taking the lease. `--dry-run` prints config only. Proposal: `status` or `plan`
  option in M1-7, not blocking.

## 2d. Rollout defaults (difference from main)

In recoverable mode, prod defaults to the progressive plan (the one-step canary was retired). It rolls out 5, 20, 50, 75 and 100 percent with a 45 s hold per stage, a healthcheck of the new version and a cumulative error judgment. It rolls back on any error until 50 cumulative invocations are in complete buckets, and after that only if the rate exceeds 0.75% and is more than double the old version's rate over the same range. No data is never a failure. Dev and feature default to direct with a 60 s watch and a ping every 20 s. `direct` is refused on prod and every strict stage whether it comes from `--rollout` or from `service.pkl`; the direct watch accepts any value of 0 or more (0 disables it) within the dev limits (each wait up to 60 s, 240 s of checks in total; the 5-stage plan of prod fits). Parity with main's rollout is intentionally not kept for these defaults. The classic path is unchanged.

## 2c. Throttling that stays BLOCKED (difference from main)

Main has no operation record: a throttled call that exhausts the SDK retries fails the job and leaves AWS as it is. The recoverable mode closes an exhausted throttle as a definite rejection, with three exceptions.

Most throttling is harmless. A call that AWS keeps refusing with 429 after the retries and the 3 minute waiting cap ran out is treated as a definite rejection: nothing was applied, so the operation closes FAILED when no alias moved, or ROLLED_BACK when some did. Three steps are the exception: ENSURE_IAM (the execution role and its policies), RECONCILE_HTTP_API (the API definition, permissions and the stage promotion) and SYNC_TRIGGERS (event source mappings, EventBridge rules and targets). Each makes several calls in a row, so a throttle that exhausts the retries in the middle can leave part of the step applied (for example the role created with one of its policies, the API definition reimported but the stage not promoted, or the queue mapping created but the schedule target missing). That is a real partial state, not a clean rejection, so the operation ends BLOCKED with reason AWS_ERROR and the service stays reserved. `status` shows the cause: for ENSURE_IAM and RECONCILE_HTTP_API a line "step N failure: throttle: ..." under the failed step, and for SYNC_TRIGGERS a "lane failure <function>: throttle: ..." line (also `failureCause` and `laneFailures` in `status --json`). The way out depends on how far the release got. ENSURE_IAM runs before any function is touched, so `resume` runs it again (every call is idempotent) and finishes the release as SUCCEEDED with the same AWS state as an uninterrupted deploy. RECONCILE_HTTP_API and SYNC_TRIGGERS run after the aliases moved; the run already restored them to the previous version, and `resume` refuses that state on purpose (it would otherwise read the restore as a finished rollout), so run `rollback` (or `adopt` if the current state is the one to keep).

## 3. Usage patterns (api repo, last 2 months)

Measured facts: 1015 manual redeploys (about 16/day, 23 people, 994 to dev, 946 from a
branch); 888 by one service, 108 by groups, 15 all; 1339 dev deploys from merge (median
14 min, p90 29, 25% fail); 86 prod releases (median 23 min); manual redeploy median 6
min, p90 13. Workflows read with `git show origin/main:.github/workflows/...`.

Mechanics of the workflows (verified):

- `deploy_manual_all.yml`: inputs stage, version (git ref), service (`all` or empty uses
  groups), groups, `cli_dry_run` (exported as `DRAFT_DEPLOY_DRY_RUN` via `extra_envs`),
  `force_deploy` (skips `deploy.skip.<stage>`), `deploy_freeze_bypass`. Matrix over the
  resolved services, `max-parallel: 30`, `fail-fast: false`, `timeout_minutes: 30`.
  Concurrency group `manual-deploy-<stage>-<version>-<service>-<groups>` with
  `cancel-in-progress: true`. There is no input for a single function.
- `deploy_services.yml`: push to `main` deploys to dev with change detection
  (`change_detection: true`, global triggers list); tag `v*` deploys to prod. Same
  matrix settings. Concurrency: `deploy-prod` for tags, `deploy-dev-<run_id>` for main
  (unique per run, so dev runs may overlap). Optional release manifest and snapshot when
  `LAMBDA_ROLLBACK_DEV/PROD` are set.
- `release.yml`: manual, checks releasable commits, freeze, migrations, creates the `v*`
  tag only. The tag push triggers the prod deploy workflow.

| Pattern | Today | Recoverable mode today | Gap | Task |
|---|---|---|---|---|
| One service (888 manual; most frequent) | `service=<name>`; one matrix job; classic deploy of all its functions in parallel; median 6 min | works: prepare + apply; serial functions; with gradual 9 min times N; NOOP functions skipped | R1, R2 (time). R11: unchanged functions do nothing. R8 if a second deploy of the same service starts. | M1-1, M1-2 |
| Group of services (108) | `groups=a b` (OR); one job per service | each job takes its own service lease; independent | none beyond the one-service pattern | M1-1, M1-2 |
| All services (15) | `service=all`; up to 30 parallel jobs | same, per-service leases; DynamoDB and S3 load times 30 not measured | load of the state table and bucket at 30 jobs unmeasured | M1-4, M1-6 |
| `--function` (one lambda) | exists in main; not exposed by `deploy_manual_all.yml`; used from the CLI | refused (R3) | GAP; if backend-ci passes it somewhere we cannot see, it breaks. HTTP services are rejected on main too (C6) | M1-3 |
| Release of N services in parallel (86 prod, median 23 min) | tag push; matrix `max-parallel: 30`, `fail-fast: false`; one failure does not stop the others; group `deploy-prod` queued | works per service; a failing service closes ROLLED_BACK (exit 3) and does not stop siblings. 9 min times N per service is the risk | R1, R2; prod needs `canary` with one shared window (M1-2) | M1-1, M1-2 |
| Push to main to dev with change detection (1339; median 14 min, 25% fail) | only changed services enter the matrix | works; change detection is CI side. Overlapping merges to the same service get BUSY (exit 5) | R8; also a stale package after another deploy: `prepare` runs in the same job so low risk | N3 |
| Manual redeploy of a branch to dev (946) | version = branch; builds that branch | works (`prepare` builds the checked out ref; `GITHUB_SHA` is the commit). `cancel-in-progress: true` can kill a run mid-way: the lease stays up to 5 min, then `resume` or takeover | cancel mid-run recovery needs a runbook step; re-run of the same request id resumes | N3, M1-7 |
| Dry run (`cli_dry_run`) | `DRAFT_DEPLOY_DRY_RUN=true`; prints resolved config, no AWS write | works: the dry run returns before the hook | does not show the recoverable plan or drift (GAP-P1) | none |
| Forced redeploy of same code | publishes a new version each time | NOOP for unchanged functions | R11 | N2 |
| Prod release rollback | CI release manifest/snapshot (vars `LAMBDA_ROLLBACK_*`) | ledger rollback, baseline | two rollback mechanisms may coexist | N7 |

## 4. NEEDS_NICO items

| # | Item | Why it needs a decision | Recommendation |
|---|---|---|---|
| N1 | Deleting functions that left `service.pkl` (R12, C40) | Main never deletes. A removed key now deletes a live function after validation (irreversible). | Keep, but only when the function is in the last baseline (owned) and name has the service prefix; show deletes in the plan; require a flag in prod. |
| N2 | NOOP for unchanged functions on manual redeploy (R11) | "Redeploy" no longer publishes a version or runs a healthcheck for unchanged functions. | Keep NOOP (it is what makes redeploys fast) and add `--force` semantics later if the team asks. Tell the team. |
| N3 | BUSY policy: overlapping deploys of one service+stage (R8), and `cancel-in-progress` | A busy service fails the second job for up to the whole first deploy. | Dev: wait and retry (bounded, e.g. up to 5 min) before failing; prod: fail. Document cancel recovery. |
| N4 | Drift blocks the deploy (R13) | Console edits used to be overwritten silently. | Keep (it is the mode's purpose); dev may default to `--adopt-drift` with a recorded reason. |
| N5 | IAM removals need a separate deploy (R14) | Changes how a policy cleanup ships. | Keep; confirm the CI passes `--allow-iam-removal` through a visible input. |
| N6 | Event types SNS, REST `http` and others: refuse or skip (C33, C34) | Main skips; the mode refuses, late. | Match main: skip with a warning for non-managed types, refuse only types that are managed and malformed. Validate at plan time, before any change. |
| N7 | Coexistence with CI release manifest/snapshot (`LAMBDA_ROLLBACK_*`) | Two rollback sources of truth. backend-ci is not visible here. | Check backend-ci before M1-6; keep CI snapshot until the ledger covers prod. |

## 5. Verification notes

- `git fetch` was run in `rd-integration-pilot` as instructed and also once in the main
  `api` checkout (updates remote-tracking refs only; no file or branch changed).
- Test names above were found by grep on the branch; none was run for this task except
  the docs package (see the commit).
- Dry-run, `--working-dir`, stage handling and `--source` have no test that targets the
  recoverable path; no test pins them for the classic path either since the goldens were retired. The comparison against goldens of main ran green on 5ac7bb0 and was retired because nobody uses draft-deploy.
