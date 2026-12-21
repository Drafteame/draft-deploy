# Recoverable deploys: contracts (K0)

Source of truth: the SPEC (`recoverable-deploys-mvp/SPEC.html`, sections #guarda and #campos). Where the SPEC and
`docs/draft-deploy-recovery-mvp.md` disagree, the SPEC wins. Task K0 owns this file and the shared types; the
other tasks consume them and ask K0 for changes instead of redefining anything.

## Opt-in (safety)

The recoverable mode runs only when BOTH are configured:

| Setting | Flag | Env |
|---|---|---|
| State table | `--state-table` | `DRAFT_DEPLOY_STATE_TABLE` |
| Package bucket | `--package-bucket` | `DRAFT_DEPLOY_PACKAGE_BUCKET` |

- Both are root persistent flags bound to `recovery.Flags`; a non-empty flag wins over the env var.
- `recovery.ResolveBucket` returns only the package bucket (flag wins over env) and never requires the state table: it is
  for commands that need just the bucket, such as `prepare`. Every other path uses `Resolve`.
- `recovery.Resolve` returns `ErrIncompleteConfig` if only one is set (half-configured fails loudly, never "off").
- `recovery.Activate(ctx, cfg, factory)` is the ONLY way to obtain DynamoDB and S3 clients. Disabled returns
  `(nil, nil)` and never calls the factory. G1 must call it at the top of `deploy`; when it returns nil the deploy
  continues exactly as before.
- `TestDeployWithoutStateTableIsUnchanged` has a limited, real scope: it checks `Resolve`/`Activate` (disabled, factory
  never called) and that the local flags of `deploy` are unchanged. It does NOT run `deploy.Exec` and does NOT compare
  output (K0 cannot touch `internal/actions/deploy`). See "Obligaciones de G1".
- Status of the wiring: `Resolve` (including the env vars `DRAFT_DEPLOY_STATE_TABLE` / `DRAFT_DEPLOY_PACKAGE_BUCKET`)
  is NOT wired in production until G1. Until then `--state-table` and `--package-bucket` are inert in `deploy` and
  `plan`. They show up in the inherited `--help` of every command; this is an accepted decision.

## Obligaciones de G1

1. Call `recovery.Resolve(recovery.Flags, os.Getenv)` and `recovery.Activate` at the start of `deploy.Exec`; when
   `Activate` returns nil the deploy must continue exactly as today.
2. Harden `TestDeployWithoutStateTableIsUnchanged`: inject a counting client factory into `deploy.Exec` (no DynamoDB or
   S3 client built when disabled). The golden comparison against main that ran for this (REG-1) was green on 5ac7bb0 and was
   retired; what guards it now is `TestNoFlagsExecCreatesNoRecoveryClients` and the half-configured, outside-CI and hook-takeover
   tests in `internal/actions/deploy/exec_seam_test.go`.
3. L4 obligation (`planner.CheckManifestGeneration`): before ANY effect (no AWS write, no row written), G1 calls
   `planner.CheckManifestGeneration(manifest, current)` with the `STATE.generation` it read. It then creates the OP with
   `baseGeneration=base` (`planner.ManifestBase`) and the condition `STATE.generation==current`. It stops with
   `*StalePackageError` unless `--reauthorize` was used (then `recovery.reauthorize` records who and why). The G1 test uses a
   `Manifest.BaseGeneration` that is not nil and goes through the real path; no path ignores the manifest (a nil base means
   "the current generation", an explicit 0 counts). A repeated `prepare` does not refresh `baseGeneration`: safe and deliberate (see "package base generation").

## Onboarding interrumpido

An onboarding that dies after reserving leaves STATE `BUSY` with `activeOperationId=op-0`, `generation=0` and NO `OP#op-0` row.
`status` and R1 show it as "onboarding interrumpido"; detection: `GetOp(activeOperationId)` returns `ErrNotFound` and
`generation=0`. R3 owns `TestResumeInterruptedOnboarding` (row CH-04.10 of Annex A of the PLAN): it takes the turn through R2,
re-runs what is re-executable, takes the snapshot again and `baseline.Put`s it as baseline 1 (contract-13: STATE has no
`baselineRef` yet, so there is nothing to "adopt"; the same content gives the same key and the Put is a no-op, other content gives
another key and the earlier object stays as a harmless orphan) and closes with the new fence. Precisely: step 2 of the onboarding (the reservation) already exists; what is re-executable is 3-4 (version/alias and
baseline); step 5 is the closing transaction that R3 does with the new fence. Who takes the turn is takeover (R2/R3); `status`
shows it (R6); R1 only refuses with a clear message.

## Obligaciones de G1/R3/R4 (accumulated)

- **L3:** treat a baseline without `Latest`, `VersionCodeSHA256` or the new `PublishedConfig` fields as NOT comparable in those
  fields (otherwise L1 filling them produces false drift).
- **L4 (G1):** see point 3 of "Obligaciones de G1" above.
- **Guards:** pass `lease.Guard` and the complete configuration `Baseline` to X3, and `lease.Guard` to X5 (`Steps.Guard`).
- **Steps that make more than one AWS call inside `Spec.Call` (`engine.GuardCall`):** the engine runs `Lease.Guard` once, right
  before `Call`; rule 5 wants a Guard right before every mutation. A step that waits and then mutates, or resends, calls
  `engine.Engine.GuardCall()` right before that mutation and returns its error from `Call` as it is: it has the meaning of the
  engine's own refusal (AWS was not called by this attempt, the step stays INTENT). Users: the UpdateAlias resend (X6) and
  `runtime.Steps.Guard` (set to `GuardCall` by the run and rollback kits; the plan, built before the Kit, reaches it through the
  session).
- **UpdateAlias resend (X6, `alias.updateAlias`):** a 412 (`PreconditionFailedException`) whose cause is only a new alias RevisionId
  (provisioned concurrency settling after a move changes it without touching the routing) is resent, at most 3 attempts in all,
  and only when the alias read again has exactly the version and weights `move()` read AND its RevisionId really changed;
  `Guard` runs before each resend. In every other case (someone else moved the alias, the alias already is where we want it,
  the RevisionId did not change, the read failed, the attempts ran out) the 412 is returned as it is and goes to Verify.
- **Close wait for provisioned concurrency (run and rollback):** moving an alias that has provisioned concurrency re-provisions it
  (IN_PROGRESS, about 3 minutes on AWS, T0 run 272be83e) and the RevisionIds of the alias and of both versions settle only when
  it is READY. Before the baseline of generation + 1 is written, the close waits for it: up to 90 reads 10 s apart (15 minutes,
  `runtime.DefaultPollTimeout`) and ONE more observation after it is READY, so the baseline carries the RevisionIds of after it.
  If it never gets there: a forward close (`run.observeFinal`) returns `FinalStateError` (BLOCKED `CHECK_FAILED`), whether or not
  the package asks for provisioned concurrency (before, a package without it closed SUCCEEDED with IN_PROGRESS and stale
  RevisionIds in the baseline); the rollback close (`recover.observeFinal`) fails with `errManual` (a person decides). The
  rollback close of the run (`closeWith` with direction ROLLBACK) runs the same `run.observeFinal` wait: it also waits for a PC
  that is IN_PROGRESS (up to 90 x 10 s) and observes again once it is READY. The only thing that is different is that, when the
  wait is exhausted, it does NOT fail: the `forward` flag governs only `FinalStateError`, so it closes with what AWS has at that
  moment. A function without provisioned concurrency never waits.
- **Wait before the provisioned concurrency Put or Delete (`runtime.Steps.ProvisionedConcurrency`):** the step reads the config of
  the alias first and, when it EXISTS and is IN_PROGRESS (right after the alias moved), waits until it is not, with the bounded
  poll of `awaitReady` (`PollTimeout`, default 15 min), and calls `Guard` right before the mutation that follows the wait. If it
  does not leave IN_PROGRESS in time the step fails with `ErrProvisionedTimeout` (class validation, closed FAILED: it rolls back).
  A missing or READY config costs one read and no sleep. A Put refused with "Alias with weights" is resent up to 3 times after
  the same wait and a `Guard` (the legacy deployer's rule, `internal/deployer/provisioned.go`). The legacy deployer does not wait
  before a Delete; the step does. AWS rejects a Put during IN_PROGRESS with 400 `InvalidParameterValueException` (changed or same value; measured, T0 parity run, scenario `provisioned_concurrency_put_during_in_progress` in `parity-runbook.md`), so this wait is necessary. A Delete during IN_PROGRESS is NOT measured.
  The wait cannot close the race (the alias move can start between its read and the Put), so a Put or Delete refused with an error
  of class validation (a 400 `InvalidParameterValueException` among them) is NEVER taken as a definitive rejection without reading the
  config again (`afterRefusal`): if it EXISTS and is IN_PROGRESS, the step waits for READY (same bounded poll, `PollTimeout`), calls
  `Guard` and resends, at most 3 attempts in all (the bound of the "Alias with weights" resend, which shares the loop); with the
  config still IN_PROGRESS after the last attempt the step fails with `ErrProvisionedTimeout` (closed FAILED, it rolls back). If the config is
  READY, FAILED or absent the error is a real validation error and is returned as before (class validation, no retry). If the re-read
  fails, that error is returned (the state is unknown, not rejected). The same rule applies to the Delete; **the Delete during
  IN_PROGRESS is unmeasured**, so this is a precaution for it, not a known behavior. The step's own handling runs inside `Spec.Call`,
  before the engine classifies the error, so the engine contract is unchanged.
  **Known limitation:** the resend for "Alias with weights" depends on the TEXT of the AWS error message
  (`weightedAliasConflict` in `steps/runtime/runtime.go`), exactly like the legacy deployer (`isWeightedAliasConflict`). If AWS
  changes that wording the resend stops triggering and the error falls into the generic validation rule above (read the config
  again; resend only if it is IN_PROGRESS, otherwise it is a real error and the step fails with that 400).
- **X6 baseline:** persist `BlueVersion` and the traffic class of X6's Baseline and NEVER recompute it once the alias moved.
- **Alias baseline persistence (contract-11):** `FunctionRow` (`OP#<id>#FUNCTION#<fn>`) carries the additive, omitempty fields
  `BlueVersion` (string) and `TrafficClass` (`model.TrafficClass`: `low` | `with_traffic`, same values as
  `telemetry.TrafficClass`; model defines its own type because telemetry imports model).
  - Semantics: written ONCE, BEFORE the first alias movement of that function, with a condition that they do not already exist
    (and under the lease fence); NEVER overwritten afterwards.
  - Writer: G1-B (from X6's `Baseline.BlueVersion` / `Baseline.Traffic`). Readers: R3/R4 (rollback from the persisted baseline,
    never recomputing it) and `status`. Read them with `FunctionRow.AliasBaseline()`.
  - Empty `BlueVersion` = the alias is new. Empty `TrafficClass` = not recorded. An unknown non-empty `TrafficClass` is treated
    as low traffic (`TrafficLow`).
  - Existing rows and baselines keep their shape (omitempty); an old row decodes as "new alias, not recorded".
- **Rollout (X6) is not resumable:** R3 resolves INTENT/UNKNOWN and continues with the rollback. R3 does NOT close
  PREFLIGHT/VALIDATE_STAGE/VALIDATE_SERVICE with a Verify (they are closed FAILED).
- **R4 pending steps (exception to "a pending step is closed only from X2's verify", decision of Nico):** a rollback closes a
  pending (INTENT/UNKNOWN) step FAILED WITHOUT reading AWS in these cases: PREFLIGHT / VALIDATE_* (they only read or invoke), and
  UPDATE_PUBLISHED_CONFIG, ENSURE_IAM and SYNC_SECRETS (they change no traffic and the rollback does not revert them: the first only touches
  `$LATEST`, which serves nothing; the second is additive and what it added stays; the third may have written the secret, which rollback never touches; the baseline written at the close comes from a NEW
  observation, so whatever stayed is recorded). For the last two the row is marked (`result` = `superseded by rollback; effect not
  verified`) and the rollback result carries a warning. Every other kind is closed only from a verify (X2's `Verifier`, by
  `Step.Function`): applied CONFIRMED, not applied FAILED, undecidable leaves the step and blocks AWS_RESULT_UNKNOWN. A pending
  SYNC_TRIGGERS is NOT closed: it may have added an event source the previous code would receive, so rollback REFUSES it before taking
  the lease and writes nothing (the operation stays FORWARD: `resume` completes the deploy forward and `adopt` records what AWS has).
  R4 also compares `Doc.Generation` of the baseline
  read with `STATE.generation` (`ErrIntegrity`, CHECK_FAILED).
- **Engine.Resolve for CREATE_FUNCTION:** ALWAYS wire X5's strict verifier (`VerifyCreate`), not X2's `Verifier.CreateFunction`.
- **VALIDATE_SERVICE:** only the result `{"healthcheck":"passed"}` counts as validation. X6 closes the step CONFIRMED with
  `{"healthcheck":"skipped"}` when `Health.Enabled=false`; that stays CONFIRMED but BLOCKS the forward delete (X5 treats it as "not
  validated" and refuses with `ErrValidationPending`). R3, R4 and G1 must never synthesize `passed` when they close the step by
  Verify. One per service.
- **AfterFailed:** only on rollback steps OR on the explicit retry of a step that verify found not applied (X1 `engine.go`). State-machine exception: only FAILED is skipped, never INTENT/UNKNOWN.
  Additionally, ONLY in `resume` (R3), through `engine.AllowAfterFailed(ctx)` with an engine built with `Config.Resume`: the FIRST step of the
  resume (contract-15: the first step OF EACH LANE), when it is of the SAME kind as the FAILED step immediately before it in the ledger, and only for the kinds with no effect on AWS
  (PREFLIGHT, VALIDATE_STAGE, VALIDATE_SERVICE). Any other kind, a non-resume engine, a step that is not the first or is not of the kind of the
  FAILED row is refused with `ErrInvalidSpec`. The permission is spent by the first `Run` that sees the context; a later `Run` with the same
  context gets nothing from it and meets the ordinary gate. It exists because the alias controller (X6) has no retry flag.
- **Lambda client:** X3 applies a single attempt per call (`singleAttempt`); X5 recommends building the production client with
  `RetryMaxAttempts=1`.
- **Lease and context:** G1 must cancel the ctx before the lease expires: some reads have no Guard (CloudWatch, GetFunction/GetAlias).
- **Step.result:** PUBLISH_VERSION `{"version":"<n>"}`, UPDATE_CODE `{"codeSha256":"..."}`. The ledger never stores env values (keys only).
- **S6:** `OnboardInput.StackName` is passed by G1; Onboard must take `store.Owner` and `store.LeaseDuration` when S2 is integrated and
  `ReserveOnboard` must return `*Lease`.
- **DBInfo:** `db.own_write` implies `db.condition_failed` (= error `conditional_failed` || OwnReplay) in everything that annotates
  `DBInfo` (S2, S5, S6, X1, G1).

## Política de env en el baseline (rd/k0-contract-10)

Decision of Nico, literal: the baseline stores ONLY the env keys (sorted) plus the RevisionId of the published configuration.
Env drift = the keys change or the RevisionId changes (L1 decides which other fields explain the change). Env VALUES are never
persisted: not in S3, not in DynamoDB, not in spans, not in logs. This is a rule for all the code.

- `model.PublishedConfig.EnvKeys []string` (`envKeys`, sorted) and `RevisionID string` (`revisionId`: the RevisionId of the
  published configuration, of the version the alias points to; not the function-level `FunctionSnapshot.RevisionID`).
- `PublishedConfig.Env` (the values) is `json:"-" dynamodbav:"-"`: the type itself cannot persist them (pinned by `TestEnvValuesAreNeverSerialized`, which walks the whole dynamodbav tree of a full snapshot and fails if either tag is removed or changed). The in-memory snapshot still
  carries them, so X3 can compare `$LATEST` against what is expected and the current deploy can decide. After a decode `Env` is nil.
- **L1** fills `Env` (memory), `EnvKeys` (sorted) and `RevisionID`, and decides which other observable fields explain a RevisionId
  change. If the RevisionId changed and no observable field explains it, that is drift with the reason
  `revision changed: unobservable change (env values?)`.
- **Version-number rule (L3).** If the alias serves the SAME version number as the baseline (a numeric key of `FunctionSnapshot.AliasRouting`;
  the baseline has no other field with it; an alias on `$LATEST` is mutable, so it keeps the RevisionId detection), a changed `Published.RevisionID` is NEVER drift. A published version is immutable (code
  and env cannot change); AWS moves its RevisionId on metadata only (provisioned concurrency on the alias, qualified permissions;
  measured against AWS dev). An env VALUE change can only come from a DIFFERENT version, and that already shows as `alias.routing`
  drift; a change of `EnvKeys` stays `env.<NAME>` drift. When the version number cannot be compared (no routing in the baseline or
  the observation) the old rule applies: an unexplained RevisionId change is `env.values` drift.
- **Concurrency is not drift (L3); the deploy is declarative.** `reservedConcurrency` and `provisionedConcurrency` are NOT drift
  fields. `DetectDrift` returns the differences in `DriftReport.Info` (field name and the numeric values of the baseline and of AWS,
  or `(unset)`); they never change `Status`, never block, and never appear in drift output. `run` reports each one as a line of
  `Result.Warnings` (so `Report.Warnings`), one per function and field, numbers only, decided from the plan: `warning: ... it will be
  removed because the service configuration does not declare it (same as the non-recoverable deploy)` when the plan removes the
  value, `warning: ... it will be set to N` when the configuration declares another value, and `info: ... this is not drift and this
  deploy does not change it` when the plan takes no action. No telemetry entry is added. The deploy itself is unchanged: a
  provisioned/reserved concurrency that the service configuration does not declare is REMOVED, as in the non-recoverable deploy.
  Autoscaling of these values (Application Auto Scaling) is not compatible with draft-deploy. Resume, adopt and rollback use the
  same `DetectDrift`, so they treat the difference the same way.
- **S4** persists only `EnvKeys` and `RevisionID` (it gets that for free from the type; its tests must stop expecting values).
- **L3** compares keys and RevisionId (not values). A baseline without `EnvKeys`/`RevisionID` is not comparable in them (see the L3
  obligation above): no drift is reported from their absence.
- **Warning:** `fmt` with `%v`/`%+v` of an in-memory `PublishedConfig` (or a `FunctionSnapshot`) DOES print `Env`: Go does not hide
  a field by its tag. Logging one is forbidden, as part of "env values never in logs".
- **Affected branches (they depend on `Env` being serialized):** S4 (`rd/s4-baseline`, 2805235) and everything that inherits its
  `baseline_test.go`, in particular S5 (`rd/s5-close`) and S6 (`rd/s6-onboard`): `internal/recovery/baseline/baseline_test.go:51` builds
  `Env: {"A":"1","SECRET":"ssm:/svc/secret:7"}` and `TestBaselineRoundTrip` (DeepEqual, "env ref lost" ~96/104) FAILS with C10 until they
  receive the S4 round. Until L1 (`rd/l1-observe`, 91247d1) is merged, the snapshots of x2/x5/s6/preview do not fill
  `EnvKeys`/`RevisionID` (L3 treats them as not comparable).
- **X3/G1** use the values only in memory. Nobody logs them, puts them in a span or writes them to a ledger (the ledger keeps keys only).
- The literal, non-secret values that the manifest needs to DEPLOY (`ManifestField.Value`; secrets only as `Ref`) are another
  thing: the manifest is the desired state, not the baseline. Open note: pending confirmation with Nico whether the manifest may
  carry literal non-secret values.
- The published configuration's RevisionId can change through operations that are not `UpdateFunctionConfiguration`. Suspicious
  operations (each one may bump it and so look like env drift): `UpdateFunctionConfiguration` (any field), `UpdateFunctionCode`,
  `PublishVersion`, `TagResource`/`UntagResource`, `PutFunctionConcurrency`/`DeleteFunctionConcurrency`,
  `PutProvisionedConcurrencyConfig`/`DeleteProvisionedConcurrencyConfig`, `PutFunctionEventInvokeConfig`/`UpdateFunctionEventInvokeConfig`,
  `AddPermission`/`RemovePermission`, `UpdateAlias`. T0 measures which of them really change it (the scenario is added by the T0 agent);
  until then L1/L3 treat the list as suspects, not as facts.

## OP NOOP (DEV-963)

A re-run of the package that closed the current generation (`planner.IsRerunOfLastRelease`: same package ref, `SUCCEEDED` at any distance or
`ROLLED_BACK` one generation ahead) whose plan has nothing to change (every function NOOP, only the service validation left) ends `NOOP`,
final, written ONLY by `store.CloseNoop`: the lease is released as in a FAILED close, `generation` and the baseline are untouched,
`closedGeneration` is not set (so the NOOP is never "the operation that closed generation N"), nothing is called in AWS and no baseline is
written. The result file reports `SUCCEEDED` with `noChange: true` and exit 0. A plan with any step is a reconcile and closes
`baseGeneration + 1` as any deploy. A, then B, then A again stays stale. The same request id answers the stored NOOP.

## OP EXIT and STATE exited (DEV-964)

`draft-deploy exit` marks a service that went back to Serverless. One transaction (`store.ExitWrites`): `OP#op-exit-<id>` (kind `EXIT`, `SUCCEEDED`,
`baseGeneration` = the generation it left at, `actor`, `at`, `stackId`) and on STATE `exited = true`, `exitedAt`, `exitedGeneration`, `exitedStackId`,
`exitOpId` and `leaseEpoch + 1`. Conditions: STATE AVAILABLE, no `activeOperationId`, no `exited`, the generation as read, and the lease identity as read, so a
deploy that read STATE before the exit cannot reserve it afterwards. The command checks first (and fails closed) that the CloudFormation stack `<service>-<stage>`
is `CREATE_COMPLETE`, `UPDATE_COMPLETE` or `IMPORT_COMPLETE`. Generation, baseline and every row stay. A replay after an unknown result is our own write.

`Store.GetState` returns the row AND `*ServiceExitedError` (`errors.Is(err, ErrServiceExited)`) when `exited` is set, so every command that reads STATE refuses with
one message and exit 1. The readers that must see an exited service use `GetStateRaw`: `status` (shows `EXITED`, a display value; the row keeps AVAILABLE),
`exit`, the request resolution, `prepare` (it reads `exitedGeneration + 1`, the generation the re-onboarding leaves) and the re-onboarding.

Re-onboarding (`deploy --reonboard`, `run.Input.Reonboard`): same checks as the first onboarding, then `store.ReserveReonboardWrite` (BUSY, active op
`op-reonboard-<gen>`, `exited` stays, fenced on the row as read; an expired reservation is taken again by the same call), a new photo as baseline at
`exitedGeneration + 1`, and `store.FinishReonboardWrites` in one transaction: `OP#op-reonboard-<gen>` (`ONBOARD`, `ADOPTED`, `linkedOp` = the EXIT op), generation,
baseline, AVAILABLE and `exited` removed. `exitedAt`, `exitedGeneration` and `exitOpId` stay as audit.

## Direct release: traffic class and watch (DEV-1014)

A direct release measures the traffic of the blue version of each existing alias in `Baseline` (`steps/alias` `directTraffic`): the Invocations Sum
over the last 300 s (the lookback of a gradual one), ending 60 s ago, classified like a gradual one and persisted as `trafficClass`. It is best
effort: a failed read leaves the class empty ("not measured"), never fails the release, and a low class never asks for a healthcheck (a direct release
did not before). The plan (`strategy.Build`) keeps the watch after 100% only when some function has traffic or was not measured; when every function
is measured and low, `Plan.Watch` is 0 and the final pings (`pingSpacingSeconds`, 1 s in dev and feature) are the whole judgment. With traffic, the
watch ends in the shared metrics window judged like any other. Dev and feature have no watch by default (`watchSeconds` 0, DEV-1064); a safe deploy
(`--safe-deploy`, `DRAFT_DEPLOY_SAFE_DEPLOY=true`) sets it to 60 s and judges every function by metrics (`Rollout.Safe`).

## Release metadata of a function whose code did not change (DEV-1015)

`APP_VERSION`, `DD_VERSION` and `DD_GIT_COMMIT_SHA` hold the commit of the release, so they changed the configuration of every function on every
commit. The run now plans with a copy of the manifest (`run.keepDeployedReleaseMetadata`; the manifest of the package is never edited, and the
copy also replaces `Session.Manifest`, so the close and the resume see the same one): for a function whose package `zipSha256` equals the
`publishedCodeSha256` of the version the alias serves, a variable of that list that the package declares and the live version has takes the
LIVE value. With no other difference the function has no step: no new version, no alias move. Any other change (another variable, memory, a
layer) still publishes, and the three variables then keep the deployed values too. A function whose code changed, that is new, whose live
environment could not be read, or whose package does not declare a variable is planned as before. The list is fixed (`run.ReleaseMetadataVars`).

This depends on a reproducible package: prepare builds with `-trimpath -buildvcs=false` (`prepare.BuildFlags`) and `pkgstore.Normalize` fixes
the zip entries, so the same source gives the same zip from any checkout and any commit that does not touch it
(`TestSameSourceGivesTheSamePackageZipInAnyCheckout`). The bytes also depend on the Go toolchain.

## A fallback leaves a trace (DEV-1014, DEV-1015)

Neither fallback is silent: each one sets span attributes and adds a warning to the report (`Report.Warnings`), which the CLI prints.

- **Traffic class of a direct release.** The Baseline span (`recovery.validate`, no `validation.decision`) carries
  `validation.traffic_class`: the measured class (`low`, `with_traffic`) or `unmeasured`. With `unmeasured` it also carries
  `validation.traffic_class_reason`: `metrics_read_failed` (the CloudWatch read failed; the release goes on and keeps its
  watch) or `new_alias` (nothing to measure). `metrics_read_failed` adds the warning "the traffic of the live version could
  not be measured". `unmeasured` is a value of the span only: the persisted class stays empty.
  The class is decided on the median of the last 5 COMPLETE whole minutes (the newest bucket still being ingested is never
  read), so a cut of the traffic does not flip it inside those minutes; the span carries `validation.traffic_rate_rps` (the
  rate measured) and `validation.traffic_required_rps` (the rate `with_traffic` needs).
- **Release metadata.** The event `release_metadata` of `recovery.plan` (one per function) and, when the function has steps, its
  `deploy.function` span carry `function.release_metadata` (`kept` or `reset`) and `function.release_metadata_reason` when it is
  reset: `code_changed`, `new_function`, `no_environment_declared`, or `live_environment_empty`. The last one is the fallback
  (the code did not change and the live environment says nothing, so the deployed metadata cannot be kept and every commit
  would publish the function again): it also adds the warning "the deployed release metadata cannot be kept".
- A function that has no step has no `deploy.function` span, which is why the plan carries the event.
- **No datapoint of the new version (DEV-1014).** The watch of a direct release reads the new version cumulatively since the
  watch began (partial buckets included, no metrics delay), like the hold of a gradual stage. A function with traffic whose new
  version shows no datapoint in a relaxed stage (dev, feature) is not rolled back: the healthcheck of the step decides,
  `validation.decision=insufficient_data` and the warning "no invocation datapoint of the new version" are set. Errors in the
  datapoints that did arrive still fail. A strict stage keeps failing closed (`no invocation datapoints for green`).
- Dotted keys: `validation.traffic_class` and `validation.traffic_class_reason`, `function.release_metadata` and
  `function.release_metadata_reason` are siblings, not prefixes of each other (`TestNoAttributeKeyIsTheParentOfAnother`).

## A function created by a failed deploy (DEV-1017)

A deploy that creates a function and fails before any alias moves (for example its first version fails the
healthcheck) used to leave the function in AWS with no `live` alias while the baseline said it did not exist. The next
observation read it as drift (`exists`: false to true) and blocked the service, and `adopt` could not clear it.

- **The ledger already records the creation.** A CONFIRMED `CREATE_FUNCTION` step of the operation names the function. It
  is the only evidence used, here and in `rollback`.
- **A FAILED close deletes what the operation created.** Before closing FAILED, the run deletes each function of the plan
  that its own ledger shows as created, through the same gated step as `rollback` (`lifecycle.DeleteCreated`): a function
  that existed before can never be deleted. A refused or failed delete is a warning, not a block; a delete left pending
  (INTENT or UNKNOWN) blocks. A close that rests on a missing step (`RequireAbsentStep`) deletes nothing. The automatic
  ROLLED_BACK close does not delete: it writes the new baseline from what AWS holds.
- **A leftover is not drift.** When the observation finds a function that exists, the baseline has as absent, and a FAILED or
  ROLLED_BACK operation of this service has a CONFIRMED `CREATE_FUNCTION` for that name, it goes to
  `DriftReport.Leftovers` and never to `Drifts`, so it does not block. Without that evidence it is drift, as before. A
  read that fails leaves it as drift. The check reads the operations only when such a drift exists.
- **The next deploy takes it over.** A leftover whose function is in the package is updated like any existing function
  with no alias: it publishes a version and creates the alias. A function that is not in the package and not in the
  baseline is not observed, so it blocks nothing.
- **`adopt` refuses a function with no alias, and says how to clear it.** The error (`ErrAdoptIncomplete`) names the
  function and gives the two ways out: `aws lambda delete-function --function-name <name>`, or a deploy whose package has
  it; then adopt again. Adopting it without an alias would give the next deploy a baseline it cannot compare against.
- **Not covered.** The resume path does not split leftovers (it already skips functions classified CREATE).

## OP FAILED (rd/k0-contract-12, DEV-895)

Decision of Nico: a deploy that fails WITHOUT having changed traffic is not blocked. The step ends FAILED, the op ends FAILED,
the service is AVAILABLE again, and traffic, generation and baseline do not change. It does NOT mean nothing changed: `$LATEST`, the
configuration and the code already applied are not reverted, and a published version may stay orphaned. First case: an `UPDATE_ALIAS` left INTENT/UNKNOWN that a verified read of AWS
proves NOT applied (G1: `verified_not_applied`). Second case (routing rule of G1, `run/exec.go` `failBeforeAlias`): a DEFINITE rejection before any
alias moved, below. The proof each needs is below.

- **Routing rule (G1 `failStep`, no alias moved)**: the op closes FAILED (`store.CloseFailed`, same bounded retry, service AVAILABLE,
  generation and baseline unchanged, exit 1) when ALL hold: (1) no alias moved, verified in the ledger (no `UPDATE_ALIAS` row
  CONFIRMED, INTENT or UNKNOWN, and no step left INTENT or UNKNOWN); (2) the failure is a definite rejection: a failed PREFLIGHT healthcheck
  (`alias.ErrHealthcheck`), CloudWatch unreadable while measuring the baseline before publishing (`alias.ErrBaselineUnavailable`, from
  `executor.start`), a missing healthcheck where one is required (`alias.ErrHealthcheckRequired`), or a step the engine closed FAILED
  because AWS rejected the call (`ClassPermission` or `ClassValidation`, not after exhausted retries, not a verified-not-applied read);
  (3) the failed step is not a multi-call step without a verify (`stepNotApplied`: SYNC_TRIGGERS, RECONCILE_HTTP_API, ENSURE_IAM) and nothing
  delivers events to `$LATEST` (`closeFailed`). Anything else BLOCKS as before: UNKNOWN or lost results, throttling or 5xx on a
  mutation, timeouts, a pending `UPDATE_ALIAS`.
  **Single outcome rule, by final state and not by path**: if NO alias moved (every `UPDATE_ALIAS` was verified not applied, rejected by AWS
  outright, or never attempted, judged from AWS and the verified outcomes and never from the restore rows the run itself writes), the op closes FAILED; if at
  least one alias moved (applied) and was restored, it closes ROLLED_BACK (exit 3, generation + 1). An `UPDATE_ALIAS` verified not applied, or rejected
  outright (`AccessDenied`), with no earlier `UPDATE_ALIAS` of that function CONFIRMED, INTENT or UNKNOWN in the ledger is not restored (`moveNeverApplied`:
  there is nothing to restore, so no CONFIRMED restore row is written) and the same fact ends the same way whether the verify read worked inside the step
  or failed and was resolved later. With two functions, one moved and restored plus one not applied is ROLLED_BACK. A new alias (no baseline) still blocks.
  An earlier step of the same run may already have changed `$LATEST` (code, configuration, a published version): it is NOT reverted
  and the next deploy proceeds from what AWS holds (L3 does not block on it). No new contract field: the only `failReason` stays `VERIFIED_NOT_APPLIED`.

- **Third case, the INTENT of a step could not be written** (G1 `executor.intentNotWritten`, no alias moved): the engine reports it
  with `engine.WriteError{Intent: true}` wrapping `engine.ErrWriteRetriesExhausted`. A timeout does not prove that the write did not
  land, so the ledger is read consistently (`ListSteps`) and the op closes FAILED (`store.CloseFailed`, service AVAILABLE, generation and
  baseline unchanged, exit 1, `failedStep` 0 because no step failed) ONLY IF ALL hold: the ledger HAS NO row for that step number, and no
  alias moved and no step is pending (the same `noAliasTouched` check as the routing rule above, taken on the same read). If the INTENT row
  is there (the write landed and only its answers were lost), or the ledger cannot be read, or the INTENT belongs to a step after an alias
  moved, nothing changes: the op BLOCKS (reason `AWS_ERROR`, see "DynamoDB writes") or follows the route of any failure after an alias
  moved (restore and `ROLLED_BACK`, or `BLOCKED`). The close adds a `Check` that the STEP row is still absent
  (`store.FailInput.RequireAbsentStep`, a store argument, not a persisted field): an INTENT that lands late, after the ledger read, makes the close fail
  and the op BLOCKS instead of ending FAILED with an orphan INTENT row. It never closes FAILED after a lost lease or a condition that failed. The same
  rule applies to a resumed op (`resume` shares the executor). It adds no field and no `failReason`.

- **Status**: `model.OpFailed = "FAILED"`, final (`IsFinal`): nobody resumes, takes over, cancels or adopts it; a new deploy is a new op.
- **Transition** (`model.CanFail(from, dir)`): only FORWARD, only from PENDING or RUNNING. A ROLLBACK that fails still BLOCKS
  (half restored), BLOCKED and ROLLING_BACK ops are a person's, final ops never change. The direction stays FORWARD.
- **Reason**: `OP.failReason` (`FailVerifiedNotApplied` = `VERIFIED_NOT_APPLIED`; since DEV-943 also `FailPreflightRefused` = `PREFLIGHT_REFUSED`, see "REVERT operation") and `OP.failedStep` (ledger step to blame, 0 = none). Both `omitempty`, written only
  with FAILED; old rows decode unchanged.
- **Who writes it**: S5, with ONE function, `store.CloseFailed` (rd/s5-close), in one fenced transaction. G1 (`run`) calls it
  and R4 reuses it; nobody writes status FAILED any other way. The writer owes the proof of "no traffic change" (neither
  `CanFail` nor `FailInput` can check it): the allowed conditions are that ALL alias are verified unmoved (no function with
  an alias moved and not restored) AND either the failed `UPDATE_ALIAS` step was verified NOT applied (X2 Verify with the lease
  Guard, closed FAILED) or no alias was touched at all and the failure is a definite rejection (routing rule above). Anything else (a step FAILED after an alias moved, an undecidable verify, a rollback) rolls back (G1)
  or blocks. G1-B mandatory tests: a failure with any moved alias never calls `CloseFailed`; an undecidable verify blocks.
  The `failReason` set is closed on purpose (a "step rejected" reason was dropped because the model cannot
  check it; adding one is a K0 change with its own proof: DEV-943 added `PREFLIGHT_REFUSED` with the proof described in "REVERT operation").
- **What does NOT change**: `STATE.generation` (no +1), `baselineRef` / `baselineSha256` (no new baseline is written, none is
  put in S3), traffic (aliases). `leaseEpoch` is kept as in any release. STATE ends AVAILABLE with leaseOwner, leaseExpiresAt,
  leaseRunId and activeOperationId removed, the same release as S2's `Lease.ReleaseWrite`.
- **Step**: the blamed step is closed FAILED by the engine before the op (a closed step is never modified).
- **Exit code** (G1 `run.ExitCodeOf`): `OpFailed` -> `ExitFailed` (1), Report.Result `FAILED`. WARNING: today `ExitCodeOf` has no
  case for it and the default returns `ExitInProgress` (4); G1 must add the case. The remaining codes do not change.
- **Telemetry**: no new name. `deploy.outcome = failed` (`telemetry.OutcomeFailed`, already in the catalog) on `deploy`;
  the close uses the existing span `recovery.close` with `db.*` attributes (`db.own_write` implies `db.condition_failed`);
  `step.status = FAILED` and `error.class` on the step. No `deploy.block.*` (it did not block). Request to O0 (optional, NOT
  invented here): an attribute for `failReason` on `deploy`/`recovery.close` (for example `deploy.fail.reason`) and
  `recovery.close` outcome. Until then the reason is only in the OP row and the Report.
- **Retry of the close (G1-B)**: a write failure of `CloseFailed` is almost always transient DynamoDB. G1-B retries the SAME
  call a bounded number of times before it gives up and blocks (`AWS_RESULT_UNKNOWN`/`LEASE_LOST`). It is safe: S5 builds
  the same writes each time and S1's own-write recognition (rule 4) treats a re-sent `TransactInfo` whose first attempt was
  applied as success (`info.OwnReplay`, `ErrResultUnknown` resolved). Retry only `ErrResultUnknown` and transient untyped errors; never
  `*TransactionCanceledError` (lost fence/race) nor `ErrInvalidInput`. Rebuild nothing between attempts (same `FailInput`).
- **Impact by task** (listed, NOT implemented here):
  - **G1 (run)**: `ExitCodeOf`/`Report`/`doneOutcome`/`outcomeOf` get FAILED; the "verified not applied" case stops blocking
    and calls `CloseFailed` after the bounded retry (a TODO in `doc.go` and the test
`TestPendingAliasMoveThatDidNotApply...` carry it); the doc "there is no FAILED" is replaced. See "Re-run of a FAILED op".
  - **R1 (block)**: unchanged behaviour (it blocks). `recover/block.go` does not exist in this branch; its comment "SPEC: there
    is no FAILED" (rd/r1-block, and the copy in rd/g1b-run-exec) must say "a failure with traffic changed, or a ROLLBACK,
    still blocks; only a verified no-traffic-change failure ends FAILED". Whoever merges contract-12 into those branches fixes it.
  - **R2 (takeover)** and **R6 cancel**: already refuse any `IsFinal()` op, so FAILED is refused; the message must not say
    "closed deploy" only. **R3 (resume)**: refuses FAILED (final); a failed op is not resumable, the next deploy is a new op.
  - **R4 (rollback)**: nothing to roll back (no traffic change); it must refuse an op FAILED with a clear message and may use
    `CloseFailed` only for its own failures with no traffic change (it still closes ROLLBACK with `Close`).
  - **R5 (adopt)**: refuses FAILED (adopt starts from BLOCKED).
  - **R6 status**: an op FAILED with AVAILABLE service is not "blocked" (`--blocked` must not list it); show `failReason`
    and `failedStep` in the last-op view; the JSON gains the two fields (omitempty).
  - **Guardrails**: any test or check that enumerates `OpStatus` or lists the final statuses (`TestOpStatusFinal` list,
    exhaustive switches over `model.OpStatus`, the "final statuses" in Slack/status text, the "there is no FAILED" docs) must add
    FAILED; `CanFail` is pinned by `TestCanFailOnlyForwardFromPendingOrRunning`.

## Onboarding lease guard

`ensureLive` (first-deploy onboarding and resumed onboarding) calls the lease guard (rule 5, `Lease.Guard`) immediately before each mutating
call: before `PublishVersion` and before `CreateAlias`, with nothing in between. The first-deploy `Onboard` holds only its STATE reservation (no
`*store.Lease`, no renewer), so its guard reads STATE and refuses unless the reservation is still held by this owner at this epoch with at least
`store.StopWritingUnder` left (`ErrLeaseLost`, `ErrLeaseExpired`, `ErrLeaseTooShort`; a STATE that cannot be read refuses). The resumed onboarding uses its `*store.Lease`. A lost
or expired lease sends neither call and writes nothing (no OP#op-0, no release); the STATE stays reserved for takeover/resume.

The first deploy of an onboarding does NOT renew its lease: nobody renews the reservation it wrote. The guard requires at least
`store.StopWritingUnder` (30s) left, so an onboarding that has been running for more than about 4m30s (`store.LeaseDuration` of 5m minus 30s)
when it reaches `PublishVersion` or `CreateAlias` fails safe with `ErrLeaseTooShort` (the boundary is strict: exactly 30s left still passes) and
the STATE stays reserved for `resume` or a takeover. A STATE that cannot be read is refused the same way. The resumed onboarding is different: it
runs under a `*store.Lease` with its renewer, and its guard is `Lease.Guard`. Pinned by `run/onboard_guard_test.go`.

## Re-run of a FAILED op (rd/k0-contract-12)

Rule: a re-run NEVER exits 0 when the deploy was not applied.

- **S3 (disposition, implemented in rd/s3-request)**: `store.ResolveRequest` returns `RequestFailed` (never `RequestDone`) when
  the REQUEST row points at an op with status FAILED, with `OperationID`, `Op`, `FailReason` and `FailedStep`. `RequestDone`
  stays for SUCCEEDED, ROLLED_BACK, CANCELLED and ADOPTED only. `PackageMismatch` still wins over both. Nothing is written.
- **G1 (what it does with it)**: minimum, mandatory: on `RequestFailed` the run exits `ExitFailed` (1), `Report.Result = FAILED`,
  `Reason = failReason`, `OperationID`, and it names `failedStep`; it does not deploy again and never exits 0. G1-B mandatory test:
  FAILED op + same request => exit code 1 (not 0), with the original reason and step.
- **G1 switch obligations**: the switch of G1 over `res.Class` MUST have `case store.RequestFailed` (exit 1, Report `FAILED` with
  `failReason`, `failedStep` and `operationId`; it creates NO new OP and acquires NO lease) and a `default` that is an ERROR,
  never "proceed". Today in rd/g1b-run-exec (`run/session.go` ~245-258) an unknown class falls through to `r.proceed(s)`: a
  `RequestFailed` would redeploy the same package, could exit 0 and the REQUEST row would still point at the FAILED op.
  `resolutionOf` (~608) returns `ResolutionUnknown` for the new class. Mandatory G1-B test: same request + OP FAILED => exit != 0
  AND no new OP created (no OP row, no lease). Request to O0 (not invented here): a `Resolution` "failed" in the telemetry catalog.
- **ROLLED_BACK, ADOPTED and CANCELLED (G1-B, `RequestDone`)**: a re-run of the same request id exits `ExitNotDeployed` (3), NEVER 0,
  with an error (`NotDeployedError`: the package was not deployed; use a NEW `--request-id`), no new OP and no lease. The run
  span outcome is `rolled_back`, `canceled`, and for ADOPTED `canceled` as well (the catalog has no `adopted`; REQUEST TO O0: add it).
  A deploy that was BLOCKED and then adopted leaves its REQUEST pointing at the ADOPTED op: the original deploy was never applied.
- **Without K0's contract change, the re-run of the same request-id does not retry.**
- **Target (decision of Nico, NOT implemented)**: since FAILED leaves the service AVAILABLE and the generation unchanged, the
  re-run of the same request starts a NEW attempt reusing the package (as F10); the FAILED op stays as history. That needs the REQUEST row to move from the FAILED op to the
  new op in the same transaction as the reservation and `Create(OP)`, under the fence: a conditional update of
  `operationId` (condition `operationId == <failed op>`). `model.Request` has no revision and the store has no conditional
  update for it, so it is a contract change (for example `Request.attempt`/revision) for K0, and it must keep `RequestOrphan`
  and the "same request id resumes the same op" idempotency (two simultaneous re-runs: only the one that wins the update runs).
  Until it exists the minimum above applies (exit 1) and the way to retry a FAILED deploy is a new `--request-id`.
  Where it is fixed: `ResolveRequest` lives in rd/s3-request (PR #42); rd/g1a-run-plan and everything after it inherit it by merge, so the
  disposition is changed only there; G1 (g1a/g1b) switches on `RequestFailed`.

## Content-addressed baseline key (rd/k0-contract-13, DEV-896)

Decision of Nico: NO overwritable Put. The check "not referenced by STATE" (DynamoDB) and the Put (S3) are not atomic and the
lease fence does not protect S3, so a zombie could overwrite a baseline STATE already references. The key is addressed by content.

**The bug it removes.** If the baseline `Put` worked but the close failed, `baselines/<svc>/<stage>/<gen+1>.json` was left behind and
every later close of that generation with different content (another adopt/R5, G1 `run/exec_close.go:53`, R4) failed with
`ErrAlreadyExists`; only deleting the object by hand unblocked it. Now that situation cannot arise.

- **Key**: `baselines/<service>/<stage>/<generation>-<sha256>.json`, where `<sha256>` is the lowercase hex SHA-256 of the canonical
  document bytes (`baseline.Encode`; the same bytes S4 hashes today; env values are never in them, contract-10). `baseline.Key(service,
  stage, generation, sha256)` builds it, `baseline.ParseURI` takes it apart (bucket, key, service, stage, generation, sha). Nobody else
  builds or parses the key.
- **Put** (S4, `baseline.Put(ctx, service, stage, generation, snap) (Ref, error)`): still `If-None-Match: *`, never overwrites. Same
  content: same key, S3 answers 412, S4 reads the object back, checks that its bytes hash to the name and returns the `Ref`
  (idempotent: one object, also after a lost response or a failed close). Different content for the same generation: another key,
  it succeeds and never collides. A 412 whose bytes do not hash to the name (an altered object) is `ErrIntegrity`; it is never overwritten.
  `ErrAlreadyExists` and `AlreadyExistsError` are REMOVED: nothing collides any more. `ErrConcurrentWrite` (409) stays retryable.
  The returned `Ref` (`URI` = exact key, `SHA256`, `ETag`) is what the close needs.
- **Source of truth is STATE.** `STATE.baselineRef` is the exact S3 URI (the locator) and `STATE.baselineSha256` the expected hash
  (the integrity anchor). The close writes both in the same transaction as `generation` (S5: `Ref.URI` and `Ref.SHA256`, fence and
  conditions unchanged). The anchor is the DynamoDB value, not the key text and not an S3 object: a zombie can create objects but
  cannot change STATE (fence), and cannot replace an existing key (If-None-Match).
- **Close checks the Ref** (S5, before touching DynamoDB, `ErrInvalidInput`): the key must be a content-addressed key of THIS service and
  stage (suffix of `PK`), for generation `BaseGeneration+1`, and its hash must equal `Ref.SHA256`. A legacy `<gen>.json`, a key without
  hash, another generation, or a hash that differs is refused.
- **Get** (S4, `baseline.Get(ctx, service, stage, ref Ref) (Doc, error)`): the reader passes what it read from STATE. `ref.SHA256` is
  mandatory (empty or malformed: `ErrInvalidInput`, S3 not touched; the API cannot be used without verifying). Checks, in this order:
  key parses and is in the store's bucket, of this service and stage; the key hash equals `ref.SHA256` (`ErrIntegrity`, before S3);
  the bytes hash equals `ref.SHA256` (`ErrIntegrity`, before parsing); the document's service, stage and generation equal the key's.
  The caller compares `Doc.Generation` with the `STATE.generation` it expects.
- **EVERY reader takes the key from STATE** and never builds it from a generation, and never lists the `baselines/` prefix to find
  "the latest": L3 drift, rollback R4, G1 observe/run, `status`, X9 (to protect versions), R5 adopt, S6/onboard. An orphan is never read
  by a reader that starts from STATE. A STATE with `generation >= 1` and an empty `baselineRef` or `baselineSha256` is inconsistent:
  the reader fails and never skips drift. The only exception is R5 adopt (see the R5 item), which records what is in AWS without reading it.
- **Orphans are harmless garbage.** A Put whose close failed leaves an object nobody references. It blocks nothing, nothing needs to
  clean it in the MVP (no code deletes baselines; X9 prunes Lambda versions, not S3 objects; I2 gives `baselines/` no expiration,
  and no key is ever overwritten so the 30-day non-current rule never applies). Cost: a few KB per failed close. A GC (list `baselines/`,
  keep what STATE references and the last N) is post-MVP.
- **Compatibility: there is no reader of the old key `<gen>.json`, on purpose.** Evidence that no real baseline exists: (1) `feat/recoverable-deploys`
  is still `origin/main` (4d77f5f): the `baseline` package lives only in draft PRs (S4 #25), no merged code and no released binary
  can write to S3; (2) CI pins draft-deploy `bdbb705` in `backend-ci/flake.lock` (PLAN section 2), which predates the recoverable
  mode; (3) the mode is opt-in (state table AND package bucket), and no `deploy.yml` that this plan knows of sets them (PILOT-1 is a draft; not verified against the real repos); (4) the table
  `draft_deploy_state` and the buckets `draft-deploy-packages-<env>` are new (I1/I2) and, per Nico, empty in dev. Limit of this
  evidence: S3/DynamoDB were NOT inspected (no AWS access), so it is inference from the code and the plan, not a listing. If a
  hand-made test baseline exists in dev, it is test data: `ParseURI` rejects a legacy key with an explicit message
  ("legacy baseline key ... not supported since contract-13") and the way out is to delete that service's STATE/OP rows and
  `baselines/<svc>/<stage>/` objects in dev and onboard again.
- **P1 / prepare / `baselineGeneration`**: unaffected. `Manifest.BaseGeneration` is `STATE.generation` (a number); the baseline key
  never enters the manifest or `Manifest.Hash`. No change.
- **Telemetry**: no new name. The existing catalog already has `baseline.sha256` (`AttrBaselineSHA256`); O1 puts the spans
  `recovery.baseline.put` / `.get` with it. Optional request to O0 (not invented here): an attribute that says "Put found the same
  content already stored" (idempotent hit). `recovery.close` is unchanged (`db.*`, `own_write` implies `condition_failed`).
- **What this round implements**: S4 (`rd/s4-baseline`: Key, ParseURI, Put, Get) and S5 (`rd/s5-close`: the Ref check in Close/CloseWrites and
  the tests, including "Put ok + close fails + new close to gen+1 with other content closes"). Nothing else; the rest is listed below.
- **Writers of STATE.baselineRef validate the Ref with ONE function**, `store.ValidateBaselineRef(pk, ref, wantGeneration)` (rd/s5-close):
  content-addressed key, service and stage equal to the last two fields of `pk` (exact), generation `wantGeneration`, key hash equal to
  `ref.SHA256`. `Close`/`CloseWrites` call it with `BaseGeneration+1`. The onboarding close (`store.FinishOnboardWrites`, S6) and R3's
  `resume_onboard` MUST call it with `model.OnboardGeneration` (= 1); today `FinishOnboardWrites(pk, res, baselineRef, baselineSHA256,
  observedRef)` writes whatever it is given. `baseline.ParseURI` also applies `validate` (no `..`, `#`, `/`, control characters) and requires a
  lowercase bucket and a lowercase 64-hex hash.
- **Impact by task** (listed, NOT implemented here, except S4, S5 and the small branches below; whoever merges S4/S5 into a branch fixes the
  compile errors and the test failures, which are the signal). Sites are cited by file:line at the tip SHA of each branch on 2026-11-26 (g1a-run-plan 96559f8, g1b-run-exec 14edcf1, integration-preview 8c6a0bc, r3-resume 6685078, r4-rollback 9a8fd87, r5-adopt a98731c, l3-drift 64923db, t2-emergency-runbook 744a13b, m1-stackcheck 603564f); a line may move on a later commit, the symbol is the stable reference.
  - **G1-A / G1-B** (`rd/g1a-run-plan` has the same old tests: `run/onboard_test.go:178,246,401`, `review_test.go:607`, `run/session.go:414` (the Get of the observe), `planner/drift_console_test.go:126,192,236` and `baseline/telemetry*_test.go`; `rd/g1b-run-exec` and `rd/integration-preview` as below):
    - `run/exec_close.go:53` `Baseline.Put(..., next, final)` keeps its signature; its `Ref` goes unchanged to `store.Close`. No `ErrAlreadyExists` handling exists here.
    - `run/session.go:468` `d.Baseline.Get(ctx, svc, stage, state.Generation, state.BaselineSHA256)` becomes `Get(ctx, svc, stage, baseline.Ref{URI: state.BaselineRef, SHA256: state.BaselineSHA256})`; compare `Doc.Generation` with `state.Generation`.
    - Tests: `run/exec_test.go:57,116,180,312,397,415`, `exec_restore_all_test.go:119`, `exec_pending_move_test.go:140` (`Get(..., "")`: now `ErrInvalidInput` by design; assert the error with a Ref that has no hash, or drop), `exec_report_test.go:336` and `onboard_test.go:178,246,401`, `review_test.go:607` (`Get(gen, sha)`: use the `Ref` from STATE; the "no baseline was written" assertions of `onboard_test.go:401` and `review_test.go:607` use `baseline.Key(svc, stage, gen)`, which no longer exists and has no Ref to take a key from: assert that the bucket holds NO object at all under `baselines/` (the key is content-addressed and cannot be computed in advance; S6 uses `fakes.S3.ObjectCount`)), `run_helpers_test.go:350`.
    - Mandatory G1-B test: a close that fails after the Put, then a deploy of the same generation with other content, closes (no ErrAlreadyExists, no manual cleanup).
  - **S6 onboard** (`rd/s6-onboard`): `run/onboard.go:169-175` does `Baseline.Put` and then `store.FinishOnboardWrites(in.PK, reservation, ref.URI, ref.SHA256, ref.URI)` (`store/onboard.go:84-113`), which does NOT use `CloseWrites`: it must call `ValidateBaselineRef(pk, Ref{URI, SHA256}, model.OnboardGeneration)` itself. `store/onboard_test.go:76,90,105` use legacy keys. Tests `run/onboard_test.go:178,246,401`.
  - **R3 resume** (`rd/r3-resume`, 6685078): the claim that a resume never reads a baseline is false. Affected: `run/resume_exec.go:435-452` (`putOrAdoptBaseline`: Put :435, `AlreadyExistsError`/`FoundSHA256` :436, `Get` by generation :443; "adopt the orphan if AWS matches" disappears: a Put of other content just creates another key, and the same content is the same key), `run/resume_onboard.go:101,112,115` (`adoptBaseline`: `Get(generation, "")`, `baseline.Key`; no longer exist: STATE has no `baselineRef` for an interrupted onboarding, so R3 re-puts baseline 1, see "Onboarding interrumpido") and `:152,160` (`Put` + `FinishOnboardWrites`: it now takes the `Ref` and returns an error, generation 1), `run/resume_plan.go:68` (`Get(..., s.State.Generation, s.State.BaselineSHA256)` must pass the `Ref` from STATE). Tests: `resume_onboard_test.go:40,82,103,113`, `resume_cut_faultinject_test.go:87,323,357 (baseline.Key(rService, rStage, 2)),370`, and `:382` (`dyingBaseline` wraps the baseline store).
  - **R4 rollback** (`rd/r4-rollback`): `recover/rollback_run.go:198` `Baseline.Get(ctx, svc, stage, r.op.BaseGeneration, r.state.BaselineSHA256)` becomes `Get(..., Ref{URI: r.state.BaselineRef, SHA256: r.state.BaselineSHA256})`; the op is open, so `STATE.generation == op.BaseGeneration` must hold (otherwise block, never read another baseline). `recover/rollback_close.go:42` Put + close with its `Ref`. Tests: `rollback_fixture_test.go:176,425`, `rollback_pending_test.go:203`, `rollback_scope_test.go:281,365`, `rollback_review_test.go:143`.
  - **R5 adopt** (`rd/r5-adopt`): `recover/adopt.go:306` Put; delete the `errors.Is(err, baseline.ErrAlreadyExists)` branch (`:308-316`, "class conflict" with the manual `aws s3api delete-object` instructions) and the exported `ErrAdoptBaselineExists` (`:54`, used in `:89` and the doc comments `:51,213-214`) with its tests (`adopt_test.go:470-493`, `adopt_review_test.go:165-172`): an adopt with a new observation gets a new key. `adopt.go:401-404` (`adoptTargets`): `case state.BaselineSHA256 == ""` only warns today and then `Get(state.Generation, sha)` becomes `Get(Ref from STATE)`. Resolution of the tension with contract-5: R5 is the one reader allowed to proceed when STATE has no usable baseline (`baselineRef` or `baselineSha256` empty): adopt records what is in AWS, so it warns and never calls `Get` with an empty hash (it would be `ErrInvalidInput`). Every other reader (G1, L3, R4, X9, status) fails on that STATE. Other tests: `adopt_test.go:63,84,92,110,144`, `adopt_fixture_test.go:169,279`, `cmd/commands/adopt/adopt_test.go:71,190`.
  - **S7 races** (`rd/s7-races`): `store/race_test.go:427` closes with `Baseline{URI: "s3://b/13.json", SHA256: "sha-13"}`; after merging S5 `TestRaceAnotherDeployClosesBetweenPlanAndReserve` fails with `ErrInvalidInput` (a test failure, not a compile error): use a valid Ref (`testRef`).
  - **O1 retrofit** (`rd/o1-retrofit`, and every branch that has `baseline/telemetry.go`): `baseline/telemetry.go:14` classifies `ErrAlreadyExists` and `baseline/telemetry_test.go:64,115` use the old `Get`: drop `ErrAlreadyExists` (a 412 with other bytes is `ErrIntegrity`), adapt to `Get(ref)`. `planner/drift_console_test.go:109-126` uses `Put`/`Get(gen, "")`.
  - **R6 status**: shows `generation` from STATE; it does NOT show `baselineRef` or `baselineSha256` (the code wins: `recover.Status` has no such field, `adopt` prints the key it wrote) and it never lists `baselines/`. No `baseline.*` call exists in `rd/r6-status-cancel` today.
  - **L1 observe**: reads AWS, not the baseline: no change. **L3 drift** (`rd/l3-drift`): production code compares the `Doc` the caller got from STATE: no logic change; its tests `planner/drift_console_test.go:111-126,188-192,232-236` use `Put`/`Get(gen, "")`.
  - **X9 prune** (`rd/x9-prune`): no baseline call exists yet; when it protects baseline versions it must read them with `Get(Ref from STATE)`, never "the highest generation found in S3". It does not delete any S3 baseline object (orphans stay).
  - **Runbooks (T2, M1)**: they describe the old model and their authors edit them. `docs/recovery/runbook-emergency.md` (`rd/t2-emergency-runbook`, 744a13b): the adopt output URI `.../<N>.json` (:299), "baseline of generation N+1, write-once, `<N+1>.json`" (:342-343), and the whole section 11 (:365-395: the "baseline already exists" error and the manual `aws s3api delete-object` of the orphan). That procedure is no longer needed and becomes DANGEROUS: with content-addressed keys an orphan blocks nothing, and deleting an object STATE references (the live baseline) is forbidden; the section must be replaced, not kept "until it lands" (its note at :395-397 already points here). `docs/recovery/runbook-serverless-onboarding.md` (:477 `baseline-1.json`, :530 `baseline-1`; verified in g1a, m1, r3 and t2, reported also in g1b, l2, r4, r5, s6 and integration-preview; owner M1): name it "baseline 1 (`baselines/<svc>/<stage>/1-<sha256>.json`, the key STATE holds)".
  - **P1 / prepare / `baselineGeneration`**: unaffected. **S4 / S5**: done in this round. **S3 / contract-12 (`CloseFailed`, `RequestFailed`)**: not touched: `CloseFailed` writes no baseline and leaves `baselineRef` and `baselineSha256` as they were.
  - **Guardrails**: any test that asserts "second Put of another content for the same generation fails" or "the key is `<gen>.json`" must change; mutations that must fail a test: a `Key` without the hash, a reader that builds the key from the generation, an overwritable Put (no `If-None-Match`), a STATE without the exact key, a `Get` that does not verify the hash, an onboarding close that skips `ValidateBaselineRef`.

## Step function (rd/k0-contract-14, DEV-897)

Decision of Nico: the STEP row names the function it touches. Before this, R3 (`run/resume_ledger.go:193` `specProbe`) and R4
(`recover/rollback_plan.go:117-173`, `rollback_exec.go:164-202`) matched a pending step with a function through `Step.Desired`. That is
ambiguous when two functions share the same Desired (same package, same config), and for `UPDATE_CODE` /
`UPDATE_PUBLISHED_CONFIG` the Desired does not even name the function (R4 rejects them). Reverting the wrong function is worse than
blocking, so the ledger says it.

- **Field**: `model.Step.Function` (`json:"function,omitempty"`, `dynamodbav:"function,omitempty"`). The plain function name (not an ARN,
  not qualified), the same string the step type already puts in `engine.Spec.Function`.
- **Writer**: the engine, ONLY. `Engine.Run` copies `Spec.Function` into the INTENT row (the `Create`); it is never touched again (the
  closing update only sets status and result). Nobody else writes it. `Engine.Resolve` does not need it (it reads the row).
- **Kinds that carry it** (the step type sets `Spec.Function`; X3, X4, X5, X6 and the X8 triggers already do):
  `CREATE_FUNCTION`, `UPDATE_CODE`, `UPDATE_PUBLISHED_CONFIG`, `PUBLISH_VERSION`, `UPDATE_UNPUBLISHED_FIELD` (reserved and provisioned
  concurrency, async invoke, tags), `PREFLIGHT`, `UPDATE_ALIAS`, `VALIDATE_STAGE`, `VALIDATE_SERVICE` (X6 sets it per function),
  `SYNC_TRIGGERS`, `DELETE_FUNCTION`.
- **Empty means**: (a) a global step that belongs to no single function: `ENSURE_IAM`, `SYNC_SECRETS`, `RECONCILE_HTTP_API`, `TAKEOVER`, `ADOPT`; or
  (b) a row written before the field existed. The engine does not enforce which kinds must carry it (it cannot tell a global
  `VALIDATE_SERVICE` from a per-function one); the table above is the contract. A reader that needs the function of one of the
  function kinds and finds it empty MUST block (it cannot be resolved), never derive it from `Desired`.
- **Engine validation (X1, `Spec.validate`)**: `Spec.Function` must be a PLAIN name: a value with `:` or `/` (an ARN, `name:alias`, a path) is
  `ErrInvalidSpec`, whatever the kind, before anything is written. It is REQUIRED (non-empty) only for `CREATE_FUNCTION`, `UPDATE_CODE`,
  `UPDATE_PUBLISHED_CONFIG`, `PUBLISH_VERSION` and `DELETE_FUNCTION`; the other function kinds may leave it empty without ambiguity
  (SUPERSEDED by contract-15: with lanes, an empty function means the exclusive global lane, so every kind that runs in a lane now requires it).
  Checked against every constructor in origin/rd/* that uses the engine (see the merge tests in the PR); none passes an empty or
  qualified Function for those kinds.
- **Integration note**: merging the contract chain (contract-13, fbd3179) with the X1 base (8cb15a5) conflicts in `model/model_test.go`
  (both sides append tests at the end). It does NOT come from contract-14 (its tests live in their own files); resolve it as the UNION of
  both sides when integrating.
- **Compatibility**: additive and `omitempty`. An old row decodes with `Function == ""`; a row with no function does not store the
  attribute (the row keeps its shape). **No fallback for old rows**: there are none in production, and a fallback would reintroduce the
  guess. Tests: `TestStepFunctionRoundTripOmitAndOldRow` (model, dynamodbav round trip and old row).
- **Telemetry**: no new name. `recovery.step` already carries `Function` (`StepInfo.Function`). Nothing requested from O0.
- **Impact by task** (listed; not implemented here):
  - **R3 (`run/resume_ledger.go:117,125,183`, `desiredString`; `run/resume_exec.go:229`; `run/resume_ledger.go:193-215`, `specProbe`)**: the
    places that take the function from `Desired` (`desiredString(p.Desired, "function")`) MIGRATE to `Step.Function` (or cross it with the
    Desired and block on a mismatch). `specProbe` is STILL needed to build the `Verify` of the step type, but it no longer has to guess:
    the Spec it records now carries `Function`, so a pending step is matched with its builder by Kind + Function + Desired. Empty
    `Function` on a function kind: block with a clear message.
  - **R4 (`recover/rollback_plan.go:117-173`, `rollback_exec.go:99-202`, `closePending`)**: pending `UPDATE_CODE`,
    `UPDATE_PUBLISHED_CONFIG`, `PUBLISH_VERSION`, `CREATE_FUNCTION` (and the rest of the function kinds) are resolved and reverted by
    `Step.Function`, no longer by unmarshalling `Desired`; `UPDATE_CODE` / `UPDATE_PUBLISHED_CONFIG` stop being rejected for lacking a
    function in Desired. The readers that today take the function from the Desired of `UPDATE_ALIAS`, `CREATE_FUNCTION`, `DELETE_FUNCTION`
    and `UPDATE_UNPUBLISHED_FIELD` (`readLedger`, `rollback_plan.go:96`, and the `json.Unmarshal(s.Desired, ...)` at `rollback_plan.go:117-173`)
    MIGRATE to `Step.Function` too (or cross it with the Desired and block on a mismatch).
  - **G1-B**: the executor already knows the function of each step it builds; it only has to keep passing it in `Spec.Function`. No new
    parameter. (Row-level `FunctionRow` is unchanged.)
  - **X2**: nothing (Verify closures are built per function by the step type).
  - **X4 obligation (do not edit X4 here)**: `steps/runtime/runtime.go:530` `resourceName(arn)` returns the suffix after the LAST `:`; with a
    qualified ARN (`...:function:name:alias`) it would return the alias, not the function. Today `TagResource` uses the unqualified ARN, so it
    does not materialize. X4 and G1 must guarantee an UNQUALIFIED function ARN for the tag steps (the engine now refuses a `Function` with `:`,
    so the mistake would fail loudly as `ErrInvalidSpec` before writing anything).
  - **X3 / X4 / X5 / X6 / X8**: nothing to change if `Spec.Function` is set, and it is: X3 `steps/lambda/steps.go:177-178` (`fn`), X4
    `steps/runtime/runtime.go:157-159` (`spec(function, ...)`, tags use `resourceName(arn)`), X5 `steps/lifecycle/create.go:167-170` and
    `delete.go:92-94` (`in.Name`), X6 `steps/alias/steps.go:146,343,412,511` (`p.Function` / `m.Function`), X8 `steps/triggers/triggers.go:341,366`
    (`in.Function`). `steps/iam/iam.go:207` and `steps/httpapi/httpapi.go:213,262` leave it empty on purpose (global). Anyone who adds a
    function-scoped step must set `Spec.Function`.
  - **Mandatory test, owed by the authors of R3 and R4** (not done here): two functions with the same Desired, a cut with an open INTENT in the
    `UPDATE_CODE` of one: the resume / rollback acts ONLY on that function and the other is untouched. The engine half (the ledger
    identifies the function without ambiguity) is tested in X1 (`engine` tests of contract-14).
- **Engine and TAKEOVER rows (same round, X1)**: `Engine.Last()` and the gate ignore `TAKEOVER` rows (R2 writes a TAKEOVER CONFIRMED
  after an INTENT/UNKNOWN step; the engine used to take it as the last step, answered "nothing to resolve" and ran a new step with the
  INTENT still open). `New` reads the last non-TAKEOVER row. `Next()` keeps counting AFTER the TAKEOVER row (it never reuses its sequence number: R2 and R3
  depend on that). Tested: one TAKEOVER, two in a row, only TAKEOVER rows, TAKEOVER behind a FAILED step. **The workarounds of R3 (`ledgerUpTo`) and R4 (`closePending`) are NOT neutral (found with a merge test of the new X1 into
origin/rd/r3-resume 6685078 and origin/rd/r4-rollback 9a8fd87: both pass with X1 8cb15a5 and FAIL with the TAKEOVER fix).** They relied on the
TAKEOVER row being the engine's last step: it made the gate pass. R3: `TestResumeTelemetry`, `TestResumeFinishesABlockedDeploy`,
`TestResumeFencesTheOldProcess`, `TestErrResumeRequiredIsAnsweredByResume` fail with "the previous step is not CONFIRMED: step 3 is FAILED":
after `resolvePending` closes a pending step FAILED (verify: not applied), the re-run is the "explicit retry of a step verify found not
applied" and must set `Spec.AfterFailed` (the TAKEOVER row used to hide the FAILED). R4: `TestRollbackResolvesAnAliasMoveLeftPendingBeforeDeciding`,
`TestRollbackClosesAValidationLeftPendingFailedNeverPassed`, `TestRollbackResolvesAPendingFieldAndDeleteAndAPI`,
`TestClosePendingEmitsTheVerifySpanAndEvent` fail with "step N is INTENT/UNKNOWN": the engine built in `recover/rollback_kit.go:41` reads the
ledger before `closePending` (`rollback_exec.go:114`) closes the step, so its `last` is still the pending step; with the fix R4 can drop
`closePending` and use `Engine.Resolve` (it now finds the pending step behind the TAKEOVER row) or build the engine after closing. Owed by the
authors of R3 and R4 when they merge the new X1; nothing is changed in R3/R4 here.

## Op release SHA (rd/k0-contract-14, DEV-897, H2)

Decision of Nico. **Why.** The package pins the code and the configuration of the functions. The policy that `resume` applies (IAM,
HTTP API, healthchecks, rollout flags) comes from the checkout `resume` runs from. The manual `recover` workflow on a newer `main` would
reconcile IAM and the HTTP API with the NEW desired state and the functions with the OLD package. So the op records the commit that
created it, and `resume` only runs from that commit.

- **Field**: `model.Op.ReleaseSHA` (`json:"releaseSha,omitempty"`, `dynamodbav:"releaseSha,omitempty"`). Name by evidence: the model already
  spells acronyms as `baselineSha256` / `leaseRunId` (camelCase, no all-caps), and the manifest already has `releaseId` (a CI release id,
  telemetry only: `GITHUB_SHA` today feeds `run.Input.ReleaseID`, `deploy.release.id`); `releaseSha` is explicit that it is the commit.
- **Writer**: whoever CREATES the OP row, in the same write that reserves the service, with the commit that is checked out for the deploy: `DEPLOY_COMMIT` (exported by the CI action from `git rev-parse HEAD`) and, without it, `GITHUB_SHA` (the commit the workflow was launched from, which is NOT the deployed one when a run deploys an explicit version; a malformed `DEPLOY_COMMIT` is refused, never replaced). Written once, NEVER
  modified (no `Set("releaseSha", ...)` anywhere). Only two places create an OP row:
  - the deploy reservation (G1): `run/session.go:397-401` (`acquire`, the `model.Op{...}` that goes in the same transaction as
    `AcquireWrite`, origin/rd/integration-preview 8c6a0bc);
  - the onboarding (S6/G1): `store/onboard.go:84-96` (`FinishOnboardWrites`, which creates `OP#op-0`; there is no OP at the reservation
    `ReserveOnboardWrite` `store/onboard.go:61`). It needs a new parameter or field for the SHA; the caller is `run/onboard.go:175`, whose
    `OnboardInput` (`run/onboard.go:62-78`) must carry it.
- **Source and validation**: `internal/actions/deploy/recovery.go:194-212` (`owner()` / `input()`) already reads `GITHUB_RUN_ID` and
  `GITHUB_RUN_ATTEMPT` and refuses without them ("the recoverable mode runs in CI"); today `GITHUB_SHA` is read as optional telemetry
  (`recovery.go:212`, `cmd/commands/deploy/recovery.go:49`). Rule: `GITHUB_SHA` is REQUIRED in recoverable mode, like the other CI
  variables. If it is missing or is not 40 lowercase hex characters (64 for a SHA-256 repository), the deploy is rejected BEFORE reserving
  (no STATE or OP written), with the same style of message ("the recoverable mode runs in CI: GITHUB_SHA is missing or not a commit SHA").
  Same for `onboard`.
- **Other commands write nothing**: `resume`, `rollback` (same op, direction ROLLBACK), `cancel`, `takeover`, `adopt`, `reauthorize` do not
  create OP rows; they update the existing one and must not touch `releaseSha`. If one ever creates an OP it states its own SHA the same way.
- **Empty** means an op from before the field, or created without it (not possible after this contract). **No fallback**: `resume` refuses.
- **Rule for `resume` (R3 implements it; here it is only the obligation)**: before ANY write (no lease, no row, no AWS call), compare
  `GITHUB_SHA` with `Op.ReleaseSHA` of the active op. Different, or the op's one is empty: refuse, writing nothing, with a message that says
  FROM WHICH SHA to run it (the op's SHA; no secret values, the SHA is not one), e.g. "this operation was created from commit <op sha>;
  run resume from that commit (the workflow must check it out)". An empty one says that the op has no recorded commit and cannot be resumed
  (way out: rollback R4, or adopt R5). Entry point: `run/resume.go:72` (`Resume`) / `resumeOp` (`run/resume.go:195`, origin/rd/r3-resume e5eb131).
  Mandatory tests (R3): (1) different SHA: refused, nothing written (assert zero writes and no AWS calls) and the message names the op's
  SHA; (2) same SHA: proceeds; (3) empty `ReleaseSHA`: refused. The check of the SHA comes BEFORE the takeover of the lease.
- **Interrupted onboarding**: it has no OP (see "Onboarding interrumpido"), so there is no SHA to compare. `resumeOnboarding`
  (`run/resume_onboard.go:33`) is not covered by this rule; the onboarding observes AWS and writes a baseline and applies no policy from the
  checkout. The OP it finally creates gets the SHA of the process that finishes it.
- **Impact by task**:
  - **G1 / G1-B**: `run/session.go:397-401` adds `ReleaseSHA: <GITHUB_SHA>` to the `model.Op`; `run.Input` gets a (validated) `ReleaseSHA`
    next to the telemetry-only `ReleaseID` (`run/session.go:50-51`); `internal/actions/deploy/recovery.go:194-212` validates it before reserving.
    `run/onboard.go:62-78,175` for the onboarding.
  - **S3 / store**: `model.Op` is not built in S3 (`ResolveRequest`); only `store/onboard.go:84-96` (S6) builds one besides G1.
  - **R3**: the check above. **R6 / status**: shows the SHA of the op (`recover/status.go:203`, the `StatusOp` next to `PackageRef`, origin/rd/r6-status-cancel).
  - **R4 (rollback)**: recommendation, NO. Evidence (origin/rd/r4-rollback `recover/rollback_exec.go`): it reverts from the ledger and from the
    baseline of the op (aliases, fields, the previous deployment of the HTTP API `RestoreStage` at line 460 from `state.ActiveOperationID`,
    deletes what the op created); it does not rebuild IAM or the HTTP API from the checkout (`rollback_exec.go:558-559`: the IAM the deploy
    added stays). The only checkout input is the informative healthcheck after the aliases (`healthchecks`, line 55), which does not decide
    the result. A rollback from a newer checkout is the intended way out when the SHA of the op cannot be reproduced.
  - **R5 (adopt, `--adopt-drift`)**: NO; it accepts AWS as it is and applies nothing from the checkout.
  - **T2 / runbooks**: document the message of `resume` and that the way out when that SHA cannot be run is rollback or adopt.
  - **Telemetry**: no new name; optional request to O0 (not invented here): an attribute for the op SHA on `deploy`.
- **Compatibility**: additive and `omitempty`; tests `TestOpReleaseSHARoundTripOmitAndOldRow` (model: dynamodbav and json round trip, omitempty, old row).

## Exit code table (G1-B, reserved 6)

One set of numbers for CI across deploy, resume and rollback (`run/result.go`): 0 `ExitOK`, 1 `ExitFailed`, 2 `ExitBlocked`,
3 `ExitNotDeployed` (ROLLED_BACK, ADOPTED or CANCELLED: the package is not live), 4 `ExitInProgress`, 5 `ExitBusy`, and
**6 `ExitRollbackUnhealthy`, reserved for `rollback`**: the rollback closed ROLLED_BACK but a restored function failed its informative
healthcheck. `run` defines the constant so the number is never reused; no deploy or resume path returns it and `ExitCodeOf` never maps a
status to it. `cmd/commands/rollback` (R4) defines the same constant and `TestExitCodesMatchRun` pins the parity.

`ErrOnboardBusy` (the loser of two first deploys of a just-migrated service, CH-04.9) maps to the same answer as `ErrBusy`: Report.Result
`BUSY`, exit 5 (`run/result.go` `reportOfError`).

## Delete plan cut at a re-executable step (rd/k0-contract-14, H3)

Accepted for the MVP (Nico). A plan that deletes functions and was cut at a re-executable step whose close is FAILED (`PREFLIGHT`,
`VALIDATE_STAGE`, `VALIDATE_SERVICE`, `ENSURE_IAM`, `RECONCILE_HTTP_API`, `SYNC_TRIGGERS`) CANNOT be finished forward: the forward delete
and the trigger steps of X5 and X8 require every step of the ledger to be CONFIRMED (`steps/lifecycle/delete.go:115-129`,
`steps/triggers/triggers.go:388-402`: `ErrLedgerNotClean` / `ErrValidationPending`), and a closed step is never modified, so the FAILED
row stays. The op ends BLOCKED. The way out is rollback (R4) or adopt (R5), never a forward resume. There is NO contract change in X5 or X8
in the MVP (relaxing the gate for a retried re-executable step is post-MVP). R3 must not try to run a delete after such a FAILED step, and
the emergency runbook (T2, written separately) documents the exits.

## Resume does not skip to the validation unless AWS proves the rollout

`resume` treats a `VALIDATE_SERVICE` row in the ledger as "the steps before it were done" and does not repeat them. The forward run's own
restore writes such a row after it puts an alias back on the previous version (X6 records it on purpose; rollback uses it), so the row alone does not
prove the rollout. `resume` therefore refuses to skip to the validation unless both hold: (1) for every function that has an `UPDATE_ALIAS` in the plan, the ledger has a
CONFIRMED `PUBLISH_VERSION` row (the last one is the version this operation published; a reused publish leaves its row too, the restore never writes
one) and the alias currently has no weighted split and serves exactly that version, which is not the baseline version of the function; a function with no
such row, an alias on another version (the baseline, or a third one somebody set), a split or a missing alias all fail; (2) no step before the validation
ended FAILED without a later CONFIRMED row of the same kind and function (a row `resume` itself closed FAILED without reading AWS, "superseded", is run again
and is followed by one; `PREFLIGHT`, `VALIDATE_STAGE` and `VALIDATE_SERVICE` are exempt because `resume` runs them again behind their own FAILED row, and a
validation without a CONFIRMED passed row is run again). Otherwise the operation BLOCKS `MANUAL_INTERVENTION` (exit 2) before any step runs, writing only
what the block writes, and the exits are `rollback` or `adopt`, never a forward re-run from that ledger. When it goes on, the version each function's alias
must serve is taken from that `PUBLISH_VERSION` result (not from the alias), so the final check also compares against what this operation published. No
contract or persisted field changes (`run/resume_exec.go`, `checkRolloutProven`, `publishedVersions`). A process killed after a forward validation that passed, with the aliases on the new version, is still
finished by `resume`.

## Package layout

| Package | Owner | Content |
|---|---|---|
| `internal/recovery` | K0 | opt-in config, `Activate`, `ErrNotImplemented` |
| `internal/recovery/model` | K0 | rows, enums, keys, `Snapshot`, `Manifest` |
| `internal/recovery/awsapi` | K0 | small AWS client interfaces (DynamoDB, S3, Lambda reader/writer, CloudFormation, GitHub) |
| `internal/recovery/fault` | K0 (B2 implements) | fault hook contract (see below) |
| `internal/recovery/store` | S1, then S2, S3, S5, S7 | `Store` + DynamoDB implementation |
| `internal/recovery/baseline` | S4 | `Baseline` + S3 implementation |
| `internal/recovery/pkgstore` | P1, P2 | upload, download, verify packages and manifest |
| `internal/recovery/observe` | L1 | AWS to `Snapshot` |
| `internal/recovery/planner` | L2-L5 | classification, drift, generations, IAM rule |
| `internal/recovery/engine` | X1, X2 | step engine and verification |
| `internal/recovery/steps/<type>` | X3-X9 | one subpackage per step family |
| `internal/recovery/run` | G1 | full orchestration |
| `internal/recovery/recover` | R1-R6 | status, cancel, takeover, resume, rollback, adopt, reauthorize |
| `internal/recovery/testkit` | B1, B2 | fakes, fault injector, DynamoDB fake or Local |
| `cmd/commands/<cmd>` | K0 stubs, each R fills | prepare, status, cancel, takeover, resume, rollback, adopt, reauthorize |

Adjustments to PLAN section 4: added `internal/recovery/awsapi` (client interfaces need a home both the real code and
the testkit can import without a cycle) and `internal/recovery/fault` (the engine's hook call sites are untagged
production code, so the hook contract cannot live in testkit). `deploy` and `plan` are still registered in `main.go`;
the new stubs are registered in `cmd/commands/root.go`. The per-package interfaces (`Store`, `Baseline`,
`PackageStore`, `Observer`, `Planner`, `Engine`, `Runner`, `Recoverer`, `Kit`) are intentionally empty: the owning
task defines the methods.

## DynamoDB keys (one table, one partition per service and stage)

```
PK = SERVICE#<acct>#<region>#<service>#<stage>
SK = STATE                          service state and lease
SK = REQUEST#<hash>                 makes a deploy request idempotent
SK = OP#<id>                        a deploy (or rollback, onboard, adopt)
SK = OP#<id>#FUNCTION#<fn>          one function of that op
SK = OP#<id>#STEP#<%012d>           one recorded step
```

No global item, no secondary indexes, no Streams, no TTL. Large documents go to S3; DynamoDB holds the path and hash.
Helpers: `model.PartitionKey`, `RequestSK`, `OpSK`, `FunctionSK`, `StepSK`, `StepPrefix`, `FunctionPrefix`.
Secret VALUES are never stored: only references (name and version in SSM or Secrets Manager) and, for the `secrets` block of a service
(SYNC_SECRETS, see below), the NAMES of keys. Not a value, and not a hash or any other function of a value (a hash of a low entropy value
such as a flag or a port can be reversed).

## Fields (copied from SPEC #campos)

### STATE (one per service and stage)

| Field | What it is | Why it exists | Example |
|---|---|---|---|
| availability | AVAILABLE (free), BUSY (a deploy is running), BLOCKED (a deploy stopped half way) | first thing a deploy checks; without it a new merge could start over a half-done deploy | BUSY |
| generation | closed deploys; +1 per close | detects stale plans: if another deploy closed since the package was prepared, the plan is rejected | 12 to 13 |
| baselineRef | S3 link to the last good state (version and config per function): the EXACT content-addressed key (contract-13) | where a rollback goes back to; the only way to locate the baseline | s3://.../baselines/svc/dev/12-<sha256>.json |
| activeOperationId | deploy occupying the service; empty when free | the "busy" message names it; resume and rollback know which op without an id | op-X |
| leaseOwner | process holding the lease (each execution has its own id) | renewals check it is still ours; shows who is working | exec-1 |
| leaseEpoch | lease turn number; +1 each time someone takes it (3 to 4 on start, 4 to 5 on takeover) | fencing: a replaced process writes with an old turn and is rejected; expiry time alone is not enough. Protects DynamoDB only; Lambda is covered by RevisionId | 4 |
| leaseExpiresAt | when the lease expires if nobody renews; lasts 5 min, renewed every minute | detects silent processes; the process stops writing with less than 30 s left | 10:05 |
| leaseRunId | GitHub job and attempt of the lease holder | proof the previous process ended: takeover asks GitHub about this run | 4821/1 |

### REQUEST#<hash> (one per deploy request; hash comes from the package and the service)

| Field | What it is | Why it exists | Example |
|---|---|---|---|
| operationId | the deploy created for this request | a re-run brings the same hash, finds this row and resumes that deploy instead of opening another | op-X |

### OP#<id> (one per operation)

| Field | What it is | Why it exists | Example |
|---|---|---|---|
| kind | operation type (DEPLOY, ONBOARD, ADOPT) | defines the rules and allows history filtering | DEPLOY |
| status | PENDING, RUNNING, BLOCKED, ROLLING_BACK, SUCCEEDED, ROLLED_BACK, CANCELLED, ADOPTED, FAILED | shown by status, Slack and the job summary; decides which commands are allowed | RUNNING |
| phase | what it is doing inside the status (reading AWS, updating code, updating config, validating, restoring...) | says where to resume without walking every step | UPDATING_CODE |
| direction | FORWARD (applying) or ROLLBACK (going back); never back to FORWARD | a re-run cannot re-apply the package after a rollback was decided | FORWARD |
| revision | change counter of this row; each write states the value it read and bumps it by 1 | two writes that read the same revision: only the first wins. Differs from leaseEpoch, which stops a process that is no longer the owner | 1 to 2 |
| baseGeneration | service generation when the package was prepared | compared with STATE.generation; mismatch means stale plan and needs reauthorize | 12 |
| packageRef | S3 link to the package | every retry uses exactly the same package, no rebuild | s3://.../manifest.json |
| releaseSha | (contract-14) the commit (`GITHUB_SHA`) of the checkout that created the op; written once at creation, never modified; empty in an op from before the field | `resume` runs only from that same SHA, because the policy (IAM, HTTP API, healthchecks, rollout flags) comes from the checkout and not from the package | 0123456789abcdef0123456789abcdef01234567 |
| releaseVersion | the release version (`DEPLOY_VERSION`, or `APP_VERSION`) of the deploy that created the op, trimmed; written once at creation, never modified; absent when the deploy had none and in an op from before the field (additive, no migration) | the rollback outcome reads it from the op that closed the generation the rolled back deploy started from, to fill `previousVersion` | v1.2.3 |
| actor | who started the deploy that created the op: `GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR`, trimmed, one plain line of at most 128 bytes; written once at creation. Also used by EXIT ops with its own meaning (who ran it). Absent when the CI exported none and in an op from before the field (additive, no migration) | `status` shows it as `live.actor`: who to ask before overwriting a version in dev. A GitHub login, never an email | octocat |
| branch | the branch being deployed (`DEPLOY_BRANCH`, exported by the CI), trimmed, at most 255 bytes; written once at creation. It is only `DEPLOY_BRANCH`: a manual redeploy runs its workflow from main and the branch it deploys is an input, so `GITHUB_REF_NAME` would name the wrong one. Absent when not exported and in an op from before the field | `live.branch` | feat/live-owner |
| trigger | what started the deploy (`DEPLOY_TRIGGER`: `manual`, `merge`, `tag` or `recover`); written once at creation. Any other value is not recorded and never fails the deploy. Absent when not exported and in an op from before the field | `live.trigger` | manual |
| rolledBackBy | who ran the `rollback` or `revert` command that closed the operation (`GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR`), trimmed, written by the close transaction; absent when the deploy rolled itself back, when the CI exported no actor and in an op from before the field (additive) | `live.rolledBackBy` | carol |
| closedAt | when the operation closed into `closedGeneration` (epoch milliseconds, UTC), written by the close transaction (deploy, resume, rollback, revert and adopt closes). Absent in an op closed before the field and in ops that close without raising the generation | `live.finishedAt` | 1765708200000 |
| blockReason | why it blocked, as a code | Slack and status translate it to words and a suggested command | AWS_RESULT_UNKNOWN |
| blockedStep | step where it blocked (contract-15: with several open steps, the one with the LOWEST seq) | leads straight to the doubtful step | 2 |
| failReason / failedStep | only if it ended FAILED: why (`VERIFIED_NOT_APPLIED`) and the ledger step to blame (contract-15: with several failures, the LOWEST seq; the others are warnings) | tells `status` and CI why the deploy failed without changing anything; a FAILED op has no `closedGeneration` | VERIFIED_NOT_APPLIED / 9 |
| closedGeneration | generation left at close | ties each deploy to the baseline it produced, for audit | 13 |
| blockedAt | when it blocked, epoch milliseconds (UTC), written with blockReason; absent in rows from before the field (`status --blocked` shows it as `since`) | tells how long a service has been blocked (C4 alert age) | 1700000000123 |
| blockDetail | one line of what blocked it, bounded to 600 bytes, written with blockReason; for `DRIFT` it names function, field, old and new value of the first three changes (env values never); absent in rows from before the field | a later run that finds the service blocked says it is a drift and what changed, instead of "resume or roll back" | `2 field(s) changed outside draft-deploy: launchgame alias.routing 1331=1 → 1332=1` |
| cancelActor / cancelReason | who canceled and why; only if it ended CANCELLED. The actor is a hash or a role, never a name or email; the reason is short and without PII | cancel signs the closure for audit (R6); written in the same fenced transaction that closes the op as CANCELLED, never on a refusal | sha256:0123456789abcdef / stuck deploy |
| adoptActor / adoptReason | who adopted and why; only if it ended ADOPTED | adopt accepts AWS as is; this signs it for audit | role/platform-oncall |
| iamRemovalActor / iamRemovalReason | (DEV-904) who ran `deploy --allow-iam-removal` and why; written in the OP update that moves it to RUNNING, before the first step, and only when the deploy found something to remove (a flag with nothing to remove leaves no trace). `resume` has no flag: it reads the authorization from these fields. The actor is a hash or a role, never a name or email; the reason is one plain line of at most 512 bytes, validated like an adopt reason | the reason of a permission removal outlives the CI logs | sha256:0123456789abcdef / s3:PutObject is not used since v12 |
| secretsSyncName | the Secrets Manager secret a deploy with a `secrets` block syncs; written in the OP update that moves it to RUNNING, before the first step, only when the plan has a SYNC_SECRETS step. `resume` reads no EJSON file of its own: this field is what makes it plan the step again, so the pending step is resolved by reading the secret | a process that died around the write can be finished | dev/svc |
| secretsDeletedFrom / secretsDeletedKeys / secretsPrunePreviousVersion / secretsPruneVersion | written after the rollout, when the keys that left the EJSON file were deleted from the secret: the secret, a JSON array of key NAMES (never values), and the secret versions around the deletion. They feed the warning of `rollback` and `revert` and the command that restores the previous version | the keys a release deleted can be named and restored | dev/svc / ["OLD_KEY"] / v2 / v3 |

ONBOARD ops additionally carry `observedRef` (`s3://.../observed-op-0.json`, the photo of AWS).

### OP#<id>#FUNCTION#<fn> (one per function of the op)

| Field | What it is | Why it exists | Example |
|---|---|---|---|
| classification | what the function needs: nothing, code, config, both, create, delete, or drift | decides which steps are built and in what order (create first, delete last); untouched functions are not changed; drift blocks before touching AWS | CODE_AND_CONFIG |

### OP#<id>#STEP#<n> (one per step; never modified once closed, a retry creates a new step)

| Field | What it is | Why it exists | Example |
|---|---|---|---|
| kind | what the step does (update code, update config, move alias, validate, take over, adopt...) | on resume it says what to ask AWS to know if it was applied; an UPDATE_ALIAS is verified by reading the alias | UPDATE_ALIAS |
| desired | what AWS was asked | compared with what AWS has now: if equal, the step was applied even if nobody confirmed | live: v42 100% |
| status | INTENT (recorded before calling AWS), UNKNOWN (not known if AWS applied it), CONFIRMED (applied and verified), FAILED (AWS rejected) | the ledger; INTENT is written before the call so any cut leaves a trace; never start a step without the previous CONFIRMED (of its lane, contract-15) | INTENT |
| function | (contract-14) the plain name of the Lambda function the step is about; empty for a global step | R3/R4 match a pending step with its function by this field, never by guessing from `desired` (two functions can share the same desired) | api |
| executionId | which process did the step | after a takeover, separates what each process did | exec-1 |
| result | what a validation measured | shows with numbers why it passed or rolled back | errores v42 0.0% |
| previousOwner / confirmedBy | on a TAKEOVER: who lost the lease and proof it had ended | records the takeover happened with the previous process finished | exec-1, run 4821/1 completed |
| observedRef / actor / reason | on an ADOPT: photo of AWS, who, why | the photo becomes the new baseline; who and why for audit | role/platform-oncall |

(`model.Step` also records `leaseEpoch`, the turn under which the step was written, for fencing audits.)

### Counters

| Counter | Counts | Protects against |
|---|---|---|
| generation | closed deploys of the service; +1 per close | a package prepared against an old state being applied without reauthorize |
| revision | changes within one row | two writes of the same op overwriting each other |
| leaseEpoch | times someone took the lease | a replaced process still writing |

None of them is a Lambda version.

### Enums

- Op status: `PENDING RUNNING BLOCKED ROLLING_BACK SUCCEEDED ROLLED_BACK CANCELLED ADOPTED FAILED`. Final: the last five.
  FAILED (contract-12) is the only failure that does not block: it is reserved for a forward deploy that ended with NO
  traffic change (see "OP FAILED"), and it is written ONLY by `store.CloseFailed` (generation and baseline untouched, service
  AVAILABLE; `$LATEST`/configuration are not reverted). Every other failure leaves the op BLOCKED until someone decides. The full
  contract is in rd/k0-contract-12.
- Fail reason (`model.FailReason`): `VERIFIED_NOT_APPLIED` (the only one).
- Block reason: `DRIFT UNSUPPORTED_CHANGE AWS_RESULT_UNKNOWN AWS_ERROR CHECK_FAILED LEASE_LOST ARTIFACT_UNAVAILABLE INCOMPATIBLE_EXECUTOR CODE_STORAGE_QUOTA MANUAL_INTERVENTION`.
  Which one a failed DynamoDB write gets is in "DynamoDB writes: retry and block reasons".
- Function class: `NOOP CODE_ONLY CONFIG_ONLY CODE_AND_CONFIG CREATE DELETE DRIFT UNSUPPORTED_CHANGE`.
  A function whose alias already serves the desired code but that publishes a version for a configuration change is
  planned CODE_AND_CONFIG, with UPDATE_CODE, when `$LATEST` holds other code (a revert moves the aliases and leaves the
  code of the reverted deploy there): the publish snapshots `$LATEST`. A function that publishes nothing is not touched.
- Manifest field action: `SET REMOVE (only when explicit) PRESERVE`.
- Step kinds (`model.StepKind`): CREATE_FUNCTION, UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION,
  UPDATE_UNPUBLISHED_FIELD, PREFLIGHT, UPDATE_ALIAS, VALIDATE_STAGE, VALIDATE_SERVICE, ENSURE_IAM, SYNC_SECRETS,
  RECONCILE_HTTP_API, SYNC_TRIGGERS, DELETE_FUNCTION, TAKEOVER, ADOPT. New kinds are added here by K0 only.

## Conventions that parallel tasks rely on

- **Timestamps**: the SPEC shows only illustrative times (`10:05`) and fixes no format. K0 fixes **epoch milliseconds
  (UTC) as `int64`** for every time compared in a condition. `STATE.leaseExpiresAt` is `int64` (omitted when zero).
  Never `time.Time` (attributevalue would encode it as an RFC3339 string and zero values are not omitted).
- **Step numbers**: `n` is `int64` starting at **1**; step 0 does not exist. The step engine (X1) assigns them,
  sequentially per OP (contract-15: one global sequence with no gaps, allocated in-process under the write gate and the lease, even when
  lanes run in parallel). Hence `OP.blockedStep` and `OP.closedGeneration` with `omitempty` are valid (0 means unset).
- **`Step.Desired` / `Step.Result`**: canonical JSON (object keys sorted, no insignificant whitespace) so X2 compares
  desired against AWS in a stable way. Integers are written without decimals or exponent (`100`, not `100.0`);
  slices keep an order defined by the emitter (the emitter must sort anything that is semantically a set, such as
  layers or tags, before serializing; the comparer never re-sorts).
- **REQUEST idempotency**: create `REQUEST#<hash>` with `attribute_not_exists(PK)`. The loser of the race reads the
  row (consistent read, rule 4), finds `operationId` and resumes or reports "already running in run X"; it never
  opens a second OP.
- **`leaseRunId`**: `<runID>/<attempt>` with both parts decimal integers (e.g. `4821/1`), parseable into the
  `RunAttemptStatus(ctx, repo, runID, attempt)` arguments of `awsapi.GitHub`.
- **StepKind provenance**: verbatim from the SPEC: `UPDATE_PUBLISHED_CONFIG`, `PREFLIGHT`, `UPDATE_ALIAS`,
  `VALIDATE_STAGE`, `VALIDATE_SERVICE`, `UPDATE_CODE`, `TAKEOVER`, `ADOPT` (and `ENSURE_IAM`, `RECONCILE_HTTP_API`,
  `SYNC_TRIGGERS` from SPEC #abiertos, "Abierto 2", and task X8). Proposed by K0: `CREATE_FUNCTION`, `PUBLISH_VERSION`,
  `UPDATE_UNPUBLISHED_FIELD`, `DELETE_FUNCTION`.
- **Change rule**: `awsapi` and the enums/kinds are contract. A task that needs a new method or kind asks for it in its
  report; the orchestrator applies it in `rd/k0-contract-<n>`. Nobody else edits them.

## Lease

- Duration 5 min, renewed every 1 min.
- With less than 30 s left the process stops writing (clock skew margin).
- Expiry does not prove the previous process died: takeover asks GitHub about `leaseRunId`; if GitHub cannot answer,
  it does not take over.
- Every write carries `leaseEpoch` and is accepted only if it is still the current one.
- Two guards (G1, X1): `Lease.Guard`/`GuardAt` say "the lease is current with at least 30 s left"; they go right before
  every call to AWS (exactly 30 s left still passes; "less than 30 s" stops). `Lease.GuardWrite` only says "not lost, not
  released", and it is what DynamoDB writes through `Lease.Transact`/`TransactState` use: there the fence (a `Check` of
  `leaseOwner` and `leaseEpoch` on STATE inside the transaction) decides, not the clock. Never use `GuardWrite` as
  "the lease is valid" before calling AWS.

## Step state machine

```
INTENT --(no answer)--> UNKNOWN --(read AWS: applied)--> CONFIRMED
  |                        |
  |                        +--(read AWS: not applied / rejected)--> FAILED
  +--(AWS answered ok)----------------------------------> CONFIRMED
  +--(AWS rejected)-------------------------------------> FAILED
```

- INTENT is written before calling AWS; the result is written after.
- CONFIRMED and FAILED are closed: the step is never modified again; a retry is a new step.
- A step never starts without the previous step OF ITS LANE CONFIRMED (contract-15: a lane is `Step.function`; a global step, with empty function,
  needs every lane closed; see "Contract adjustment (contract-15)"). With one function, or with `--concurrency 1`, the lane is the whole operation and this is the old rule.
- `model.StepStatus.CanTransitionTo` encodes it. If the process dies, the step stays INTENT and the lease expires by itself.

## DynamoDB writes: retry and block reasons

Every conditional write to the state table is retried when it fails with a transient error, with the same policy, and the
block reason says what is really pending.

- **One policy.** `engine.Policy` (the default): exponential backoff with equal jitter, base 200 ms, cap 20 s, at most 6 attempts in
  all (`engine.DefaultMaxAttempts`). A failure is transient (`engine.RetryableWrite`) when it is throttling
  (`ProvisionedThroughputExceeded`, or a transaction canceled with `ThrottlingError`), a transaction conflict, a timeout, a 5xx or a lost
  response. After the last attempt the error wraps `engine.ErrWriteRetriesExhausted` and the last error (so its class is still the
  class of the failure).
- **Who retries.** The ledger writes (INTENT, and the write that closes a step) are retried by the engine. Every other conditional
  write goes through ONE wrapper, `run.retryWrite` (`run/write_retry.go`), which uses `engine.Policy.RunWrite`: the reservation
  (STATE + OP + REQUEST), the FUNCTION rows of the plan, the alias baselines and the OP status/phase before the first alias moves, the
  close of the operation (also the one of a resumed op), and the unblock of a resumed op. The `CloseFailed` of a failed op goes through the same wrapper
  (no exception); only the onboarding keeps `maxUnknownRetries` (re-send on a lost response only, it has no clock).
- **Own writes.** A resend of a write that had landed and whose response was lost is safe: the store judges every resend with the
  own-write criterion (race rule 4, `store.Transact`/`replayOfOurs`) and reports success (`WriteInfo.OwnReplay`, `db.own_write`
  implies `db.condition_failed`), so no row is written twice and nothing blocks. The fence does not change: the `Check` on STATE is
  still part of the same transaction, so a write of a process that lost the lease is refused. A condition that fails and is not provably
  our own write comes back as `ErrConditionFailed` / `ErrTransactionCanceled` (for example, another deploy took the service), a lost
  lease as `ErrLeaseLost`; neither is ever retried.
- **When the attempts run out.** The reservation: the deploy fails (FAILED report, exit 1) having touched nothing. The INTENT of a step: see
  "OP FAILED", third case. Any other write: the op BLOCKS and `resume` finishes it (the FUNCTION rows are the exception: the plan was never
  completed, `resume` refuses ("never completed its plan") and the way out is `adopt`, even though the suggested command of `AWS_ERROR` is `resume`).
- **Block reason of a failed write** (`run.blockReasonOf`; the closed catalog has no reason about the table itself, so no reason was added). The
  rule in this order of precedence, after the lease reasons: a step that may or may not have been applied (UNKNOWN or INTENT open) is
  `AWS_RESULT_UNKNOWN`, and that includes the write that closes a step (CONFIRMED, FAILED, UNKNOWN) when it ran out of retries, because the Lambda call was
  made, whatever the form of the failure (timeout, 5xx or throttling: it used to be `AWS_ERROR` for throttling). When the failing call was DynamoDB itself and
  no Lambda call is pending (the INTENT of a step, which is written before the call, the reservation, the FUNCTION rows, the baselines, the OP
  phase, the close of the operation) the reason is `AWS_ERROR` ("AWS rejected a call, or the retries ran out") for every form of the failure,
  not `AWS_RESULT_UNKNOWN`: nothing was sent to Lambda, so no result is unknown. The engine marks the two cases with `engine.WriteError{Seq,
  Intent}`, which wraps the write error. The rule lives in ONE function, `recover.BlockReasonOfWriteFailure`, used by `run.blockReasonOf` (deploy and resume)
  and by rollback.

## The five race rules (implemented by the `store` layer)

1. Every write is conditional.
2. Every change to STATE together with another row is one transaction (reserve, block, takeover, adopt and close all
   write their rows in a single transaction).
3. Reads that decide anything are strongly consistent (`ConsistentRead`).
4. When a condition fails, check whether the write was our own before giving up (`ReturnValuesOnConditionCheckFailure`
   returns the row as it is; if owner and epoch are ours, the write had been applied and we continue).
   Criterion for "own write": on `STATE`, the returned row has `leaseOwner` and `leaseEpoch` equal to the values this
   process wrote; on every other row, `revision` equals the revision this write set. S1 implements this check once,
   in the store, and S2/S3/S5/S7 reuse it so they cannot diverge.
5. Nothing touches AWS before holding the lease.

## Fault injection (contract only; B2 implements)

- Package `internal/recovery/fault`: `Phase` (`before_intent`, `after_intent`, `after_call`, `before_confirm`),
  `Hook`, and `Cut(step, phase) error`, which the engine calls at every phase. The default hook is a no-op.
- `DRAFT_DEPLOY_FAULT_CUT=<step>:<phase>` is read ONLY by a file guarded by the `faultinject` build tag (B2), which
  installs the hook from `init`. The active hook variable is unexported, so no production code can set it.
- Split: `internal/recovery/fault` holds the hook contract (untagged, no-op, called by the engine).
  `internal/recovery/testkit/fault` (B2) holds the client interceptor (throttling, timeout, 5xx, lost response on
  call N) and the code that reads `DRAFT_DEPLOY_FAULT_CUT`, all behind the `faultinject` build tag.
- Guardrail: `TestFaultEnvIsNotReadOutsideFaultinjectFiles` fails if any .go file that is not exempt reads the
  variable. A file is exempt only if its build constraint (`//go:build` or legacy `// +build`, evaluated with
  `go/build/constraint`) can hold only with the `faultinject` tag; `!faultinject` and `faultinject || x` are scanned.
  Covered: `os.Getenv`, `os.LookupEnv`, `syscall.Getenv` with the literal, `EnvCut`, concatenated literals or a
  file-local const. Not covered: `os.Environ`/`syscall.Environ` (the exec package legitimately passes the environment to children), names built at run time, consts from other
  files, `os.ExpandEnv`, cgo, reflection. It is a guardrail against slips, not against adversaries. Its own cases are
  tested on in-memory sources (`TestGuardClassifiesSources`).
- In a production build no code path reads the variable or activates any injector.

## AWS client interfaces

`internal/recovery/awsapi` declares `DynamoDB`, `S3`, `LambdaReader`, `LambdaWriter` (`Lambda` = both),
`CloudFormation` (describe only, for onboarding) and `GitHub` (run attempt status and cancel, for takeover). They list
only the methods used so B1 can fake them and B2 can wrap them; the SDK clients satisfy them directly. Adding a method
is a K0 change.

## Dependencies added

`go.mod` gains `service/dynamodb`, `service/s3` and `service/cloudformation` (the SDK core and smithy-go were bumped
by `go get` as a consequence). No GitHub client library was added: the `GitHub` interface is library-free.

## Contract adjustments after K0 (rd/k0-contract-1)

- `TestRecoveryStubsAreRegisteredAndNotImplemented` became `TestRecoveryCommandsAreRegistered`: it only checks that each
  command is registered, because running a command once its task fills it in would execute real work. A command that is
  still a stub returns `recovery.ErrNotImplemented`; the owner of each command tests the real behaviour.
- `recovery.ResolveBucket` (see Opt-in) lets `prepare` resolve the bucket without a state table.
- `awsapi.LambdaInvoker` adds `Invoke` for the VALIDATE_STAGE / VALIDATE_SERVICE healthchecks. It is not part of
  `awsapi.Lambda`, so fakes written against `Lambda` keep compiling.
- `awsapi.DynamoDBScanner` adds `Scan` for `status --blocked` (R6, C4). It is not part of `awsapi.DynamoDB`, so existing
  fakes keep compiling; the production `*dynamodb.Client` satisfies both.
- `recovery.IdentityResolver` / `recovery.IdentityClientFactory` (contract-8): a `ClientFactory` that also returns
  `Identity(ctx) (account, region, err)`, the pair that forms the partition key (R6's `StatusAWS` has this method). The
  interface is separate, so factories that do not resolve the identity stay `ClientFactory`; no production factory is
  changed here.
- `model.Op` gains `BlockedAt` (epoch ms, with `blockReason`) and `CancelActor`/`CancelReason` (R6); all `omitempty`, so old
  rows read as before. `BlockedAt` is written by R1 (`recover.Block`) together with `blockReason`; the
  `CancelActor`/`CancelReason` pair is written by `cancel` on the CANCELLED close (see "cancel audit fields" below).
- contract-9: `model.OnboardGeneration = 1`; `model.FunctionSnapshot.Latest` (config of `$LATEST`) and `VersionCodeSHA256`
  (code hash per version); `model.PublishedConfig` gains `EphemeralStorageMB`, `Tracing`, `DeadLetter`, `KMSKeyArn`,
  `FileSystemConfigs`, `Logging` and `VPCIPv6AllowedForDualStack` (all `omitempty`). Nobody fills them yet: L1 reads them in a
  later round (obligation of L1: fill `Latest`, `VersionCodeSHA256` and the new `PublishedConfig` fields, and L2/L3 must then
  compare them). `awsapi.CloudWatch` (`GetMetricStatistics`, what X6 uses in `steps/alias`) and `awsapi.LambdaTriggerLister`
  (`ListEventSourceMappings`, X5) are separate interfaces; fakes of the existing ones keep compiling.
- `fault.Install(Hook)` exists only with the `faultinject` build tag (`internal/recovery/fault/install.go`). The
  faultinject implementation in `internal/recovery/testkit/fault` uses it instead of linkname.

## Contract adjustments after wave 1 (rd/k0-contract-2)

- `go.mod` adds `feature/dynamodb/attributevalue` for the store (S1); `TestRowsRoundTripThroughAttributeValue` pins that
  rows marshal with their `dynamodbav` tags and that a zero `leaseExpiresAt` is omitted.
- `awsapi.LambdaAliasLister` (`ListAliases`, for X9 and non-production aliases) and `awsapi.LambdaPermissions`
  (`AddPermission`, `RemovePermission`, guarded by RevisionId in X7). Both are separate from `Lambda`, so existing fakes
  keep compiling; B1 extends its fake when a task needs them.
- `model.FunctionSnapshot` gains `PublishedCodeSHA256` (code hash of the aliased version, for L3/X2/X3),
  `ProvisionedStatus` (IN_PROGRESS, READY or FAILED) and `ProvisionedReason`. All are `omitempty`, so existing
  manifests and baselines do not change.
- `--request-id` (env `DRAFT_DEPLOY_REQUEST_ID`) is a root persistent flag, like `--state-table`. It is inert until G1/S3
  wire it: a re-run with the same id resumes the same operation. `recovery.ResolveRequestID` resolves it (flag wins);
  empty means "no id" and never errors. backend-ci (C1) passes it only for services that opted in to recovery.
- Mapping for G1 of the package verification errors (P2): `ErrManifestVersion` goes to `INCOMPATIBLE_EXECUTOR`;
  `ErrPackageIncomplete`, `ErrManifestTampered`, `ErrManifestIdentity`, `ErrZipKeyOutsidePrefix`, `ErrZipMissing`,
  `ErrZipTampered`, `ErrZipTooLarge` and `ErrVersionIDMissing` go to `ARTIFACT_UNAVAILABLE`.
- Reading a package (the manifest and every ZIP) is bounded by progress, not by total time. An attempt is cancelled
  when `GetObject` does not answer, or the body brings no new bytes, for 30 s (`packageReadIdleTimeout`); the
  context of the attempt is cancelled and the body is closed, so a read stuck half way is cut too. A slow download
  that keeps advancing is never cut. A stalled attempt, and a body that fails mid-read, are read again with the
  backoff of `ratelimit.ReadPolicy`, up to 3 attempts (`packageReadAttempts`). Both values are constants: there is
  no flag or config. While a read runs for more than 10 s it logs, every 10 s, the object, the bytes read, the time
  and the attempt. When every attempt fails, the error wraps `pkgstore.ErrReadStalled`, names the object
  (`reading zip packages/<service>/<stage>/<hash>/<function>.zip: ... after 3 attempts`) and the run ends as
  `ARTIFACT_UNAVAILABLE` (exit 1) before any operation, lease or AWS change exists. Nothing needs recovery: run the
  deploy again with the same request id once S3 answers. A `GetObject` error is not read again here, because the
  SDK retryer already did.

## Contract adjustments after the L1 review (rd/k0-contract-3)

- `model.PublishedConfig` gains `Architectures`, `VPCSubnetIDs` and `VPCSecurityGroupIDs` (sorted, `omitempty`): draft-deploy
  writes them (`internal/deployer`), so a drift or rollback of the architecture or the VPC must not be invisible.
  `prepare` (P1) fills them into the manifest and `observe` (L1) reads them; both are `omitempty`, so a manifest
  without them hashes as before.
- `model.FunctionSnapshot` gains `State` and `LastUpdateStatus`, so a photo taken in the middle of an update is not read as stable.
- Comparing desired with observed (L2, L3): the manifest keeps `ssm:/...` references unresolved and never stores secret
  values, while `observe` returns the values AWS holds. Whoever compares must compare against the RESOLVED desired
  configuration (resolution happens at deploy time, as it does today) or compare references with references. Drift (L3)
  compares the observed state now with the baseline, which is also observed, so it does not have this problem.
  `SnapStart` is normalized by the comparer: an empty value and `None` are the same.
- Planner (L2) compares the manifest with the configuration of the published version the alias serves AND with `$LATEST`
  (`FunctionSnapshot.Latest`). The publish snapshots `$LATEST`, so a `$LATEST` edited outside the deploy (console, another tool)
  would otherwise be published as is, and the post-publish check (X3/X2) would compare `$LATEST` with itself. A field that differs
  in `$LATEST` but not in the published version is `ClassifyFunction.LatestOnlyFields`. When the function publishes a version
  (code or published config changed) those fields join `ConfigFields`, so `UPDATE_PUBLISHED_CONFIG` rewrites `$LATEST` with the
  manifest before `PUBLISH_VERSION`, and the plan is unchanged when `$LATEST` already equals the manifest. When the function would
  publish nothing (same code, published config equal to the manifest) no step is added: a publish would return the version the
  alias already serves; the difference is only reported. `architectures` is not compared on `$LATEST` (only `UPDATE_CODE` changes
  it). A snapshot with no `Latest` (zero value) is compared with the published version alone. The report (`Result.Warnings`) names
  the fields, never a value: `the $LATEST configuration of <key> differs from the manifest in: <fields>; ...`. L3 still ignores
  `$LATEST` (see its known limits). No new persisted field, telemetry event or contract type.
- A console change to the configuration of `$LATEST` is overwritten by the next deploy that publishes a version of that function: the
  manifest wins (`UPDATE_PUBLISHED_CONFIG` rewrites `$LATEST` before `PUBLISH_VERSION`), and the warning says so. A deploy that publishes
  nothing for that function leaves `$LATEST` as it is and only reports the difference. The same is in the emergency runbook.
- The `$LATEST` warnings (`warnLatest`) are emitted only at the start of `execute()`, when the deploy begins. A `resume` of that operation
  does NOT repeat them: its report carries the warnings of the steps it runs, not the ones the first process already emitted.

## Contract adjustments after the S1 review (rd/k0-contract-4)

- `model.Step` and `model.FunctionRow` gain `Revision int64` (`dynamodbav:"revision,omitempty"`). Without it a caller cannot
  read the revision a row has, so it cannot issue the second update of a step (INTENT, then UNKNOWN or CONFIRMED). A missing
  attribute means 0, so rows written before the field existed read and update as before. SPEC #campos lists `revision` on OP;
  the same optimistic control applies to the other mutable rows.
- Rule 4 ("own write") as implemented by the store (S1), with its refinements and its limits. Implemented once, in the store; S2,
  S3, S5 and S7 reuse it.
  - STATE: the returned row is ours if `leaseOwner` and `leaseEpoch` equal what the write set. This applies only when the write
    changes the lease identity; a write that keeps the identity (a renewal, a block, a close that does not release the lease)
    is a replay of ours if the row keeps that owner and epoch and carries the values the write set. Only the holder of that
    fence can have written them.
  - OP, FUNCTION, STEP: `revision` equals the expected one plus one AND the attributes the write set hold their values. Revision
    alone is not enough: the loser of a race would see the winner's revision and believe the write was its own.
  - Create: the returned row must be identical to the one written (these rows have no revision to compare).
  - Transactions: a replay of ours only if every modifying operation failed with a row that is ours (or passed because it keeps
    the lease identity), at least one is positively ours and every Check passed. Any reason other than none or
    `ConditionalCheckFailed` (for example `TransactionConflict` or throttling) is transient and is returned untyped, never as a
    lost race.
  - Limits, accepted and documented: two writers that set exactly the same values on the same revision are indistinguishable
    (both report success); two jobs that use the same `leaseOwner` string are indistinguishable, so S2 must build a unique
    owner (run id, attempt and an execution id); `Incr` and `Remove` are not verified, so a write that only increments or only
    removes is rejected as invalid input and callers use `Set` with the computed value.

## Contract adjustment (rd/k0-contract-5)

- `model.State` gains `BaselineSHA256` (`dynamodbav:"baselineSha256,omitempty"`). `baselineRef` is the S3 link of the last good
  state (SPEC #campos) and has no place for the integrity hash that the baseline store (S4) returns. The close transaction (S5)
  writes both together: `baselineRef` is `Ref.URI` and `baselineSha256` is `Ref.SHA256`, and every reader of the baseline (drift L3,
  rollback R4, adopt R5) passes the stored hash to `baseline.Get(..., wantSHA256)`. An empty hash means the service has no
  baseline yet (first deploy) or a state written before the field existed; a reader must treat "baselineRef set but
  baselineSha256 empty" as a service to adopt, never as a baseline it can trust without verifying.
  Since contract-13 the hash is MANDATORY in `baseline.Get(ctx, service, stage, baseline.Ref{URI, SHA256})` (the old
  `wantSHA256` argument is gone), see "Content-addressed baseline key".

## Contract adjustment after the L4 delivery (rd/k0-contract-6)

- `model.Op` gains `ReauthorizedBy`, `ReauthorizeReason` and `ReauthorizedFromGeneration` (all `omitempty`) for `reauthorize`
  (L4). They are separate from `AdoptActor`/`AdoptReason`: a deploy can carry an adopted drift (`--adopt-drift --reason`) and a
  reauthorization on the same op, and each must stay as its own audit record (who, why, and the generation the package was
  prepared against). `reauthorize` never overwrites an existing reauthorization record and never touches the adopt fields.
  The reason and the actor are mandatory; `ReauthorizedFromGeneration` is 0 only when the record is absent (generation starts at 1).

## CLI: `deploy --allow-iam-removal --reason` (additive, rd/pilot-iam-flags)

- `deploy` gains the local flag `--allow-iam-removal` (default off). `--reason` already existed (`--adopt-drift`); it is now shared.
  Both fill `deploy.Options` (`AllowIAMRemoval`, `AdoptReason`) and `Recovery.input` copies them into `run.Input.AllowIAMRemoval`
  and `run.Input.IAMReason` (trimmed). No existing signature or behavior changed; the planner and the ENSURE_IAM step already
  enforced the rule (`planner.CheckIAMRule`).
- Pattern F15 (recoverable-only flags): without `--state-table` and `--package-bucket` the flag is refused in `ExecWith` before
  any AWS call (`--allow-iam-removal needs --state-table and --package-bucket (the recoverable mode)`); the classic deploy is
  untouched. `TestDeployWithoutStateTableIsUnchanged` lists the flag on purpose.
- Rules checked before any client is made or anything is compiled: `--reason` is required and must pass
  `recover.ValidateAdoptReason` (one plain line, at most 512 bytes: it is logged); the flag cannot be combined with
  `--adopt-drift` (they share `--reason`); and the service needs a managed role (no role, or a role by ARN, is refused because the
  IAM rule would not run and the deploy would not be restricted to removals). `--reason` alone is still refused
  (`--reason needs --adopt-drift, --allow-iam-removal or --allow-route-removal`).
- Where the reason is kept: in the OP (`iamRemovalReason`, `iamRemovalActor`), written in the update that moves the OP to RUNNING,
  before the first step, and only when the rule found something to remove. A `resume` has no flag: it reads the authorization from
  those fields, so a process that died before or after the ENSURE_IAM step can be finished. The action also logs
  `--allow-iam-removal: ... actor=<hash or role> reason="..."` in the CI log: the same actor that is stored (`telemetry.Actor`),
  never the login.
- The trust policy goes through the same rule as the statements: each service of `TrustServices` is one permission
  (`planner.IAMPolicy.TrustServices`). Taking a service out of it is a removal and needs the flag; a deploy that carries the flag
  cannot add one (`IAMRemovalOnlyError`).
- Outcomes (`run` tests `TestIAMRemoval_*`): a removal without the flag, without a reason, or together with a code or
  configuration change is BLOCKED / UNSUPPORTED_CHANGE (exit 2) before touching AWS: the OP row exists and the service is left
  BLOCKED (it is not "before any write": the reservation and the OP are written first); with the flag and a reason only the
  policy write is made.

## Telemetry (O0, rd/o0-telemetry)

Source of truth: PLAN "Trazas (OpenTelemetry → Datadog)". Package `internal/recovery/telemetry` (helpers, names) and
`internal/recovery/telemetry/telemetrytest` (in-memory recorder). Span names, event names and attribute keys are a
public API: dashboards and queries depend on them. Changing or adding one is an O0 change (`rd/o0-*`), never a local
decision of a task.

### Rules

1. Only the global OpenTelemetry API. The recovery code never configures a provider or exporter (PR #23 does). Without
   #23 every helper is a no-op and nothing changes. `go.mod` uses the same `go.opentelemetry.io/otel*` versions as #23
   (otel, trace, sdk v1.47.0; otel/metric, otel/log, auto/sdk, logr, uuid, x/sys as in its go.mod). Expected: a textual conflict with #23 in go.mod/go.sum on the aws-sdk-go-v2 and smithy-go versions; the higher version wins, so its merge does not conflict.
2. Telemetry never changes the result of a deploy: helpers return no error and never panic (internal `recover`).
3. Names are fixed, variable data is always an attribute. `SpanName`, `EventName` and `PhaseName` are struct types: no
   helper can be called with a free string. Attributes are built only by typed constructors and `*Info` structs
   (`telemetry.Attr`); there is no `SetAttributes(map[string]any)` and none must be added.
4. Tracer resolution (this is what makes tests parallel-safe): the tracer comes from the provider of the RECORDING span
   in the context (`trace.SpanFromContext(ctx).TracerProvider()`); with no recording span it falls back to
   `otel.GetTracerProvider()`. `telemetrytest.NewRecorder(t)` returns a recorder with its own provider and a context with a
   root span: everything started from that context is recorded there only. A non-recording span (for example a remote
   parent from `TRACEPARENT` before the provider exists) is skipped on purpose. Production: global (#23).
5. Prohibited in any attribute, event or span name: environment variable values, SSM values, secrets, payloads, bodies
   of Lambda responses, and AWS error text. Error text goes ONLY in `error.message` (written by `SetError`).
   `telemetrytest.AssertNoValue(t, rec, "sentinel", ...)` scans names, attribute keys and values, events, status and link
   attributes of every span; G2/O2 use it with sentinel secrets in env and SSM.
6. Errors: `SetError(span, err)` or `end(err)`. Status Error, `error.message` (truncated to 1 KiB), `error.type` (`%T`),
   `error.stack` (`runtime.Stack` of the current goroutine, truncated to 4 KiB, same as `oteltracer.SetError` in api)
   and `error.class`. Never `RecordError` (Datadog does not show the exception event in Errors); a test asserts there is
   no `exception` event. Deliberate differences from api: the status description is the class, not the message (the text
   lives only in `error.message`); the first error of a span wins (a later one does not replace message, type or
   stack). A canceled context is recorded like any other error: status Error, `error.class=canceled`, `error.message` and
   `error.stack`, on the span where it is detected, so a deploy cut by SIGTERM or a runner timeout shows in Datadog's
   Errors tab (PLAN: status Error for every class). The result of the deploy is separate: G1 sets `deploy.outcome`
   (`failed`, `blocked`, `canceled`...) on `deploy` itself; a span error does not decide it.
   Log an error once, at the edge, adding `telemetry.LogFields(ctx)`.
   String attribute values are bounded to 256 bytes (`MaxAttrStringBytes`, rune-safe, marked `…[truncated]`); this does not
   apply to `error.message` (1 KiB) and `error.stack` (4 KiB).
7. `error.class` is the closed enum `throttle`, `timeout`, `server_5xx`, `conditional_failed`, `lost_response`,
   `validation`, `permission`, `not_found`, `conflict`, `capacity` (provisioned concurrency FAILED or timed out), `canceled`, `unknown` (`telemetry.Class*`, `telemetry.IsClass`).
   `ClassifyError(nil)` returns `""`. Order: canceled; registered classifiers and lost-response sentinels; DynamoDB
   transaction cancellation reasons (ConditionalCheckFailed, then TransactionConflict, then throttling, then
   ValidationError); smithy API error code; HTTP status (5xx, 429, 408, 401/403, 404, 409/412, 400); timeouts
   (`context.DeadlineExceeded`, `os.ErrDeadlineExceeded`, `net.Error.Timeout()`); `unknown`.
   Packages that telemetry cannot import teach it their errors without a cycle: `telemetry.RegisterClassifier(func(error)
   (class string, ok bool))` and `telemetry.RegisterLostResponse(sentinels...)` (errors.Is), called from an `init`.
   The registration of the store's sentinels belongs to S1 AND S2 together: S1 registers its own (a lost race, an
   own-write conflict) as `conditional_failed`; S2 registers `ErrLeaseLost` (it lives in S2) with its class. B2's
   `ErrLostResponse` lives behind a build tag and is NOT imported. `lost_response` stays `unknown` unless someone calls
   `RegisterLostResponse` with the sentinel of an ambiguous result (a timeout after sending): that is S1's job too, and it
   must be done for the class to ever appear.
8. `end` hygiene: every `Start*`/`Phase` returns `end func(error)` that is idempotent (the first call wins), always ends the
   span, never uses a context (safe when the context is canceled), and when deferred DIRECTLY (`defer end(nil)`) it
   notices a panic: it marks the span failed, ends it and panics again with the same value. The form
   `defer func() { end(nil) }()` loses the panic mark (recover cannot see it) but still ends the span.
   Recommended pattern, with a named return: `defer telemetry.EndWith(end, &err)()`: the span ends with the error the
   function returns, so no return path can forget it, and it also marks a panic. `end(nil)` leaves the status Unset (OK in
   Datadog). Without a recording span `end` is a shared no-op (zero allocations).
   `end(err)` only sets the error attributes and status: it does NOT set `step.status=FAILED`; the caller annotates
   `StepResult` (`Annotate`) before ending. Forgetting `end(err)` (ending with `end(nil)` on a failure path) leaves the span
   OK, which is why `EndWith` is recommended.
   Helpers never panic: a nil typed pointer or a panicking `Attributer` contributes no attributes, and the span is still
   created and ended.
   Rule for the recorder: a span started in a test and never ended fails the test at cleanup.
9. All AWS clients of the recoverable mode come from the SAME `aws.Config` returned by `internal/pkg/aws.LoadConfig`, so
   they inherit the call counters (`aws.calls`, `aws.retries`, `aws.throttles`), the otelaws spans of #23 when the detail is `full`, the retryer and the HTTP client. `recovery.NewClientFactory(cfg)` is the
   production `ClientFactory` (DynamoDB, S3 via `NewFromConfig(cfg)`); `TestClientsComeFromTheSharedAWSConfig` pins it. P1
   (`s3.NewFromConfig(cfg)`), S4, observe, engine and the rest take the client from there or from the same `cfg`.
   K0 had no recovery client factory yet (nothing built a second config), so no fix was needed beyond the factory.

### Detail: the phase model (default) and the full tree

`DRAFT_DEPLOY_OTEL_DETAIL` selects what a run exports. The default, `phases`, is the tree meant to be read in CI
Visibility; `full` also exports every step, ledger write and AWS call. **`full` is a debug mode for one deploy run by
hand: it exceeds the 200 spans CI Visibility keeps, so backend-ci and every pipeline must never set it.** The commands that
execute steps (`deploy`, `resume`, `rollback`, `revert`) get the phase model; `takeover`, `adopt`, `reauthorize` and
`cancel` are one short call and keep their own span in both.

```text
deploy                                 service, stage, deploy.strategy (direct|gradual), deploy.tool.version (the draft-deploy build),
                                       release.id (the commit), generation, outcome,
                                       deploy.functions.<class> (count per planner class); aws.calls/retries/throttles of the whole run;
                                       deploy.time_to_live_ms and the event deploy.live (only a deploy that got live, see below)
├── deploy.preflight                   reads of the execution role and alias of every function, before anything is built
├── deploy.package                     compile, zip and upload of the package (`prepare`)
├── deploy.prepare                     lease, verify, observe, plan, baseline: plan.functions.* (count per class), lease.outcome, ...
├── deploy.publish                     IAM and steps without a function
│   └── deploy.function                one per function: function.name, function.class, lambda.version, lambda.previous_version (what the
│                                      alias served before the deploy: "51 → 52"; never a child key of lambda.version), lambda.code_sha256,
│                                      phase.steps, step.retry.count, step.throttled.count, aws.*; error on a failed step
├── deploy.traffic_swap                aliases, preflight, VALIDATE_SERVICE: rollout.decision (promote|rollback),
│                                      rollout.preflight.ok/failed, rollout.pings.ok/failed (health invokes; in a direct
│                                      rollout the final pings live here, there is no span), lease.renewals, aws.*
│   └── deploy.stage                   one per validated stage (gradual rollouts and the bake): traffic.percent,
│                                      stage.kind (step|bake), validation.invocations, window_s, error_rate, threshold,
│                                      decision (promote|rollback)
└── deploy.finalize                    triggers, deletes, prune, close: prune.*, db.*, aws.*
```

Rules of the phase model:

-1. Metadata. `deploy` says which release (`deploy.release.version`, the DEPLOY_VERSION that the services get as APP_VERSION),
   who (`deploy.actor`, GITHUB_ACTOR), where (`aws.account_id`) and with which build (`deploy.tool.version`, `v0.12.0+89bc89e`).
   `deploy.function` says what changes (`function.changed_fields`, `function.changed_env_keys`: NAMES only, never values), what it
   will be (`lambda.memory_mb`, `lambda.timeout_s`, `lambda.runtime`, `lambda.architecture`, `function.trigger`) and how its health
   answered (`validation.healthcheck.status|latency_ms` of the preflight, `rollout.pings.ok|failed`). `deploy.outcome` is
   `succeeded`, `failed`, `rolled_back`, `blocked`, `busy` or `canceled`. A deleted function is a `deploy.function` with
   `function.class=DELETE` under `deploy.finalize`. What happens after the rollout (observe, close, prune, delete) is
   `deploy.finalize`, never `deploy.prepare`. `deploy.traffic_swap` splits its time: `rollout.pings.wait_ms` (slept between pings) and
   `rollout.http_api.ms` / `finalize.http_api.ms` (the API Gateway reconcile, in the phase where it ran). A reconcile (or trigger
   sync) that runs before the rollout is a contribution of `deploy.publish` (`publish.http_api.ms`): phases are in the order
   things happen, so `deploy.finalize` never starts before `deploy.publish`.
   `deploy.prepare` says where its time went: `prepare.lease.ms`, `prepare.verify.ms`, `prepare.observe.ms`, `prepare.plan.ms`,
   `prepare.baseline.ms`, `prepare.validate.ms` and `prepare.untracked.ms` (no span of the catalog running), and what the
   observation waited for while the functions were still updating (`observe.retries`, `observe.wait_ms`). A lease renewal does not
   stretch a phase. `deploy.function` keeps `lambda.version` = the version the deploy PUBLISHED, also after a rollback.
   `deploy.stage` covers its hold: from the traffic move to the decision (the bake included).
0. A phase carries attributes of the phase only (counters, lease, plan, prune, `rollout.*`), never those of a step
   (`step.seq`, `step.kind`, `db.*`) or of one function (`function.*`, `lambda.*`); a stage carries its percent and its
   validation. A step that fails puts its error on the phase where it happened (`deploy.traffic_swap` for a preflight) AND on
   the `deploy.function` of its function (no `step.*` there: a function is not a step); a phase that worked has no error. The facts of the
   alias steps about a function (`lambda.version`, the new one) go to its `deploy.function`. A phase covers its
   children in time (it ends when its last child ends) and `deploy.prepare` ends before the first function starts.

-2. `deploy` covers the whole deploy: it starts when the command starts (before `deploy.preflight`) and ends when the run closes,
   even though the run only opens its span once the package is ready (the span is opened with that start, and `deploy.preflight` and
   `deploy.package` are added with their own start and end). `deploy.time_to_live_ms` is the time from that start to the last alias
   at 100% of its new version, and the event `deploy.live` is at that same instant. A deploy that does not get live (rollback,
   blocked, failed) or that moves no alias has neither: there is no value to report. A resumed run measures from its own start.
   The first phases exist only for the commands that run a package (`deploy` and a `resume` started from it).

1. A phase span exists only if something happened in it (no empty span: no `deploy.stage` in a direct rollout), and
   nothing hangs directly from `deploy` but the phases (`deploy.preflight`, `deploy.package`, `deploy.prepare`, `deploy.publish`,
   `deploy.traffic_swap`, `deploy.finalize`).
2. A phase lasts from its first contribution to its last, and phases may overlap: a deploy that runs one function at a
   time publishes `a`, rolls it out, then publishes `b`.
3. A ledger step is not a span: it adds to its function span (publish kinds), to a `deploy.stage` span (VALIDATE_STAGE) or
   to its phase. Its INTENT/WAIT/VERIFY/CONFIRM phases and the ledger writes are not spans either; `StepResult` is added
   up (`step.retry.count`, `step.retry.backoff_ms`, `step.throttled.count`, `step.wait_ms`, `step.wait.polls`) and
   `phase.steps` counts the steps. Retries and throttles are still events (`retry`, `throttled`) of that span.
4. No span per AWS call. The AWS client counts calls, retries and throttled attempts into the span that owns the call
   (`aws.calls`, `aws.retries`, `aws.throttles`, `internal/pkg/spanstat`), and every span adds to its parent. A lease
   renewal is the counter `lease.renewals` of the phase that is running.
5. `recovery.validate` is not a span: its `validation.*` attributes go on the span that is current (the
   `deploy.stage` of a stage, the phase otherwise, `deploy.prepare` for the baseline).
6. The fine-grained names below (`recovery.step`, `recovery.observe`, ...) are the `full` detail and keep their contract.
   The unit tests of each component assert on them (`telemetrytest.NewRecorder` records the full detail);
   `telemetrytest.NewPhasesRecorder` records the default one. The tree of names is pinned by
   `TestDeployExportsThePhaseTree`, the counters by `TestLedgerCallsAreCountedInTheFunctionSpan`.

### Span tree and owners (full detail)

`deploy` is the span of ONE run of an operation; every command that acts on an operation opens it with `StartRun`
and sets `deploy.command` (`deploy`, `resume`, `rollback` (direction ROLLBACK), `takeover`, `adopt`, `reauthorize`,
`cancel`). The dedicated `recovery.takeover|adopt|reauthorize|cancel` spans describe the action itself inside that run.

```text
deploy
├── recovery.package.fetch            P2 pkgstore.Verify
├── recovery.lease.acquire            S2 store (lease)
├── recovery.lease.renew              S2 store (lease), one per renewal
├── recovery.onboard                  S6
├── recovery.observe                  L1 observe
│   └── recovery.observe.function     L1 observe, one per function
├── recovery.plan                     G1 opens it; planner packages return info (see below)
├── recovery.step                     X1 engine, one per step
│   ├── recovery.step.intent          X1 engine
│   ├── <otelaws span>                from #23 (e.g. Lambda.UpdateFunctionCode)
│   ├── recovery.step.wait            X1 engine (steps/* provide the poll loop and counters)
│   ├── recovery.step.verify          X1/X2 engine
│   └── recovery.step.confirm         X1 engine
├── recovery.validate                 X6
├── recovery.prune                    X9
├── recovery.close                    S5 store (close transaction + baseline)
├── recovery.baseline.put / .get      S4 baseline        (addition)
├── recovery.takeover                 R3                 (addition)
├── recovery.adopt                    R5                 (addition)
├── recovery.reauthorize              L4/R2              (addition)
└── recovery.cancel                   R6                 (addition)
```

| Span | Opened by | Attributes (`telemetry` helper) |
|---|---|---|
| `deploy` | `StartRun(ctx, RunInfo, op.TraceParent)` by G1 and by resume, rollback, takeover, adopt, reauthorize, cancel (R2-R6, L4) | common (below), `UpdateRun` as the run learns them, `FinishRun(RunResult)`: `deploy.outcome`, `deploy.block.reason`, `deploy.block.step` |
| `recovery.step` | `StartStep(ctx, StepInfo)` by X1 | `step.seq`, `step.kind`, `step.function`, a copy of the common attributes; at the end `Annotate(StepResult)` and the `lambda.*` attributes the step type contributes |
| `recovery.step.intent`/`.confirm` | `Phase(ctx, PhaseIntent/PhaseConfirm)` by X1 | `Annotate(DBInfo)`: `db.condition_failed`, `db.own_write`, `db.transaction.items` |
| `recovery.step.wait` | `Phase(ctx, PhaseWait)` by X1 | `step.wait_ms`, `step.wait.polls` (also in the step's `StepResult`) |
| `recovery.step.verify` | `Phase(ctx, PhaseVerify)` | event `verify.already_applied` when it finds the change done |
| `recovery.lease.acquire`/`.renew` | S2 `Start(ctx, SpanLeaseAcquire/Renew, LeaseInfo)` | `lease.outcome`, `lease.remaining_ms` (renew), `lease.holder.run_id` (busy), `deploy.lease.epoch` |
| `recovery.plan` | G1 `Start(ctx, SpanPlan, PlanInfo)` | `plan.functions.new/changed_code/changed_config/runtime_only/unchanged/delete`, `plan.drift.detected`, `plan.drift.functions` (sorted, max 20, then `…+N`), `plan.iam.removals` |
| `recovery.validate` | X6 `Start(ctx, SpanValidate, ValidationInfo)` | `validation.traffic_class`, `.invocations`, `.window_s`, `.error_rate`/`.threshold` (only `with_traffic`), `.healthcheck.status`/`.latency_ms` (only when a healthcheck ran), `.cloudwatch_error`, `.decision` |
| `recovery.package.fetch` | P2 `Start(ctx, SpanPackageFetch, PackageInfo)` | `package.hash`, `package.bytes`, `package.files` |
| `recovery.prune` | X9 `Start(ctx, SpanPrune, PruneInfo)` | `prune.deleted`, `prune.kept.baseline`, `prune.kept.open_op` |
| `recovery.close` | S5 `Start(ctx, SpanClose, DBInfo)` | `db.*` |
| `recovery.observe` / `.function` | L1 | `observe.functions.count` (addition); `function.name` (addition) and `lambda.*` read from AWS |
| `recovery.baseline.put/.get` | S4 `Start(ctx, SpanBaselinePut/Get, BaselineInfo)` | `baseline.sha256`, `baseline.bytes` (additions) |
| `recovery.onboard` | S6 (calls the M1 stack check) | `Annotate(OnboardInfo)`: `onboard.stack.checked` (bool, always), `onboard.stack.state` (`absent`/`present`/`unverified`, closed); event `onboard.stack_gone` |
| `recovery.cancel` | R6 `Start(ctx, SpanCancel, CancelInfo)` | `deploy.cancel.actor` (hash or role), `deploy.cancel.reason` (max 128 bytes, no PII); the run ends with `deploy.outcome=canceled` |
| `recovery.reauthorize` | L4 `Start(ctx, SpanReauthorize, ReauthorizeInfo)` | `deploy.reauthorize.actor` (hash or role), `deploy.reauthorize.reason` (max 128 bytes, no PII) |
| `recovery.takeover`, `.adopt` | their owners | the common attributes of the run are on the parent; add only what the action decides |

Common attributes (written on `deploy`, copied to every `recovery.step`): `deploy.command` (addition),
`deploy.service`, `deploy.stage`, `deploy.op.id`, `deploy.op.kind`, `deploy.op.direction`, `deploy.request.hash`,
`deploy.release.id`, `deploy.generation.base`, `deploy.generation.closed`, `deploy.lease.epoch`, `deploy.run.attempt`,
`deploy.resumed`, `deploy.functions.count`, `deploy.steps.count`, and `deploy.request.resolution` (contract addition requested
by S3: `new|resume|done|in_progress|orphan|package_mismatch|failed`, closed enum, `RunInfo.Resolution` (`failed` = the request belongs to an op that ended FAILED, contract-12; REQUEST TO O0: adopt `failed` in `rd/o0-*`, G1-B adds it to telemetry/attrs.go in its branch); a value outside the enum is not
written). Zero values mean "not known yet" and are omitted;
`deploy.resumed` is always written (`false` is a filter value) and is forced to `true` when the run has a previous
traceparent. `deploy.outcome`, `deploy.block.reason`, `deploy.block.step` (`<op id>#STEP#<%012d>`) stay on `deploy`.
`StepResult` always writes `step.status`, `step.attempts`, `step.retry.count`, `step.retry.backoff_ms`,
`step.throttled.count` and `step.already_applied` (zero is queryable) and `step.wait_ms`/`step.wait.polls` only when the
step waited.

How to read `plan.functions.*` (computed by `planner.TraceInfo`, O1): the counts do NOT add up to the number of functions.
`new`=CREATE, `unchanged`=NOOP, `delete`=DELETE. `changed_code`=CODE_ONLY + CODE_AND_CONFIG and `changed_config`=CONFIG_ONLY that
publishes a version + CODE_AND_CONFIG, so a CODE_AND_CONFIG function counts in both. `runtime_only`=CONFIG_ONLY where only
out-of-version fields changed (concurrency, tags, async invoke): such a function is counted in `runtime_only` and not in
`changed_config`, and no new version is published. The total of functions is `deploy.functions.count`; to count functions
with any change use `new + delete + changed_code + changed_config + runtime_only - (functions with both)`, or filter by
class in the step spans. `plan.iam.removals` counts removals that were authorized or rejected by `*IAMRemovalError`; it is 0
for `*IAMRemovalOnlyError`, which does not carry them (request to L5: add `Removed` to that error to report them).

A CODE_AND_CONFIG function counts in `plan.functions.changed_code` and in `plan.functions.changed_config` (the facets can sum to more than the total).

Planner packages (L2-L5) do not open spans: they return counts and drift names (for example a `planner.TraceInfo(result)`
returning `telemetry.PlanInfo`) and G1 passes them to the `recovery.plan` span. P1, S4, L5 and X9 are retrofitted by O1.

### Events (closed catalog, `telemetry.Event(ctx, telemetry.Event*, attrs...)`)

An event is one occurrence at an instant inside a span; an attribute is a value of the span. Aggregates stay in
attributes (`step.retry.count`) for queries; every occurrence is also an event so each retry is visible by itself.

| Event | Attributes | Emitted by, on which span |
|---|---|---|
| `retry` | `attempt`, `backoff_ms`, `error.class` | X1, on `recovery.step` (one per retry) |
| `throttled` | `attempt`, `error.class` | X1, on `recovery.step` |
| `lease.renew_failed` | `error.class` | S2, on `recovery.lease.renew` |
| `lease.lost` | `deploy.lease.epoch` | S2 only (the renewer), on `recovery.lease.renew`; G1 does not emit it |
| `takeover` | `lease.holder.run_id`, `deploy.lease.epoch` | R3, on `recovery.takeover` |
| `drift.detected` | `plan.drift.functions` | G1, on `recovery.plan` |
| `blocked` | `deploy.block.reason`, `deploy.block.step` | G1, on `deploy`, where it writes the block |
| `own_write_recognized` | `db.own_write` | S1 (rule 4 is implemented once there), on the span in the ctx of the write |
| `verify.already_applied` | `step.already_applied` | X1/X2, on `recovery.step.verify` |
| `onboard.stack_gone` | none | S6/M1, on `recovery.onboard`: the stack is gone, onboarding allowed |
| `package.verified` | `package.hash`, `package.bytes`, `package.files` (`PackageInfo`, a superset of the PLAN) | P2, on `recovery.package.fetch` |

### Catalog additions (relative to the PLAN)

Spans: `recovery.baseline.put`, `recovery.baseline.get` (S4), `recovery.takeover`, `recovery.adopt`, `recovery.reauthorize`,
`recovery.cancel`. Attributes: `deploy.command`, `function.name`, `observe.functions.count`, `baseline.sha256`,
`baseline.bytes`; event-only: `attempt`, `backoff_ms`. `deploy` is reused for rollback (direction ROLLBACK) and for
every command that acts on an operation; there is no `recovery.rollback` span. The eleven events are the PLAN's addition
requested by the orchestrator, not part of the original tree.

Also requested by X1/X4: `telemetry.StepAlreadyApplied(bool)` and `telemetry.StepWait(ms, polls)` (single-purpose attributes for the verify and wait phases, instead of a `StepResult` with zeroed counters) and the error class `capacity`. `ClassifyError` never returns `capacity`: whoever emits it must call `telemetry.ErrorClass(ClassCapacity)` or register a classifier; the X1 engine does not retry it.

Contract additions (PR `rd/o0-contract-1`, requested by the task reports): `deploy.request.resolution` (S3), `onboard.stack.checked`,
`onboard.stack.state` and event `onboard.stack_gone` (M1, run by S6 inside `recovery.onboard`), `OutcomeCanceled`
(`deploy.outcome=canceled`), `deploy.cancel.actor|reason` (`CancelInfo`, R6), `deploy.reauthorize.actor|reason`
(`ReauthorizeInfo`, L4) and the constructor `telemetry.PackageHash(hash)` (hash only, O1/P2).
Actor and reason rules: the actor is a `telemetry.Actor`, built only with `ActorHash(identity)` or `ActorRole(role)`, never free
text. `ActorRole` takes a constant of the closed enum `Role` (`RoleCI`, `RoleOperator`, `RoleAdmin`, `RoleSystem`): the caller
passes a constant, and anything else (a user name, an email) is written as `unknown`. `ActorHash` writes `sha256:` plus 16 hex of
a salted digest and is PSEUDONYMIZATION, not anonymization: it is stable and correlatable, and the salt is a public constant of
the code, so a guessable identity (an email, a known ARN) can be recovered by dictionary; a golden test pins the exact value of
`ActorHash("x")`. The zero `Actor{}` (empty identity or role) is not written. A closed-enum value that is non-empty but outside
the enum (`Resolution`, `StackState`) is written as `unknown`; empty is not written. The reason is a short operational text of at
most `MaxReasonBytes` (128) bytes, cut and marked `…[truncated]`; it MUST NOT contain PII (names, emails, tokens, account ids).
Email-shaped tokens are replaced with `[redacted]` as a safety net only; `TestCancelAndReauthorizeCarryNoPII` pins it with `AssertNoValue`.
Not applied, pending a definition: the PruneInfo extension (candidates, protected and errors per class) requested for X9/O1.

### How to instrument (5 lines) and how to test

```go
func prune(ctx context.Context) (err error) {                   // named return
	ctx, end := telemetry.Start(ctx, telemetry.SpanPrune)       // or StartStep / Phase / StartRun
	defer telemetry.EndWith(end, &err)()                         // ends with the returned err; marks a panic
	telemetry.Annotate(ctx, telemetry.PruneInfo{Deleted: 3})     // typed attributes only
	return nil
}
```

This snippet is compiled and run as `ExampleEndWith` in `internal/recovery/telemetry/example_test.go`. Anti-pattern:
`defer telemetry.EndWith(end, &err)` WITHOUT the final `()` compiles, defers only building the closure and never ends the
span (a leaked span is never exported). `TestNoDeferEndWithWithoutCall` walks `internal/recovery/**` and fails on it.

```go
// sketch of a test (real ones: internal/recovery/telemetry/*_test.go)
rec, ctx := telemetrytest.NewRecorder(t)                         // own provider; t.Parallel() is safe
ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{...}, "")
// call the code under test with ctx
endRun(nil)
rec.One(t, telemetry.SpanStep).RequireAttr(t, "step.kind", "UPDATE_CODE")
rec.One(t, telemetry.SpanStep).RequireError(t, telemetry.ClassThrottle) // error path
if got := rec.Tree(telemetry.AttrStepKind); got != golden { ... }        // names + parents, no times
telemetrytest.AssertNoValue(t, rec, sentinelSecret)
```

Every task from here on tests name, parent, mandatory attributes and `SetError` + `error.class` with `telemetrytest`.

### Correlation across re-runs

- `model.Op` gains `TraceParent string` (`dynamodbav:"traceParent,omitempty"`): the W3C traceparent of the `deploy` of the
  FIRST run of the operation. The first run stores `telemetry.TraceParent(ctx)` (after `StartRun`) when it creates or first
  writes the OP row; later runs (resume, takeover, re-run, rollback) never overwrite it and pass it as
  `previousTraceParent` to `StartRun`, which links the new `deploy` to it. Empty without tracing.
- `telemetry.TraceID(ctx)`, `TraceParent(ctx)`, `LinkFromTraceParent(tp)`, `LogFields(ctx)` (`trace_id`, `span_id`, and Datadog's
  decimal `dd.trace_id`, `dd.span_id`) are the correlation API.
- Requirements for later tasks: R6 `status` prints the trace id of the op (`Op.TraceParent`'s trace id); G1 includes `traceId`
  in the result file that C3 reads and C3 includes it in the Slack notice; every structured log of the CLI adds
  `telemetry.LogFields(ctx)`.

### Request for S1 (contract request, not implemented here)

Today an own write recognized by rule 4 returns nil and cannot be told apart from a plain success, and the number of items of a
transaction is not visible. S1 should expose it: `type WriteInfo struct { OwnReplay bool; Items int }` returned by
`DoInfo(ctx, ...)` and `TransactInfo(ctx, ...)` variants, and the same `...Info` variants for the lease operations that write
(`Lease.Transact`/`TransactState`, `Renew`, `Release`); the plain methods keep their signature and call them.
`ConditionFailed` is not in `WriteInfo`: it is redundant (the caller sees `conditional_failed` from `ClassifyError` on the
error, or `OwnReplay`). The owner of the span (X1 for intent/confirm, S5 for close, S2 for lease) then calls
`telemetry.Annotate(ctx, telemetry.DBInfo{ConditionFailed: failed, OwnWrite: i.OwnReplay, TransactionItems: int64(i.Items)})`
and S1 emits the `own_write_recognized` event itself. S1 also registers its sentinels with `telemetry.RegisterClassifier`.

### Known limits (documented decisions)

- Zero means unknown in `RunInfo`: `deploy.generation.base` and `deploy.lease.epoch` are omitted when 0. Generation and epoch
  start at 1, so a real value is never 0 and the omission is unambiguous; no pointers were used to keep the API simple.
- `AssertNoValue` matches substrings (also each item of a list, raw and JSON-escaped): use long sentinels.

## R6: `status` and `cancel` output and telemetry (rd/r6-status-cancel)

- Interrupted onboarding (see "Onboarding interrumpido"): `status` detects STATE BUSY or BLOCKED with `generation=0` whose active OP row is
  missing. A live first deploy leaves exactly this shape for its whole window (between reserving and its final transaction), so the lease
  decides: with no lease owner or an expired lease (`expiresAtMs <= now`, the same comparison as `lease.expired`) it prints "Onboarding:
  interrupted" and suggests `draft-deploy resume`; with a valid lease it prints "Onboarding: in progress" and suggests nothing. The text
  says only what is known (STATE reserved, no OP row, lease state), never that the deploy "died" or that "nothing was recorded". JSON
  schemaVersion 1, additive and `omitempty`: `interruptedOnboarding: true` (unchanged meaning: interrupted only) and `suggestedCommand` at
  the top level of `status --json` (`operation` is null), plus the new `onboardingInProgress: true` for the live case (never together with
  `interruptedOnboarding`, no `suggestedCommand`). The same two fields appear on the entry of `status --blocked --json` (`reason` is "";
  `suggestedCommand` is `resume` when interrupted and "" when in progress). A missing OP row at `generation > 0` is NOT marked: it stays a
  warning in `status` and an entry without a reason in `--blocked`.

- **Who has the service live** (additive, schemaVersion stays 1): `status --json` has a `live` object, `null` when the service is not registered or no operation closed its current generation. It describes the release that is RUNNING. The operation that closed `generation` is read from the OP rows (`closedGeneration = generation`; one query over the partition, like `revert --to-sha`) and gives `generation`, `kind` and `status`. When it is a SUCCEEDED deploy, `actor`, `branch`, `trigger`, `releaseSha`, `releaseVersion` and `finishedAt` (RFC 3339, UTC, from `closedAt`) are its own. When it is a ROLLED_BACK deploy (rolled back by the run itself or by `rollback`) or a REVERT, those fields are NOT its own but those of the deploy that made the restored release live: the walk goes to the deploy that closed the generation the rolled back deploy started from (`baseGeneration`) or the revert went back to (`revertToGeneration`), following further rollbacks and reverts for at most 10 closes. If that cannot be told for certain (no closer, more than one, an onboarding, adoption or exit, a revert of a single function that leaves a mix of releases, a store error, a row from before the field) the fields are `null`: always present, never a guess and never the data of the rolled back deploy. `rolledBackAt` (the `closedAt` of the closing operation) and `rolledBackBy` (the `actor` of the person who ran `rollback` or `revert`, `GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR`, recorded in the op as `rolledBackBy`) appear only in that case, and `rolledBackBy` only when the command recorded one: a rollback made by the deploy itself has none. Only a deploy or a revert closes into `live`: if the last close is an onboarding, an adoption or an exit, `live` is `null`; two operations closing the same generation is a corrupted ledger, `live` is `null` and `warnings` says so. `status` text prints it as a `Live:` line.


- `status --json` and `status --blocked --json` stay at `schemaVersion` 1. Added, optional and additive: `operation.traceId` (status) and
  `blocked[].traceId` (`--blocked`), the trace id of the FIRST run of the operation, taken from `Op.TraceParent`; omitted when the
  operation was recorded without tracing. `status --blocked --json` also gained `unreadable` (always an array of `{pk, error}`);
  the exit code is != 0 when it is not empty. WARNING for consumers of `status --blocked` (C4, the daily reminder of api): this is a BEHAVIOR change, not only an additive field. Before, an unreadable row aborted the whole command (exit != 0, no output); now the command prints every readable blocked service AND exits != 0 when some row is unreadable. A consumer that treats exit != 0 as "no data" must read stdout anyway and look at `unreadable`. Readers must ignore unknown fields. The text output prints `Trace:` when known.
- `cancel` opens `deploy` (`deploy.command=cancel`, linked to `Op.TraceParent`) and `recovery.cancel` inside it, with the
  common attributes, `lease.outcome` (`acquired` or `busy`, `lease.holder.run_id`), `db.transaction.items` and
  `db.condition_failed`. It does not record the actor or the reason: the closed catalog has no attribute for them and free text
  could hold personal data. On success `deploy.outcome` is left unset (the catalog has no `canceled` outcome); busy and failed are
  written. Sentinels are registered as classes: `ErrCancelInput` validation, `ErrNothingToCancel` not_found, `ErrCancelConflict`
  conditional_failed, `ErrCancelBusy` and `ErrCannotCancel` conflict. The busy error message names the holder (opaque lease owner and run id, not secrets) and is therefore also the `error.message` of the span; the reason is never recorded.

## Contract adjustment: package base generation (rd/k0-contract-7)
Closes the L4 hole (DEV-821): a package prepared before another deploy must be rejected unless reauthorized.

- `model.Manifest.BaseGeneration *int64` (`baseGeneration`, omitempty). `prepare` (P1), only when `--state-table` is set, reads `STATE.generation` with a read-only `GetItem` and stores it. When the STATE row is missing, `prepare` stores `model.OnboardGeneration` (= 1, the generation the onboarding will leave), NOT 0, so the first deploy after the onboarding is not stale. G1 runs Onboard BEFORE acquiring. Mandatory test in G1/G2: `prepare` without STATE -> Onboard -> `deploy` WITHOUT `--reauthorize`.
- A repeated `prepare` of a package that already exists in S3 does NOT refresh `baseGeneration` in the manifest: the manifest is never overwritten. The `deploy` command, which runs `prepare` itself seconds before the run, takes the generation THAT prepare read (`Input.PreparedBase`, from `PackageRequest.Prepared`) instead of the one stored by the first prepare of the same content (DEV-1010): redeploying an older commit after another deploy closed is not stale. A deploy that closes between that read and the reservation still is (the reservation is conditional on the generation). A package prepared by an earlier, separate `prepare` run (or the OP of a resumed run) keeps the manifest's base and the rules below.
- It is **not** part of `Manifest.Hash`: same code and config keep the same hash.
- The new OP takes `baseGeneration` from the manifest (G1/L4). If the generation moved (another deploy committed in between), L4 returns `StalePackageError`; it passes with `--reauthorize`. A second reauthorization of the same OP returns `ErrAuthorizationRecorded`.
- **Exception: re-run of the package that closed the current generation** (`planner.IsRerunOfLastRelease`, applied in `run` where L4 returns `StalePackageError`). A package with base generation N is accepted when the OP that closed the current generation G > N (OP row with `closedGeneration == G`, read with `Store.ListOpsClosedAt`; exactly one row) has a `packageRef` equal to the `packageRef` of the package being run (the manifest URI, which carries the package hash) AND either it is `SUCCEEDED` (DEV-963: the package is the last release; at any distance; an all-NOOP plan then ends `NOOP`, see "OP NOOP") or it is `ROLLED_BACK` with `G == N+1`. Before DEV-963 only the `ROLLED_BACK` case existed, with this text: the OP that closed generation N+1 has status `ROLLED_BACK` AND its `packageRef` equals the `packageRef` of the package being run (the manifest URI, which carries the package hash; `baseGeneration` is not part of the hash, so a repeated `prepare` of the same code yields the same identity). Any other jump keeps returning `StalePackageError`: another package (A, B, A), a last OP that is `ADOPTED`, a `ROLLED_BACK` close two or more generations ahead, no or several OP rows for the generation. (`FAILED` and `CANCELLED` OPs never close a generation, so they have no `closedGeneration` and can never match; they do not move `STATE.generation` and are not part of this rule.) Safety: the rollback close writes the baseline of N+1 from what was OBSERVED in AWS after the rollback (traffic back on the previous versions), which is normally the content of generation N; with `rollback --accept-irreversible` and deleted functions the live state may differ from N. Either way the package does not carry a plan: it is computed against the CURRENT baseline (`STATE.baselineRef`/`baselineSha256`) and the observed state, the drift gate applies, and the new OP is created with `baseGeneration = N+1` and the reservation condition `generation = N+1`, so it closes N+2. No new field in STATE, OP or REQUEST is needed. A re-run with the same request id is answered by the request (stored `ROLLED_BACK`, exit 3) before this check is reached; a new request id reaches it.
- Without table or without the field (older prepare): current behavior, the OP takes the generation current at its start. Documented limitation.

## Contract adjustment: rollback leaves a moved mapping on the alias when `$LATEST` changed (DEV-1356)
Additive. When SYNC_TRIGGERS moved an event source mapping from the unqualified function to the alias (`moved`, `previousFunction`), the rollback used to put it back on the unqualified function. If the same deploy had changed `$LATEST` (code or configuration applied, not published), that attached the mapping to the code of the failed deploy, and `checkLatest` then refused with `MANUAL_INTERVENTION` after the write.

- The rollback restores the aliases first, as before. It then skips the undo of every `moved` mapping whose `previousFunction` has no qualifier when the deploy changed `$LATEST`: the mapping stays on the alias, which serves the restored version. The other mappings of the same sync are still undone.
- The result carries a warning per mapping: `event source mapping <uuid> left on :<alias>`. The next deploy that declares the trigger synchronizes it again.
- `checkLatest` stays as the backstop for mappings that were already on `$LATEST`.

## Contract adjustment: log retention in the recoverable deploy (rd/pilot-log-retention)
Additive. The recoverable deploy now applies `logRetentionDays`, as the non-recoverable deploy does (`deployer.applyLogRetention`).

- `awsapi.CloudWatchLogs` (`PutRetentionPolicy`) is a new, separate interface, and `run.Clients.Logs` an optional field (nil: not applied). `fakes.Logs` is its fake. `deployer.SetLogRetention` is an exported wrapper over the unchanged `putLogRetention`, so both modes make the same call and treat a missing group the same way.
- It is NOT a ledger step and not part of the plan: `run` calls it right after the last step, before X9 and before the final checks of the close (the last observation), with the lease held and every call behind the lease Guard. Per function in the manifest with `logRetentionDays` SET and > 0: one `PutRetentionPolicy` (no read first: it is idempotent); `ResourceNotFoundException` is skipped; any other error, or a lost lease, is a WARNING in `Result.Warnings` and never changes the outcome or the exit code.
- It runs only when the operation ends forward: `Execute` after the last step and `Resume` when it finishes the deploy forward (the cut process may not have reached it). A FAILED, BLOCKED, ROLLED_BACK or ADOPTED operation never applies it (main applies it only after a successful deploy; adopt records what is in AWS and changes nothing).
- The planner still does not compare it (no drift, no step). It touches no Lambda step, so no T0 mapping changes.

## Additive: `cancel` turn primitives (rd/pilot-cancel)
`cancel` was unusable in production: its `newLease` was not wired because S2's `Acquire` requires AVAILABLE and S2's `Release` removes `activeOperationId` and sets AVAILABLE. Two primitives are ADDED to `internal/recovery/store`; no existing signature or behavior changes.

- `(*Store).TakeTurnWrite(seen, owner)` / `(*Store).TakeTurn(ctx, pk, owner)`: take the turn (new `leaseOwner`, `Incr(leaseEpoch)`, `leaseExpiresAt = now + LeaseDuration`, `leaseRunId`) over a service that has an open operation. It writes ONLY lease attributes: `availability`, `generation` and `activeOperationId` are never written, and the write is conditioned on all three being as read. It works from BUSY, BLOCKED and AVAILABLE, and over an expired lease or no lease at all (unlike `TakeOverWrite`, which needs an owner). A live lease (`leaseExpiresAt >= now`) of another process is refused with `ErrConditionFailed` carrying the current row (`CurrentState`). It does NOT ask GitHub: safe for `cancel` because the new epoch fences the old process before `cancel` reads the steps, and `cancel` only closes an operation with no step that may have touched AWS. `ErrInvalidInput` if STATE has no `activeOperationId`.
- `(*Lease).ReturnTurnWrite()` / `(*Lease).ReturnTurn(ctx)`: give the turn back, fenced, writing ONLY lease attributes. It puts back the `leaseOwner`, `leaseRunId` and `leaseExpiresAt` that `TakeTurn` found (still expired, so a later `takeover`/`resume` asks GitHub about the real previous run), or removes the three if there were none. `leaseEpoch` stays at the new turn, so the previous process stays fenced. If the fence fails (somebody took the turn) it returns `ErrLeaseLost` and writes nothing. If a lost response makes `TakeTurn` return an existing lease of the same owner, the previous attributes are unknown and `ReturnTurn` removes them.
- If `Acquire` answers with an unknown result (`store.ErrResultUnknown`, or a timeout) the turn may be ours with nobody holding its fence: `cancel` reads STATE back and, when the lease is ours (same owner and run), takes it again (the store returns the turn it already holds) and gives it back; a lease of someone else is left alone. The turn taken is given back by a guarded `defer`, so it also runs on a panic.
- `recover.StoreCancelLease` (`NewStoreCancelLease(st)`) adapts both to the existing `recover.CancelLease` interface (unchanged); `cmd/commands/cancel` wires it as `newLease`.

`cancel` semantics (unchanged, now reachable): with the turn held it closes the open operation as CANCELLED and frees the service (AVAILABLE, no `activeOperationId`, lease removed, generation unchanged) in one fenced transaction, only if no step of kind other than PREFLIGHT exists. It works on BUSY with an expired lease, BLOCKED (expired or no lease) and AVAILABLE with an open operation. It refuses, writing nothing but the turn taken and given back: a live lease of another process (`ErrCancelBusy`), an operation with any non-PREFLIGHT step (`ErrCannotCancel`, even INTENT), an operation rolling back (`ErrCannotCancel`), a final operation or a service with no open operation (`ErrNothingToCancel`). On every error after taking the turn it gives it back with a context detached from the caller's (15 s bound), so a cancelled context does not leave the lease held; if even that fails, the lease expires on its own in `LeaseDuration` and is takeable.

Cancel audit fields (additive; no existing signature or behavior changes). `cancel` now writes `cancelReason` and `cancelActor` in the same fenced transaction that closes the op as CANCELLED (no extra write); a refusal or an invalid request writes neither. `recover.CancelRequest` and `recover.CancelOptions` gain `Actor telemetry.Actor` (the type only builds a hash or a role; the zero value writes no `cancelActor`), and `recover.CancelActorFromEnv(getenv)` derives it: `telemetry.ActorHash` of `GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR` (the same sources adopt reads), else `role:operator` (a laptop). The login is never stored. `--reason` stays required and now goes through `ValidateAdoptReason` (one plain line, at most `MaxAdoptReasonBytes` = 512 bytes) before the turn is taken, so an invalid reason writes nothing, not even the turn; the error still wraps `ErrCancelInput` (and, because it comes from that validator, `ErrAdoptInput`). The reason and the actor reach the OP row only: `deploy` and `recovery.cancel` carry neither (a test captures spans and logs with an email-like and a name-like identity and a recognizable reason).

## Contract adjustment (contract-15): parallel functions inside one operation
Note (stage hold, owner decision): the shared hold of a gradual stage dwells its whole hold and judges cumulatively: it polls one batched `GetMetricData` every
`pollSeconds` from the move of the first stage and a bad read ends the hold at once; having no data is not a failure. No ledger change: still one VALIDATE_STAGE row per function.
The ledger records no strategy (the retired `canary` left nothing in it). See STRATEGIES.md, "Progressive plan" and "The retired `canary`".
Decision D16 of the M1-1 design (decisions D1-D17 confirmed by the owner). The functions of ONE service operation may now be deployed in
parallel. This section is the contract; the Go code follows it in later branches. Docs only: no schema, enum, key or exit code changes.
Everything in this document that says "one open step", "steps run one at a time", "the previous step" or "the first step" means, from
contract-15 on, "per lane" (the places were updated in the text; this section wins in any doubt).

### Ledger model
- **One global STEP sequence.** The key schema is unchanged: `OP#<id>#STEP#<%012d>`. The number is allocated IN-PROCESS by the engine, at write time,
  under the in-process write gate and while the lease is held (the lease already guarantees one writer process per OP, so no DynamoDB counter
  exists). The INTENT `Create` keeps `attribute_not_exists`. The number is taken only when the INTENT write is about to be sent, so a failed
  write leaves NO gap: the sequence stays contiguous (1, 2, 3...) as before. Order of INTENT writes is a total order of the operation.
- **Lanes.** A lane is the sequence of steps of one function: `Step.function` (contract-14), which the engine copies from `Spec.Function`.
  Steps with an empty function (`ENSURE_IAM`, `SYNC_SECRETS`, `RECONCILE_HTTP_API`, `TAKEOVER`, `ADOPT`) are the GLOBAL lane.
- **Invariant (replaces "one open step per operation").**
  1. At most ONE open (INTENT or UNKNOWN) step per lane. Several INTENT can be open at once, each in a different lane.
  2. A global step starts only when NO lane has an open step, and no lane step starts while a global step runs (lane steps share, a global step
     is exclusive).
  3. A closed step is never modified; a retry is a new step (unchanged).
  4. A lane step starts only when the previous step OF ITS LANE is CONFIRMED (FAILED only with `AfterFailed` / `AllowAfterFailed`, per lane).
  5. A cut can leave at most C open steps (C = concurrency), at most one per lane.
- Rows of different lanes interleave in the sequence; each lane keeps its own order. Nothing else about the rows changes: same fields, same
  `Desired` and `Result` shapes, same fenced `TransactWriteItems` (Check on STATE + Put/Update of the STEP row).
- **TAKEOVER.** R2 still writes ONE TAKEOVER row after the last INTENT the dead process left; the engine keeps skipping it (it is not a lane step).

### The three semantic relaxations
1. **Gate per lane.** "A step never starts without the previous step CONFIRMED" becomes "...the previous step of its lane"; a global step needs every
   lane closed. Text and `engine.gate` change; no schema change.
2. **`AllowAfterFailed` per lane.** The permission of `resume` ("only the FIRST step the engine runs, same kind as the FAILED step right before it")
   is granted once PER LANE: the first step of each lane, same kind as the FAILED row right before it in THAT lane, only for PREFLIGHT,
   VALIDATE_STAGE and VALIDATE_SERVICE. A superseded FAILED row of lane A never blocks lane B. All other rules of `AfterFailed` stay.
3. **Several pending steps in resume and rollback.** Today more than one pending (INTENT/UNKNOWN) step blocks with `MANUAL_INTERVENTION`. From
   contract-15: at most one pending step per lane is allowed, and each pending step is resolved by its own `Step.function` (the verifiers are
   unchanged). Two pending steps in the SAME lane, or two pending global steps, still block `MANUAL_INTERVENTION` exactly as today. In rollback
   the check "the pending step is the last row" becomes "each pending step is the last row of its lane". Resolutions run in a bounded pool.

### `Spec.Function` is mandatory for lane steps (additive validation)
Contract-14 required the function only for CREATE_FUNCTION, UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION and DELETE_FUNCTION, because
an empty one was not ambiguous with one open step. With lanes an empty function means "global, exclusive", so `Spec.validate` now also requires a
non-empty plain `Spec.Function` for UPDATE_ALIAS, PREFLIGHT, VALIDATE_STAGE, VALIDATE_SERVICE and UPDATE_UNPUBLISHED_FIELD (and for SYNC_TRIGGERS
when it runs per function). Only ENSURE_IAM, RECONCILE_HTTP_API, TAKEOVER and ADOPT stay empty. Additive: the step types already set it, and "empty
means a row from before the field" stays true for old rows, which have no lanes (a reader that needs the function of a lane kind and finds it
empty still MUST block).

### `blockedStep` and `failedStep` with several candidates
The type does not change (one int, `omitempty`). With several candidates: `blockedStep` is the LOWEST seq among the open steps; `failedStep` is the
LOWEST seq among the FAILED rows that caused the close, ignoring rows aborted by the stop (below). The other failures are joined into the error
and listed in `Result.Warnings` and in `status` (function names only, no values).

### Cooperative stop (fail-fast) versus lease loss
- When a lane fails, the run sets ONE stop flag (the first cause wins; later failures are appended as warnings). It is NOT a context cancel.
- The flag is checked: before the next function starts, between the steps of each lane, in `Engine.Run` BEFORE the INTENT is written (the call
  returns `ErrStopped`, no row), and inside NON-MUTATING waits (stage hold, health ping sleeps, spaced final pings, settle rounds, the judging of a
  VALIDATE_STAGE). An aborted wait closes its step FAILED with result `{"aborted":"stop"}` (no effect on AWS); `failedStep` ignores such rows when
  choosing the cause.
- A MUTATING call already in flight (UPDATE_CODE with its wait for ACTIVE, PUBLISH_VERSION, UPDATE_ALIAS, field, configuration, tag, CREATE and
  DELETE) is finished normally: guarded call, then CONFIRMED, FAILED or UNKNOWN plus verify. The stop does not shorten it. The failure itself
  leaves no INTENT open. The renewer keeps running until the close.
- The outcome is decided only after every worker has stopped (quiescent ledger).
- **Lease lost, renewal failing, SIGINT or context cancel is a different path** (unchanged): the work context is canceled with a cause, in-flight
  calls are aborted client side, their rows stay INTENT (one per lane at most), the run is BLOCKED `LEASE_LOST` (or `AWS_RESULT_UNKNOWN`) and
  `resume`/`rollback` decides from the ledger and AWS. Never a blind write.

### Close table (ordered; the first rule that matches decides; outcomes unchanged)
| Order | Condition (decided after the workers stopped) | Outcome |
|---|---|---|
| 1 | lease lost or context canceled | BLOCKED `LEASE_LOST`; no restore is attempted |
| 2 | some lane row is still INTENT or UNKNOWN after verify | BLOCKED `AWS_RESULT_UNKNOWN`, `blockedStep` = lowest open seq; resume/rollback decides |
| 3 | no alias serves the new version in AWS (read per function) and the cause is definite (rejected, verified not applied, definite validation failure before any move) | FAILED (`CloseFailed`: released, AVAILABLE, generation and baseline unchanged) |
| 4 | no alias moved but the cause is uncertain | BLOCKED |
| 5 | at least one alias served the new version: restore every such alias (bounded pool); EVERY restore proven by reading the alias, the cause verified not applied and no irreversible step confirmed | ROLLED_BACK (`writeOpDir RollingBack`, then close with direction ROLLBACK, generation + 1, baseline = observed state) |
| 6 | at least one restore uncertain or unproven, or an irreversible step confirmed (DELETE_FUNCTION, HTTP API promoted, trigger apply) | BLOCKED with the per-function detail |

Failure policy is `atomic` and only `atomic` in MVP 1: the service is the unit; any failure after any alias moved restores ALL aliases that serve
the new version (judged from AWS, not memory: a function at 10 percent, at 100 percent or with a move left INTENT and resolved are treated the
same). Functions not moved are untouched. The restore reports in reverse order of the first UPDATE_ALIAS INTENT seq (cosmetic; restores are
independent). Same honest limit as before: only TRAFFIC is restored; code, published configuration and out-of-version fields already written are
not reverted. `independent` (each function succeeds or rolls back alone) needs a new OP outcome and is NOT in MVP 1.

### What does NOT change
OP, STATE, REQUEST, FUNCTION and STEP schemas and key formats; every enum (status, phase, block and fail reasons, class, step kinds); `Desired` and
`Result` shapes; the exit code table; lease duration, renewal and fence; the race rules; one OP per deploy; one generation per operation; one
baseline per close; idempotency per request; the legacy (no `--state-table`) path. Barriers between phases are NOT ledger steps (B1: "every function
built and preflighted, nobody moved"; in a gradual rollout also B2: "every alias at the stage, one hold, one metrics read"); both are derived on resume from rows
plus AWS, and a cut during a hold re-runs the hold in full. Planner order (build all, B1, release) is not frozen by this contract.

### `--function` scope (recoverable `deploy`)
Exact parity with main (decision D11; main rejects `--function` when the service has HTTP API routes, `actions/deploy/deploy.go:122-128`).
- With HTTP API routes in the service, `--function` is REJECTED before anything is written, as main does. Improving this is deferred.
- Functions not selected are OUT OF SCOPE: they are not read, not built, not touched, get no FUNCTION row and no steps, and drift outside the scope
  is ignored.
- No deletes (a function absent from the one-function manifest never reaches `ClassDelete`), no `RemoveStale`, no touching of orphan triggers.
- The ledger has exactly the lane of the selected function(s) plus the global steps that apply. Strategy (direct/gradual) applies to the selected
  function(s). The lease is still per service: a `--function` deploy blocks any other deploy of the same service.
- Baseline: rewritten at close with the selected function(s) as deployed and the rest CARRIED from the previous baseline (not re-observed);
  generation + 1 as any close. Untouched functions are therefore not validated by this operation.
- Rollback of the operation restores only the moved aliases of the selected lanes.

### Functions disabled for the stage (`enabled`)
`FunctionConfig.enabled` (`Mapping<String, Boolean>?` in the PKL, keyed by stage; a missing stage means enabled) removes a function from the
desired set of that stage. Full rules in `docs/function-enabled.md`.
- `Manifest.skipped` (additive, `omitempty`, sorted) lists the disabled function keys. They are not in `Manifest.functions`; the hash covers the
  list only when it is not empty. Verification rejects a key that is also in `functions` and a `--function` package that lists any.
- The run sees them as out of scope, with the same mechanism as `--function`: not observed, not read from the baseline, no FUNCTION row, no steps,
  never `ClassDelete`, drift on them ignored, and their previous baseline entries CARRIED to the new baseline untouched.
- Nothing in AWS is deleted or changed for them (function, alias, triggers, permissions stay). The HTTP API is reimported without their routes.
- The result file has `skippedFunctions` (additive, `omitempty`), the `plan` result has `skippedFunctions` (same), and the deploy output lists
  `skipped (disabled for stage <stage>)`.
- `--function <disabled>` is refused by `prepare` and `deploy` before anything is built or written.

### Concurrency configuration and rate limit
- `rollout.concurrency` in `service.pkl` (additive, optional) and `--concurrency` on `deploy`, `resume` and `rollback` (recoverable only; `resume`
  must repeat it like the other rollout flags). Integer, default 10, valid 1 to 25 (outside: input error before anything is written). `1` reproduces
  the serial order inside each phase.
- A single rate limiter, shared by ALL workers of the process, wraps the Lambda control-plane calls (the ones that mutate and the alias/config
  reads); `GetFunction` and `GetPolicy` have their own, separate buckets. Waiting is context aware.
- The per-process rate is DERIVED from the number of deploys running in parallel in the account (the quota is per ACCOUNT, not per process).
  It is adaptive (AIMD): it drops at the first throttle and honors `Retry-After` (`retryAfterSeconds` of `TooManyRequestsException`) as the
  minimum wait. There is a mandatory floor: it never goes to zero. AWS throttle retries in parallel mode use more attempts than the default 6
  (the DynamoDB write policy keeps 6).
- The account-level Lambda control-plane quota (measured in dev: 15 req/s across all APIs, not adjustable; `GetFunction` 100 req/s; `GetPolicy`
  15 req/s) is NOT adjustable by us and is the FLOOR of a release's wall-clock time: `N functions * calls per function / rate`. No setting can go
  under it.

### Complete list of CONTRACTS.md items that change
| # | Item | Change | Kind |
|---|---|---|---|
| 1 | "Step state machine": a step never starts without the previous step CONFIRMED | per lane; a global step needs all lanes closed | Semantic relaxation (text and `engine.gate`; no schema) |
| 2 | `engine` package doc and Engine comment: "Steps run one at a time (Run and Resolve are serialized)" | one at a time per lane; the write gate is short and never held across the AWS call | Semantic relaxation (text) |
| 3 | "Step function (contract-14)": function required only for five kinds | also required for UPDATE_ALIAS, PREFLIGHT, VALIDATE_STAGE, VALIDATE_SERVICE, UPDATE_UNPUBLISHED_FIELD (per-function SYNC_TRIGGERS) | Additive validation |
| 4 | `AllowAfterFailed`: only the first step the engine runs | the first step of each lane | Semantic relaxation (text, internal) |
| 5 | TAKEOVER: written after the step a dead process left open | one TAKEOVER row after the last INTENT; engine skips it | Clarification (additive) |
| 6 | Resume/rollback precondition: exactly one pending step | at most one pending per lane; two in one lane or two global still `MANUAL_INTERVENTION` | Semantic relaxation (code) |
| 7 | `OP.blockedStep` / `failedStep` | lowest seq; the others to warnings and `status` | Clarification (type unchanged) |
| 8 | "Step numbers": sequential per OP | unchanged: allocated under the write gate, no gaps | None |
| 9 | Planner step order (build all, B1, release) | not a contract item; tests pin it | None |
| 10 | Telemetry catalog (`tracing.md`) | attributes `lane`, `concurrency`, `limiter.wait_ms`; the barrier hold needs a span outside a step | Additive (needs O0) |
| 11 | Config and CLI | `--concurrency`, `--function` in recoverable mode (parity rules above), `service.pkl` `rollout.concurrency` | Additive |
| 12 | STATE, OP, FUNCTION fields, enums, step kinds, Desired/Result shapes, lease, fence, race rules | none | None |

### Executor details of the parallel run (contract-15, implementation notes)
- **`Engine.Reserve(ctx)`.** PUBLISH_VERSION writes its own step number in the description of the version it publishes, so the number must be
  known before `Run`. `Reserve` holds the numbering of every lane and returns the number the next `Run` of the returned context will get;
  that `Run` takes the hold over and releases it when its INTENT is written (`release` is always deferred). Nothing waits for another lane in
  between.
- **`engine.IgnoreStop(ctx)`.** The restore of the aliases after a failure runs under it: the cooperative stop that ended the forward work
  must not refuse the undo. Forward steps never use it.
- **Aborted waits.** A non-mutating wait that gave way to the stop (`SleepOrStop` returning `ErrStopped` inside a step's call) closes the step
  FAILED with result `{"aborted":"stop"}`; the failure chooser ignores such rows.
- **Lenient validation after a restore.** The VALIDATE_STAGE-free VALIDATE_SERVICE that follows a restore treats a non-2xx HTTP status or a
  non-HTTP answer of the restored (old) version as `unverifiable`: CONFIRMED with `{"healthcheck":"unverifiable","status":N}`. A function
  error, a failed invocation or a timeout still fail. An unverifiable row is not a passed healthcheck (X5 and X8 never delete behind it).
- **Barrier B2 (gradual).** All aliases at the stage percentage, one shared hold, one batched metrics read, one VALIDATE_STAGE row per
  function and stage (`ValidateStageFromWindow`: pings to the new version by qualifier plus the judgment of the shared window; a function
  judged by the healthcheck only has no metrics). Not a ledger step; see STRATEGIES.md.

## REVERT operation (DEV-943)

`draft-deploy revert` moves the live aliases back to the versions of an earlier generation. It is its own kind of operation
and reuses the lease, the fence, the ledger, the engine, `alias.Controller.RollbackAlias` (the move rollback restores with), the
rollback healthcheck and the close of S5; nothing in it is a second implementation of those.

- **Kind and direction**: `OP.kind = REVERT` (`model.OpKindRevert`), direction FORWARD, status RUNNING, phase RESTORING. It closes
  SUCCEEDED through `store.Close` with direction FORWARD: generation +1 and a baseline that is the observation made AFTER the move
  (the functions it did not move are carried over from the baseline the service was at, `Snapshot.CarryOver`).
- **Target on the OP row**: `OP.revertToGeneration` and `OP.revertFunction` (empty: the whole service), written once when the
  operation is created in the same transaction as the lease (`AcquireWrite`, as adopt does for a free service). They are what a
  re-run continues. `releaseSha` is NOT written: a revert has no package and `resume` must not apply to it.
- **Who starts**: only an AVAILABLE service. BUSY is busy (exit 5), BLOCKED by another operation is blocked (exit 2), written
  nothing. The only open operation `revert` enters is a REVERT of its own, by `takeover` (the lease must have expired and GitHub must
  say the run ended), and only with the target it recorded.
- **Baseline lookup**: the baseline of a generation that is not the current one has no Ref in STATE. It is found from the OP row that
  closed that generation (`ListOpsClosedAt`), which records the exact key and hash (contract-16, next section); no S3 listing. Only an op
  closed before contract-16 has none: then `baseline.Finder.Find` lists `baselines/<service>/<stage>/<generation>-` and returns the only
  object; none is `ErrNotFound`, several (the orphan a failed close leaves, contract-13) is `ErrAmbiguous` naming every key: nobody
  guesses which is the real one. Reading always uses `Get` with the hash. Only the fallback needs `s3:ListBucket` on `baselines/*`.
- **Second revert**: with no target, `revert` goes to the generation before the current one. When the current generation was closed by a
  REVERT that is the broken release's, so it refuses (`RevertRefusedError`, exit 1, before any lease or write) and names the generation to
  pass with `--to-generation` (the one the revert went back to).
- **`--to-sha`**: `store.ListOpsByReleaseSHA` returns the operations created from the commit; the generation is the `closedGeneration` of
  the one DEPLOY that is SUCCEEDED. None or several is an error that names what was found (never a guess).
- **PREFLIGHT (reads only)**: every target version of the selected functions must exist and its code hash must be the one the snapshot
  recorded (`versionCodeSha256`, else the alias target's `publishedCodeSha256`; none recorded means no check); every alias must exist.
  All problems are collected and reported together. With nothing moved the operation ends FAILED with `failReason = PREFLIGHT_REFUSED`
  (`store.CloseFailed`, the lease released, generation and baseline untouched). The proof the writer owes: the ledger holds no
  UPDATE_ALIAS (`ledgerView.moves` is empty). A run that finds an earlier process already moved some alias BLOCKS instead (a person decides).
- **Execution**: one UPDATE_ALIAS per function in the pool, each reading the alias first and moving nothing when it is already on its
  target (so a re-run never moves twice), the step left INTENT/UNKNOWN by a cut resolved with X2's verify (the same
  `rollbacker.resolvePending`). Informative healthcheck of every function; a failure is exit 6 and moves nothing.
- **Interrupted revert**: run `revert` again. `resume` is not used (it rebuilds a plan from a package and a commit; a revert has neither)
  and refuses a REVERT naming `revert`. `rollback` refuses it too (only a deploy can be rolled back); `adopt` can close a BLOCKED one.
- **What it does not revert** is part of the contract and of the output (`recover.NotReverted`): IAM permissions, triggers, the HTTP API,
  configuration outside the version, data and schema changes, functions created after the target generation. The snapshot does not
  record triggers, the HTTP API or IAM, so they cannot be read from it. The ledger records the DESIRED configuration each deploy applied: the
  `eventsDigest` of a function's SYNC_TRIGGERS (apply), the `openapiHash` of RECONCILE_HTTP_API and the whole `desired` of ENSURE_IAM
  (a digest per policy). `revert` compares the value in force at the target generation (the latest record at or before it, reading the operations
  from the target down) with the later operations, and warns **only when the desired value changed**, naming the first generation that
  changed it; a deploy that ran the same steps with the same values says nothing. A trigger removal that deleted something counts as a
  change. A `Note:` appears ONLY when the comparison is impossible: a generation whose operation or steps cannot be read, or a history longer
  than 25 generations; never otherwise. AWS itself is never compared for these. Fields the snapshot does record (reserved and provisioned concurrency,
  asynchronous invocation, tags) are compared with the observation after the move (the concurrency numbers; async and tags by key only, never a value).
- **Result file**: `revert` writes `DRAFT_DEPLOY_RESULT_FILE` with the same writer and schema as deploy (`run.WriteResultFile`, `run.Report`,
  schemaVersion 1), for every outcome, after removing a stale file first: `result` SUCCEEDED, FAILED (`failReason` PREFLIGHT_REFUSED when the
  preflight or the second-revert rule refused; `operationId` only when an operation was opened), BLOCKED (`reason`, `failedStep`), BUSY or IN_PROGRESS;
  `operationId`, `closedGeneration` (only when it closed) and `warnings` as deploy. Added additively (`omitempty`, no schema bump):
  `fromGeneration` (where the service was), `toGeneration` (the generation whose versions the aliases went back to) and `revertedFunctions`
  (the functions put on them, by AWS name, sorted). A healthcheck failure is SUCCEEDED in the file with exit code 6.
- **Telemetry**: `deploy.command = revert` (`telemetry.CommandRevert`) on `deploy`; outcome `succeeded`, `blocked`, `busy` or `failed`.
- **Exit codes**: those of rollback (0, 1, 2, 4, 5, 6); a warning never changes the code.

## Baseline recorded in the OP row (contract-16, DEV-943)

(Numbered 16: "contract-15" is the lanes adjustment above.) Every close that writes a baseline records, in the OP row it closes, the exact S3 URI
and the SHA-256 of that baseline: `OP.baselineRef` and `OP.baselineSha256`, both `omitempty`.

- **Where**: in `store.CloseWrites`, so it is the SAME fenced transaction as the STATE update and the status change, for every closer that goes
  through it (deploy, rollback, adopt, revert, resume); `store.FinishOnboard` writes them on `OP#op-0`. They are the same values the close puts in
  `STATE.baselineRef` / `baselineSha256`; the key is the content-addressed one of contract-13. `OpChanges` may not set them (the close owns them).
- **Not written** by a FAILED or CANCELLED close: no baseline exists. Old rows decode unchanged (absent = closed before this contract).
- **Reader**: `ListOpsClosedAt(generation)` gives the op that closed a generation; with the fields present `baseline.Get(Ref{URI, SHA256})` reads it,
  hash checked. Without them (an older op) a reader falls back to listing the prefix; several candidates is an error listing the keys.
- **Why**: finding the baseline of a past generation without `s3:ListBucket` and without ambiguity when a failed close left an orphan under the same
  generation: the orphan is not the one the OP names.

## Outcome catalog and outcome.json (DEV-1020)

A developer whose deploy did not succeed must understand what happened and what to do without reading the code or the trace. The catalog
(`internal/recovery/outcome`) has one entry per outcome: a **title** (one line), **why** (with the number that decided), **action** (one thing to do,
or "Nothing to do."), and **links** (run, trace, logs of the new version, runbook). Everything is English. draft-deploy owns the text; backend-ci only
renders it (GitHub annotation, job summary, Slack), so it is the same everywhere.

- **IDs**: `rolled_back.healthcheck`, `rolled_back.errors`, `rolled_back.no_data`, `rolled_back.other`, `blocked.drift`, `blocked.rollback_failed`,
  `blocked.other`, `stale_package`, `superseded`, `busy`, `busy_waiting`, `interrupted`, `resumed`, `aws_error`, `aws_throttled`, `preflight_failed`,
  `config_error`, `noop`, `succeeded`, `failed` (the fallback). `severity` is the GitHub annotation level: `error`, `warning` or `notice`.
- **`config_error`** of a refused rollout configuration lists every problem in `why`, one per line (`  - stage <stage>: <message>`),
  each naming the setting and how to fix it; it is written even though the refusal comes before anything is deployed.
- **`rolled_back.no_data`** is a rollback because the new version could not be validated (no invocation datapoints, or CloudWatch unreadable). In a
  strict stage its action is never "push again": "Check the logs and metrics of the green version, then re-deploy or call platform."
- **`outcome.json`** (schemaVersion 1) is written by `deploy` next to the result file (`draft-deploy-outcome.json` in its directory), or to
  `DRAFT_DEPLOY_OUTCOME_FILE`. It is written for every end, success included, and never changes the exit code:
  `id`, `severity`, `title`, `why`, `action`, `service`, `stage`, `function`, `operation`, `exitCode`, `functions[]` (`name`, `class`, `from`, `to`,
  `result`: the functions that rolled out; `SUCCEEDED`, `ROLLED_BACK`, `BLOCKED`, `NOT_DEPLOYED`, and, only in `interrupted`, `busy` and `blocked.other`, `SPLIT` (the alias splits traffic between the previous and the new version, `percent` is the share of the new one) and `MOVED` (the alias is whole on the new version but the deploy did not finish, `percent` 100); `percent` is additive and only present in those three outcomes. The renderer prints `result` as text and does not branch on its values), `warnings[]` (always present, apart from the text), `links` (`run` from `GITHUB_SERVER_URL`,
  `GITHUB_REPOSITORY` and `GITHUB_RUN_ID`; `trace`, the pipeline execution `/ci/pipeline-executions?query=@ci.pipeline.id:<run id>-<attempt>` (the spans go to CI Visibility, not APM; omitted unless `GITHUB_ACTIONS=true`: from a laptop `GITHUB_RUN_ID` is the id of some other run), and `logs` on the Datadog site `DD_SITE`, default `datadoghq.com`; `runbook`, the heading of the outcome in the published docs page `/platform-engineering/services/draft-deploy/read-a-result` (`outcome.DefaultDocsBase` plus the anchor of `outcome.anchors`; a test keeps one anchor per catalog id)).
- **Deploy summary** (additive, read-only, schemaVersion stays 1). `deploy` writes a summary of its operation from the ledger rows after the run, and never changes the exit code, the result file or `outcome.json`; a read or write error is a warning. Two outputs, each optional: `DRAFT_DEPLOY_SUMMARY_FILE` gets the JSON (`schema` `draft-deploy-summary`, `schemaVersion` 1: `service`, `stage`, `operation`, `conclusion` (the report result), `generation` (`from` = the operation's base generation, `to` = the generation it closed into, `to` absent when not closed), `skipped`, `functions[]` (`name`, `steps[]` with `kind`, `status`, and `version` or `percent` when the step has them, `triggers[]`, one per SYNC_TRIGGERS row in ledger order (apply, then remove_stale), with `mode`, `status`, `known`, `created`, `updated`, `removed`), `global[]`, `failure` (`kind`, `function`, `cause`, `reason`), `unknown[]`, `runUrl`). `GITHUB_STEP_SUMMARY` gets the same as markdown, appended. Statuses are the ledger statuses: CONFIRMED, FAILED, INTENT, UNKNOWN. A step that is INTENT or UNKNOWN was never closed and is listed in `unknown`. A SYNC_TRIGGERS whose result has no record of the mappings (a FAILED step with an empty result, for one) has `known: false` and is listed in `unknown`: its counts are zero and mean nothing. `percent` on UPDATE_ALIAS is the traffic the deploy asked for (the intent in the ledger), not a read of AWS. A CONFIRMED step does not say whether this run changed the value or found it already there, so the summary never says "changed". `runUrl` is built from `GITHUB_SERVER_URL`, `GITHUB_REPOSITORY` and `GITHUB_RUN_ID`, and is omitted unless all three are set.
- **Outcomes of the recovery commands** (additive, schemaVersion stays 1, exit codes unchanged). `rollback`, `revert`, `adopt`, `takeover` and `cancel` write `outcome.json` through the same mechanism as `deploy` (`DRAFT_DEPLOY_OUTCOME_FILE`, or `draft-deploy-outcome.json` next to `DRAFT_DEPLOY_RESULT_FILE`; `run.OutcomePath`, `run.OutcomeEnv`, `run.WriteCommandOutcome`), after removing the file of an earlier command, and only when the command ended well (the refusals, the blocks, busy and lost leases write none: their exit code says how they ended). The `trace` link is built only when `GITHUB_ACTIONS=true`, as for `deploy`.

  | id | severity | written by | impactKind | `functions[].result` |
  |---|---|---|---|---|
  | `rolled_back.by_command` | notice | `rollback`, exit 0 | `rolled_back` | `ROLLED_BACK` for each restored function |
  | `rolled_back.unhealthy` | warning | `rollback` and `revert`, exit 6 (closed, but a restored function failed its informative healthcheck; the functions are in the `why`) | `rolled_back` | as the command that wrote it |
  | `reverted` | notice | `revert`, exit 0 | `rolled_back` | `REVERTED` for each function on the target version (moved by this run or already there) |
  | `adopted` | notice | `adopt`, exit 0 | `none` | `ADOPTED` for each function of the new baseline |
  | `took_over` | notice | `takeover`, exit 0 (a replay too) | `paused` | none: `takeover` does not read AWS |
  | `cancelled` | notice | `cancel`, exit 0 | `none` | none: nothing touched AWS |

  The title of `rolled_back.by_command` is `<service> rolled back` (the Slack header adds the stage; the `what` is `Operation <op> put the previous version back`, the `impact` `Previous version is live`), so its heading in the docs differs from `rolled_back.other` (`rolled-back`). The `Facts` they add are `Generation` (reverted: the one it went back to; adopted: the new one), `Actor` (the hash or role of `adopt` and `cancel`, never the login or a name) and `Given` (the `--reason`). The action of `took_over` says to run `resume` or `rollback` once the new reservation has expired (5 minutes: the takeover blocks both until then). `functions[].result` is printed by the renderer as text, so `REVERTED` and `ADOPTED` need no change in it. Each id has a heading in the published results page; `TestEveryOutcomeHasAnAnchor` keeps one anchor per id.
- **Recovery actions** (`busy`, `interrupted`, `blocked.other`) name `status`, then `resume` (finish the open operation) or `rollback` (go back), with the service and stage filled in. Neither needs a `takeover` first: they take the reservation themselves, and a takeover only adds the 5 minutes of its own reservation. A deploy refused because an earlier deploy left an alias split (`deployer.RoleCompatibilityError`, before any reservation) ends `interrupted` with the same commands: the earlier deploy was left half way.
- **State of the functions** (`interrupted`, and `busy` and `blocked.other` when an alias is split; additive, schemaVersion stays 1): the `impact` says where each function that moved stands, with one helper for the three ids. `Live traffic is split: tracehttp 10% on v412 (new) · 90% on v411 (previous). Other functions unchanged.` (a function moved whole reads `tracehttp 100% on v412 (new)` after `Live traffic moved:`); when no alias moved, `interrupted` says `Nothing changed, still on v411.` (several versions: `Nothing changed: 35 functions unchanged.`, or `Nothing changed: 34 functions unchanged, updatecart interrupted.` when the deploy stopped on one function; the functions are never listed one by one). The `action` of `interrupted` and of `blocked.other` with a split is `Resume to finish the rollout, or roll back to v411. New deploys wait until then.` (`roll back to stay on v411` when nothing moved; `the previous versions` when the functions had different ones; `Nothing to recover: deploy again.` when no operation was opened). `impactKind` is `interrupted` for `interrupted` and `live` for `busy` and `blocked.other` with a split; without a known state every text is the one it was. The state comes from the run itself (`Facts.State`, from `Report.Functions`: `from` the live version before the deploy, `to` the new one, `percent` the share of the last alias move the run attempted) or, when the run moved nothing (a deploy that met the split), from the preflight (`Report.Observed`: the alias of every function read before any reservation; the share of the new version is what the additional weight leaves). `functions[].percent` is new in `outcome.json` and only present for these three ids, and so are the results `SPLIT` and `MOVED`. A cut in the middle of a move can report the move that was being attempted: the wording fits a clean SIGINT (`interrupted`) and a dirty cut (`blocked.other`) alike, and `status` is the authority.
- **`status` of a blocked operation with nothing half done** (additive, `omitempty`): `block.alternativeCommand` is `rollback` and `block.suggestedCommand` is `resume` when the operation is BLOCKED, the reason is not `DRIFT` and would otherwise suggest `adopt` (`MANUAL_INTERVENTION`), and no step is INTENT or UNKNOWN; the message says the deploy was stopped from outside and no step is half done. The text prints `Next: <resume>, or <rollback>`. Any other reason, and any operation with a step INTENT or UNKNOWN, keeps its command (`DRIFT` is the only reason that says `adopt`).
- **Last line of a clean interrupt.** `deploy` logs `[WARN] deploy interrupted: run: interrupted between steps, operation <op> is still RUNNING and the reservation was released: context canceled` and exits 4 (`run.InterruptedError`); every other end keeps `[ERROR] deploy failed: ...` and its exit code. No span of a clean interrupt has error status: the spans below `deploy` are not marked by a cancellation alone, and the `deploy` span is ended without error.
- **`status` after a clean interrupt**: an operation that is not closed, with availability BUSY and no reservation (the state a clean interrupt leaves), makes the text of `status` print `Next:` with the exact `resume` and `rollback` commands (service and stage filled in), the ones the `interrupted` action names. A held reservation, or an expired one, prints none. JSON is unchanged.
- **Interrupt and the reservation** (`interrupted`): when `draft-deploy` receives SIGINT or SIGTERM and the cut is clean, it releases the reservation itself (`store.Lease.Yield`: removes only `leaseOwner`, `leaseExpiresAt` and `leaseRunId`; STATE stays BUSY with the same `activeOperationId`, generation and `leaseEpoch`), leaves the operation RUNNING forward and exits 4. The cut is clean only when all of these hold, read from the ledger with a context of its own (a VALIDATE_STAGE or VALIDATE_SERVICE step that is open does not count as half done: it only reads CloudWatch and resume runs it again; so a signal in the hold, right after an UPDATE_ALIAS or while validating is clean; PREFLIGHT, UPDATE_ALIAS and every other open step is dirty).: the work context was canceled from outside, whatever its cause says (`context.Canceled` for a plain cancel, `interrupt signal received` for the `signal.NotifyContext` of `main.go`), and not because the lease was lost or could not be renewed; the error is the cancellation itself (no failed step, no unknown result, no refused write, no pending restoration); the engine has no step open and the ledger has no step in INTENT or UNKNOWN; the operation is RUNNING and FORWARD. Anything else (killed in the middle of a step, a ledger that cannot be read, a release the fence refuses) blocks the operation as before and the reservation expires on its own (5 minutes). The release is fenced with this lease and conditioned on BUSY, so a lease that is not ours is never touched. When a run stopped from outside is not released, it says why in a warning (`interrupted, but not at a clean cut, ...`), so the log of a blocked cancel is not a mystery (a `[WARN] recoverable deploy:` line with the check that failed: the open step and its state, the ledger read error, or the release error). The `deploy` span of a clean interrupt ends WITHOUT error status and carries `deploy.outcome=interrupted` (plus `deploy.error.id=interrupted` and the catalog title and action): a tidy cancel is not a failure and must not count in the failure rate or the alerts. `blocked` (a dirty cut), `rolled_back` and `failed` end with status Error. `recover.Takeover` treats a BUSY service with an open operation and no owner as released: it takes the turn with `store.TakeTurnWrite` (new epoch, no expiry to wait for, no GitHub question because the process ended by itself) and records the TAKEOVER step with an empty `previousOwner` and `confirmedBy` "the previous run released the reservation when it was interrupted". `resume`, `rollback`, `revert` and `takeover` go through it (`adopt` still refuses a BUSY service).
- **Slack lines** (additive, omitted when empty; schemaVersion stays 1): `impact` answers "were users affected?" in one line and `impactKind` (`none`,
  `rolled_back`, `paused`, `interrupted`, `live`) picks the icon; `what` is the one line of what failed, with `**bold**` around the function and the number
  that decided ("**tracehttp** v405 returned **HTTP 500** to its healthcheck", "**fn** v7 had **errors 3.2% > 0.75%** at 20% traffic"); `durationSeconds` is how
  long the process ran. After a rollback the executor tells the outcome which version is live again and how much traffic the new one had when it failed.
- **Rollback facts** (additive, omitted when not known; schemaVersion stays 1): a deploy that rolled itself back (`rolled_back.*` written by `deploy`, never `rolled_back.by_command` or `rolled_back.unhealthy` from the `rollback` and `revert` commands) can carry `previousCommit`, `previousVersion`, `rollbackStartedAt` and `rollbackFinishedAt`. `previousCommit` is the full 40 character lowercase hex SHA of the code the rolled back functions returned to, read from the ledger: for each function that was moved, the release SHA (`Op.ReleaseSHA`) of the newest generation, at or before the generation the deploy started from, that a SUCCEEDED deploy closed with that function changed (a close that ended ROLLED_BACK did not change the code and is skipped; at most 10 generations back). It is left out, and the reason is logged (`outcome: previousCommit omitted: ...`), when it is not known for certain: a generation without a single closing operation, one closed by something other than a deploy (adopt, revert, onboard), a SHA that is not 40 lowercase hex, no deploy within the lookback, or functions that went back to different commits. It is never the SHA of the deploy that rolled back. `previousVersion` is the release version (`Op.ReleaseVersion`) recorded by that same closing deploy. It is set only when `previousCommit` is set and every moved function went back to the same non-empty version; it is left out, and logged (`outcome: previousVersion omitted: ...`), when the closing deploy recorded none (every generation from before the field existed) or the functions went back to different versions. `rollbackStartedAt` and `rollbackFinishedAt` are Unix seconds (UTC): when the first alias was put back and when the last one finished, measured by the executor (the ledger has no timestamps); each is omitted when no alias was put back.
- **Root span**: `deploy.error.id`, `deploy.error.title` and `deploy.error.action` on `deploy` when the deploy did not succeed.
- `alias.ValidationError.Kind` (`errors`, `no_data`, `cloudwatch`, `inconclusive`) is how a rollback is told apart without parsing its text.
- **Several functions that fail.** The title names one function and adds "and N more"; the why lists up to five with their short reason, then "and N more".
  Which functions are named depends on where the deploy fails. In preflight and in the parallel lanes, every function that was in flight when the first
  one failed is reported; no new lane is dispatched after the first failure, so a service with more functions than workers reports only the ones that were
  running. In the validation of the bake (gradual, 100 %), only the FIRST function that fails is reported: the others are not evaluated. Reporting them
  would need their verdicts computed in memory from the window reads; it is not done, and rollback semantics are the same either way.

## `--wait-busy` and the ordering of commits (DEV-1019)

Without it a second deploy of a service whose lease is taken fails at once: `BUSY`, exit 5, nothing changed in AWS. With two merges in a row the
newer commit would never deploy. `--wait-busy[=<duration>]` (default cap 15 min; or `DRAFT_DEPLOY_WAIT_BUSY` = a duration or `true`) is for CI,
on `deploy` and on `prepare` (recoverable mode only). Everything below is off without it.

- **Wait.** While the service is BUSY it polls its STATE every 15 s (the injected clock) until it is free. `deploy.wait` is the span
  (`busy.waited_s`). It prints a `::notice` annotation when it starts and every minute: "Waiting for operation op-… in run <link>, lease expires at …".
  BLOCKED is not waited for (it needs a person). At the cap it ends `BUSY` (exit 5, outcome `busy`, with how long it waited).
- **Where.** BEFORE `prepare` reads `STATE.generation` (a package prepared while a deploy is open starts one generation behind and would be stale), and
  again when `deploy` answers BUSY (the race between the wait and the lease).
- **A dead holder is not waited for.** If the lease of the holder ran out and the state is still BUSY, its operation stays open and nobody runs it: waiting cannot
  free it. The wait ends at once with `busy` and the message says the operation is open and that `status` names the command (`resume` or `rollback`).
  A wait never takes over.
- **The newest commit ends live.** The live release is the `releaseSha` of the newest generation closed by a SUCCEEDED deploy (a ROLLED_BACK close is skipped).
  Before the lease, a deploy whose commit has a descendant live ends `superseded` (SUCCEEDED, `noChange`, `supersededBy`, exit 0, notice "a newer commit (<sha>)
  is already live; nothing to do"). The same commit live does not skip the deploy (a redeploy refreshes what is not in git). On a stale package: the same commit or a
  descendant live is `superseded`; a commit NEWER than the live one deploys again once, against the generation read now (the package does not depend on it).
  So with A holding and B (older) and C (newer) waiting, C ends live whichever takes the lease first.
- **Git.** The order comes from `git merge-base --is-ancestor` in the checkout. Without git, with a commit missing (a shallow clone) or with histories that do not
  line up, the rule cannot decide: the deploy behaves as before and the report carries a warning. The CI checkout needs the whole history (`fetch-depth: 0`, or a
  blobless unshallow fetch): the live commit can be any number of commits behind.
- **`--allow-older`** (or `DRAFT_DEPLOY_ALLOW_OLDER=true`) turns the rule off: a deliberate deploy of an older commit (a manual rollback by redeploy).
  Automatic deploys never pass it. The manual deploy workflow (`deploy_manual_all`) passes it when its `version` input is explicit, because a manual
  redeploy of an older commit is intentional; without it that redeploy would end `superseded` and change nothing. The `superseded` action says so.

## Secrets sync in the recoverable mode (SYNC_SECRETS)

- **When it runs.** The service declares a `secrets` block. Before anything is reserved (no STATE and no OP, so a failure leaves
  nothing behind) the action decrypts the EJSON file in memory, reads the secret and compares them (`secrets.Check`: a read, never a
  write). It stops there when the file cannot be decrypted, the secret cannot be read, or the file has no keys and the secret has some.
  `plan` runs the same read and reports the same errors, and shows the key names it would add, modify and delete. With `--function` the
  secret is only compared and a difference is a warning: the other functions may still read keys the file no longer has.
- **The step.** SYNC_SECRETS is in the plan only when the preflight found keys to add or modify (or the secret does not exist). It is in
  the global lane, after ENSURE_IAM (the role the functions run with exists) and before the first function step (a function that
  deploys reads the keys when its environment starts). `STEP.desired` is the secret, the file and the key NAMES to add, modify and
  delete; `STEP.result` is the same names and the secret versions before and after the write. A resume finds the keys already in the
  secret (nothing to change) and confirms the step by reading the secret (`Verify`: every key of the file is there with its value); it
  never writes the same keys twice. The lease guard runs right before every `Create` and `Put`.
- **Deleting keys is not a step.** Keys that left the file are deleted once every function deployed (the twin of the prune of Lambda
  versions): a hook of the close, with the lease held, that is not in the ledger and never fails the deploy. A failure is a warning, and
  the next deploy that completes deletes them. The names go into the OP (`secretsDeletedKeys`) and the log. A deploy that does not
  complete deletes nothing.
- **Rollback and revert never touch the secret.** `rollback` closes a pending SYNC_SECRETS FAILED without reading AWS (like ENSURE_IAM)
  and warns that the secret keeps whatever the call wrote. Both `rollback` and `revert` warn, per operation, that the secret was
  created or updated and give the command that moves AWSCURRENT back (`aws secretsmanager update-secret-version-stage ...`), and name the
  keys the deploy deleted with the command that restores them. Nothing runs it.
- **What never leaves memory.** The values. The ledger, the OP, the STATE, the report, the log, the spans and the error messages carry
  names and versions; an AWS error carries its operation and code, not its text. One exception, for the log line of a failed deploy
  only: `triggers.AWSDetail` adds the AWS message of the EventBridge calls PutRule, PutTargets, RemoveTargets, DescribeRule,
  ListTargetsByRule and DeleteRule (their inputs are rule names, target ids and ARNs), with `Value '...'` replaced and the text cut
  to 300 characters. It never goes to the step error, the ledger or the spans.

## Enabled mapping left on the unqualified function (DEV-1390)

Additive. When the alias already has a mapping for a source, `findMapping` keeps using it and used to ignore a mapping of the same source that was still attached to the unqualified function (a CloudFormation mapping retained from the Serverless stack): two Enabled consumers of one queue.

- Only the first deploy after the onboarding (`SyncInput.OnboardDeploy`, STATE.generation is the onboarding's) looks for it, so normal deploys make no extra call. SYNC_TRIGGERS then disables (never deletes) every Enabled mapping of a declared source that remains on the unqualified function after the alias mapping is in place. Each one is recorded in the step result as a mapping change with `duplicate: true` and `disabled: true`, with its previous values, and reported as a warning.
- The rollback enables it again (same undo as `disabled`); `VerifyUndo` reads it from the unqualified function. The record is part of the step result, so it exists only when the whole SYNC_TRIGGERS call succeeds: when a later write of the same call fails after the disable, nothing is recorded, the mapping stays disabled (the safe state) and the rollback does not enable it; enable it by hand if wanted. Older results have no `duplicate` field and behave as before.
- `VerifySync` does not accept the step while an Enabled mapping of a declared source remains on the unqualified function.
- `draft-deploy plan` warns `event-mapping-duplicate` for that case when the alias exists, before the deploy runs, on every plan run. A service already past its first deploy after the onboarding gets only that warning: the deploy does not touch the mapping, so it is disabled by hand (`aws lambda update-event-source-mapping --uuid <uuid> --no-enabled`).


## Drift block: the same words in every run (DEV-1408)

The run that finds a drift and every later run that finds the service BLOCKED by it end with `blocked.drift`. The `what` line (the one the Slack message shows) and the
`why` carry the changes: `2 field(s) changed outside draft-deploy: launchgame alias.routing 1331=1 → 1332=1; launchgame code.publishedSha256 gUQJfzy/2VjwbFut… → UWnhe2i6ButYN3uo…` (`planner.DriftError.Summary`:
function, field, old and new value, values cut at 16 characters, at most 3 fields and `and N more`, env values never). The `action` names how to continue: run `adopt` with a reason and deploy again (`deploy --adopt-drift --reason` adopts a drift in the same run only while the service is not blocked yet: on a BLOCKED service the deploy does not start), and says that resume and rollback do not apply. The blocking run writes the line in `OP.blockDetail` (`recover.BlockInput.Detail`); a later run reads it with the blocking
operation (`ServiceBlockedError.Reason` and `.Detail`). An operation blocked by something else, or written before the field existed, keeps `blocked.other`.
