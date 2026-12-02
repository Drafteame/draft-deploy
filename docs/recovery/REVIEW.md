# Review guide for the integration PR (#81)

Layer by layer guide for reviewing `rd/integration-pilot`: the layer tables (PR head, approved SHA, merge commit), the discrepancies found while integrating, the adaptation and fix branches merged after the layer approvals, and the chaos test branches. It was moved here from the body of the pull request, which only keeps the summary.

The tables were checked on tip `4cb1fc3` and the later merges are listed in the sections below; the MVP 1 work (functions in parallel, rollout strategies, resume after a kill in the hold, throttling, progressive prod rollout) entered through `rd/par-*` branches that are contained in `rd/integration-pilot` (`git log --first-parent` shows the merges). Rollout and throttling behavior: `docs/recovery/STRATEGIES.md` and `docs/recovery/RATE-LIMIT.md`; parity with `main`: `docs/recovery/PARITY.md`; runbooks: `docs/recovery/runbook-pilot-laptop.md` and `docs/recovery/runbook-exit.md`.

## How to review it (layers)

This branch is the integration of about 57 reviewed pull requests plus the follow-up fixes found while integrating them. Review it by layers, not as one 487-commit diff: for each layer, read the diff of its PRs against the approved SHA, then the adaptation commits listed in the second table. The layer table below gives, per PR, the head SHA, the SHA stated in its review (or "not recorded"), whether the head is contained here, and the merge commit through which it entered (`git log --first-parent`). Each individual PR will be closed with a comment linking this PR and that SHA; the Linear tickets stay linked.

<details>
<summary>Layer table, adaptation branches and chaos test branches</summary>


Tip of `rd/integration-pilot`: `09ef82c` (merges of the fix branches since `4cb1fc3`, listed below; the layer table was checked on `4cb1fc3`). Every PR head below was checked with `git merge-base --is-ancestor <head> <tip>` (the tip only moved forward since the check, by merges of the fix branches listed below). "Approved SHA" is the SHA written in the review verdict of the task table when one is stated; otherwise the column says so (it is never inferred).


## 1. Contracts (K0 and contract-N)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #24 | feat(recovery): add recovery contracts and opt-in flags [DEV-803] | `rd/k0-contracts` | `2e6e996` | not recorded | yes | `11f3436` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #30 | refactor(recovery): adjust stub test, bucket resolution, invoke and fault install contracts [DEV-863] | `rd/k0-contract-1` | `2ae6467` | not recorded | yes | `49a13cd` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #35 | refactor(recovery): add alias, permission, provisioned status and request id contracts [DEV-864] | `rd/k0-contract-2` | `92e3741` | not recorded | yes | `1f2a41c` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #36 | refactor(recovery): add architecture, VPC and update status contracts [DEV-865] | `rd/k0-contract-3` | `5f96f63` | not recorded | yes | `527421b` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #40 | refactor(recovery): add revision to steps and functions and document own-write limits [DEV-883] | `rd/k0-contract-4` | `b7be89c` | not recorded | yes | `9c26841` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #41 | refactor(recovery): add baseline SHA-256 to STATE [DEV-884] | `rd/k0-contract-5` | `950f1b6` | not recorded | yes | `c2aaf40` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #45 | refactor(recovery): add reauthorization audit fields to ops [DEV-885] | `rd/k0-contract-6` | `b1d67ca` | not recorded | yes | `6e61a27` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #51 | refactor(recovery): base generation in the manifest [DEV-821] | `rd/k0-contract-7` | `a401455` | not recorded | yes | `14a311f` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #53 | feat(recovery): contract-8 (cancel audit, BlockedAt, DynamoDBScanner, identity factory) | `rd/k0-contract-8` | `c23b604` | not recorded | yes | `18f4dba` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #64 | feat(recovery): contract-9 (OnboardGeneration, snapshot fields, CloudWatch/TriggerLister, obligations) | `rd/k0-contract-9` | `d1c9769` | not recorded | yes | `83b0212` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #69 | feat(recovery): contract-10 (env values never persisted; EnvKeys and RevisionID) | `rd/k0-contract-10` | `e3eca1d` | not recorded | yes | `10ca60e` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #73 | feat(recovery): contract-11 (persist alias BlueVersion and traffic class) | `rd/k0-contract-11` | `7f71eec` | not recorded | yes | `09000e3` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #74 | feat(recovery): contract-12, OP status FAILED [DEV-895] | `rd/k0-contract-12` | `e499da6` | not recorded | yes | `187fefd` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #78 | feat(recovery): contract-13, content-addressed baseline key [DEV-896] | `rd/k0-contract-13` | `cb857c8` | not recorded | yes | `ea51ab6` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #80 | Contract 14: the step carries its function [DEV-897] | `rd/k0-contract-14` | `b6956d7` | not recorded | yes | `e26c056` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 2. State store (S1-S7)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #25 | feat(recovery): add S3 baseline store [DEV-814] | `rd/s4-baseline` | `9e0f450` | not recorded | yes | `f77b208` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #38 | feat(recovery): add conditional DynamoDB store [DEV-811] | `rd/s1-store` | `a6a7781` | a6a7781 | yes | `b8ed6fb` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #42 | feat(recovery): add idempotent deploy requests [DEV-813] | `rd/s3-request` | `7405f83` | 9550cc9 | yes | `ef26ea8` | `7405f83` (RequestFailed): independent re-review of the contract-12 route (12 of 12 mutations killed). |
| #44 | feat(recovery): close deploys atomically [DEV-815] | `rd/s5-close` | `00bea68` | 2d2c113 | yes | `f39062a` | Contract-12 and contract-13 commits and the S4 follow-ups: independent re-reviews of the contract-12 and contract-13 rounds (see #74, #78, #25). |
| #46 | feat(recovery): add service lease with fencing [DEV-812] | `rd/s2-lease` | `1b38db0` | 1b38db0 | yes | `bfff579` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #54 | feat(recovery): onboard services on first deploy [DEV-816] | `rd/s6-onboard` | `04e8603` | 1de53a2 | yes | `7d2665e` | Contract-13 merge and `04e8603`: independent review of the contract-13 round and of the onboarding tests. |
| #55 | test(recovery): cover races on service state [DEV-817] | `rd/s7-races` | `7a595e7` | not recorded | yes | `e6aca14` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 3. Observation, planning and drift (L1-L5, M1)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #27 | feat(recovery): reject IAM permission removals [DEV-822] | `rd/l5-iam-rule` | `7c321e9` | 7c321e9 | yes | `62cad91` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #33 | feat(recovery): observe Lambda state [DEV-818] | `rd/l1-observe` | `91247d1` | not recorded | yes | `56bda6d` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #34 | feat(recovery): refuse onboarding while stack exists [DEV-846] | `rd/m1-stackcheck` | `603564f` | 603564f | yes | `13d8915` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #37 | feat(recovery): classify functions and order steps [DEV-819] | `rd/l2-classify` | `91837bb` | d5a1fa1 | yes | `ef128dd` | `91837bb`: independent one-pass review against the final tip: no findings. The other commits in the range are merges of the contract, L1 and L3 branches, reviewed in their own layers. |
| #39 | feat(recovery): detect drift against baseline [DEV-820] | `rd/l3-drift` | `64923db` | 138e76f | yes | `fd95379` | `f3d20f1`, `64923db`, `773b0de`: independent one-pass review against the final tip: no findings (2 Low notes on `env.values` masking by unrelated drift). `a95a702` (L1 env round): independent review in the L1 layer. |
| #43 | feat(recovery): check base generation and add reauthorize [DEV-821] | `rd/l4-generation` | `9c40482` | 9c40482 | yes | `664222e` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 4. Step engine and steps (X1-X9)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #31 | feat(recovery): protect baseline versions on prune [DEV-831] | `rd/x9-prune` | `aa28f1c` | not recorded | yes | `first-parent tip` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #57 | feat(recovery): add step engine [DEV-823] | `rd/x1-engine` | `8b4ba01` | 8cb15a5 | yes | `0c8a132` | Contract-14 commits (`Step.Function`, `Op.ReleaseSHA`, TAKEOVER rows): independent review of contract-14 (#80). |
| #59 | feat(recovery): verify unknown steps against AWS [DEV-824] | `rd/x2-verify` | `027c36d` | 027c36d | yes | `4267c26` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #60 | feat(recovery): add concurrency, async and tag steps [DEV-826] | `rd/x4-runtime-steps` | `7d23461` | 7d23461 | yes | `7d24431` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #61 | feat(recovery): add create and delete function steps [DEV-827] | `rd/x5-lifecycle` | `9776b1e` | 9776b1e | yes | `9fa451a` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #62 | feat(recovery): add alias and validation steps [DEV-828] | `rd/x6-alias` | `a0917c1` | 6f7be26 | yes | `086631d` | Alias and validation exports (`RestoreAfterResolvedMove`, `Healthcheck`, rollback return value): independent X6 review rounds. |
| #63 | feat(recovery): add code, config and publish steps [DEV-825] | `rd/x3-lambda-steps` | `6c7d196` | 42ddefb | yes | `5daef15` | `RevisionId` handed to the caller (`OnRevision`) and Inactive-version fix: independent X3 review rounds. |
| #65 | Use RevisionId in code, configuration, version and permissions [DEV-829] | `rd/x7-revisionid` | `894f27e` | not recorded | yes | `de04826` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #66 | IAM, HTTP API and triggers as registered steps [DEV-830] | `rd/x8-iam-http-triggers` | `67cea5e` | not recorded | yes | `47ae779` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 5. Run orchestration (G1, EXEC-SEAM)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #70 | Orchestrate the recoverable deploy: reservation, observation and plan [DEV-832] | `rd/g1a-run-plan` | `96559f8` | not recorded | yes | `9b059a2` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #71 | Injectable seam in the default deploy (no behavior change) [DEV-893] | `rd/exec-seam` | `e70a1d0` | not recorded | yes | `45eee2a` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #72 | feat(recovery): execute the plan and wire the opt-in in deploy [DEV-832] | `rd/g1b-run-exec` | `b551de9` | not recorded | yes | `5470bbb` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 6. Commands (prepare, verify, takeover, block, resume, rollback, adopt, status/cancel)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #26 | feat(recovery): add prepare command [DEV-809] | `rd/p1-prepare` | `4e94c76` | 9943078 | yes | `c778e67` | `4e94c76`: independent one-pass review against the final tip: no findings. |
| #32 | feat(recovery): deploy from S3 package with hash check [DEV-810] | `rd/p2-verify` | `1f5ffd1` | not recorded | yes | `first-parent tip` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #47 | feat(recovery): add status and cancel commands [DEV-839] | `rd/r6-status-cancel` | `9d05ae0` | 692236f | yes | `6b5f0c9` | `29844ee`: independent one-pass review: 1 Medium (a live onboarding was shown as interrupted), fixed in `ffba5c5` and merged in the integration. `9d05ae0`: no findings. |
| #56 | feat(recovery): add takeover command [DEV-835] | `rd/r2-takeover` | `9eb149d` | not recorded | yes | `b215f03` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #58 | feat(recovery): block services with reason [DEV-834] | `rd/r1-block` | `3037ece` | 3037ece | yes | `98f607e` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #75 | adopt command and --adopt-drift with reason [DEV-838] | `rd/r5-adopt` | `a98731c` | not recorded | yes | `feeca41` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #76 | rollback command [DEV-837] | `rd/r4-rollback` | `9a8fd87` | not recorded | yes | `9b9b148` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #77 | resume command [DEV-836] | `rd/r3-resume` | `6685078` | not recorded | yes | `c6f0bc3` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 7. Telemetry (O0, O1, O4)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #48 | feat(recovery): add tracing contract for recovery steps [DEV-886] | `rd/o0-telemetry` | `2a48052` | not recorded | yes | `15dbb80` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #49 | docs(recovery): add tracing diagnosis guide [DEV-890] | `rd/o4-tracing-guide` | `009a73d` | not recorded | yes | `f633ba8` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #50 | feat(recovery): trace baseline, prepare, IAM rule, observe and prune [DEV-887] | `rd/o1-retrofit` | `02a3391` | not recorded | yes | `3c56e56` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #52 | feat(recovery): telemetry contract additions (resolution, onboard stack, cancel, reauthorize) | `rd/o0-contract-1` | `2ab4f2b` | not recorded | yes | `173f9fa` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## 8. Test infrastructure and runbooks (B1, B2, T0, T2, REG-1)

| PR | Title | Branch | PR head | Approved SHA (verdict) | Head in integration | Entered the integration through | Post-approval commits reviewed in |
|---|---|---|---|---|---|---|---|
| #28 | test(recovery): add AWS and GitHub fakes [DEV-807] | `rd/b1-fakes` | `f3d5a17` | not recorded | yes | `first-parent tip` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #29 | test(recovery): add fault injector and cut points [DEV-808] | `rd/b2-fault` | `32de99b` | not recorded | yes | `37fed2b` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #67 | Parity suite of Lambda fakes against a disposable Lambda [DEV-892] | `rd/t0-fake-parity` | `7ec240d` | not recorded | yes | `0428c2f` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #68 | Regression test: without flags the deploy does the same as main [DEV-891] | `rd/reg-1-no-flags-main` | `76b906f` | not recorded | yes | `0117567` | n/a (the head is the reviewed state, or the layer was approved as a whole) |
| #79 | Emergency runbook: move the alias by hand and adopt [DEV-860] | `rd/t2-emergency-runbook` | `5cb0928` | not recorded | yes | `6fd80ba` | n/a (the head is the reviewed state, or the layer was approved as a whole) |

## Discrepancies

- #26 `rd/p1-prepare`: PR head `4e94c76` differs from the SHA stated in the verdict (9943078). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #37 `rd/l2-classify`: PR head `91837bb` differs from the SHA stated in the verdict (d5a1fa1). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #39 `rd/l3-drift`: PR head `64923db` differs from the SHA stated in the verdict (138e76f). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #42 `rd/s3-request`: PR head `7405f83` differs from the SHA stated in the verdict (9550cc9). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #44 `rd/s5-close`: PR head `00bea68` differs from the SHA stated in the verdict (2d2c113). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #47 `rd/r6-status-cancel`: PR head `9d05ae0` differs from the SHA stated in the verdict (692236f). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #54 `rd/s6-onboard`: PR head `04e8603` differs from the SHA stated in the verdict (1de53a2). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #57 `rd/x1-engine`: PR head `8b4ba01` differs from the SHA stated in the verdict (8cb15a5). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #62 `rd/x6-alias`: PR head `a0917c1` differs from the SHA stated in the verdict (6f7be26). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.
- #63 `rd/x3-lambda-steps`: PR head `6c7d196` differs from the SHA stated in the verdict (42ddefb). The PR head is an ancestor of the integration; the verdict SHA is an earlier or later state of the same branch.

- PRs whose approval is recorded only in the chronological log (no row in the task table): #30, #35, #36, #40, #41, #45, #48, #49, #50, #51, #52, #53, #64, #65, #66, #67, #68, #69, #70, #71, #72, #73, #74, #75, #76, #77, #78, #79, #80.

## Not part of this integration

- #20 `feat/sync-ejson-secrets` and #23 `feat/otel-tracing` are unrelated to recoverable deploys and are not included.

## Adaptation and fix branches merged after the layer approvals

| Branch | Tip | What it changes | Entered through |
|---|---|---|---|
| `rd/pilot-adapt-c13` | `8b57efe` | Plumbs the content-addressed baseline reference (contract-13) through adopt, rollback, resume and run | `be97864` |
| `rd/pilot-adapt-g1b` | `2ab3e00` | Op.ReleaseSHA, mandatory GITHUB_SHA, exit code 6, plain-function ARN | `d0c1fb9` |
| `rd/pilot-adapt-r3` | `7634aff` | Resume adapted to Step.Function and ReleaseSHA; bounded AllowAfterFailed | `4ae023d` |
| `rd/pilot-adapt-r4` | `0b077ea` | Rollback adapted: immediate alias restore, pending steps resolved by the engine, SYNC_TRIGGERS refused before the lease | `52c7337` |
| `rd/pilot-adapt-r5` | `19f3c92` | Adopt reason validation and release SHA in status | `db765e2` |
| `rd/pilot-runbooks` | `c13ae2a` | Emergency and onboarding runbooks match the final behavior | `9f5c9fc` |
| `rd/pilot-failed-routing` | `9d9b2ea` | A failure before any alias moved closes FAILED with the service AVAILABLE; onboarding busy exits 5 | `026d3d8` |
| `rd/pilot-stale-rerun-v2` | `17c5b23` | A re-run of the same package after its own ROLLED_BACK proceeds | `1e2772a` |
| `rd/pilot-ddb-resilience` | `e29dfa1` | Bounded backoff for all conditional DynamoDB writes; FAILED when a step INTENT never landed; one block-reason rule | `e45f00d` |
| `rd/pilot-resume-false-success` | `e99dd34` | Resume proves the rollout (version published by this operation) before skipping to validation | `7ec04d0` |
| `rd/pilot-alias-unify` | `9033ba0` | Close outcome by final state (FAILED when no alias moved); lease guard in onboarding | `6ea0bc3` |
| `rd/pilot-latest-config` | `4f67a69` | The manifest is compared with $LATEST; faithful test observation | `847f32d` |
| `rd/pilot-cleanup` | `20f12d8` | Review follow-ups: tests and docs only | `a7a239f` |
| `rd/pilot-status-onboarding` | `ffba5c5` | `status` shows a live onboarding as in progress, not interrupted | `b09ff30` |
| `rd/pilot-t0-fidelity` | `995003b` | First parity run against AWS: the Lambda fake mimics AWS (env key pattern, RevisionId changes of concurrency and tags, 409 while an update settles, pagination, validations, policy revisions) and the fixtures that assumed an instantly settled function | `e9ea87d` |
| `rd/pilot-revision-settled` | `ba1204c` | The RevisionId chained to the next call is the settled one, not the one in the update response (AWS changes it in between); the fake moves it by default | `5c8b2df` |
| `rd/pilot-t0-fidelity2` | `888abe3` | Second parity run: provisioned concurrency and qualified permissions RevisionIds, duplicate statement conflict, new scenarios for the next run | `5192454` |
| `rd/pilot-l3-metadata` | `b095832` | Drift of the same version is never `env.values`; provisioned/reserved concurrency is reported as info, not drift; the plan warns when it removes or sets a concurrency value (same as the non-recoverable deploy) | `d0d8ead` |
| `rd/pilot-t0-fidelity3` | `65d88fa` | The Lambda fake models provisioned concurrency re-provisioning on an alias move; REG-1 goldens regenerated from main | `0b04522` |
| `rd/pilot-alias-provisioned` | `a79e98d` | UpdateAlias is resent after a 412 that only changed the RevisionId (bounded, lease-guarded); the close waits for provisioned concurrency READY and observes once more; a Put waits for an IN_PROGRESS config | `b7a4219` |
| `rd/pilot-pcput-reject` | `e937e34` | AWS rejects a provisioned concurrency Put during IN_PROGRESS with a 400 (measured): the fake does the same and a 400 is re-read, waited for and resent (bounded) instead of failing the step | `8eb33d3` |
| `rd/pilot-review-followups` | `16a5364` | Tests and docs from the final review (lease guard on every resend, exact read counts, renewer alive during the close wait) | `793d458` |
| `rd/pilot-iam-flags` | `0c55d2d` | `deploy --allow-iam-removal --reason` in recoverable mode; without the flag a permission removal is rejected before any write | `ab700e3` |
| `rd/pilot-log-retention` | `cbd4047` | `logRetentionDays` is applied by the recoverable deploy as the non-recoverable one does (best effort, warning on failure) | `6833429` |
| `rd/pilot-cancel` | `6a96be3` | `cancel` works: it takes the turn without changing availability or the active operation, closes an operation with no effects (recording a hashed actor and a validated reason on the operation), and gives the turn back on every error path | `e1f39b1` |

## Chaos test branches (one test per row of the failure matrix)

| Task | Ticket | Area | Branch | Tip | Entered through |
|---|---|---|---|---|---|
| T1a | DEV-849 | GitHub Actions | `rd/t1a-chaos-github` | `75de646` | 35761d9 |
| T1b | DEV-850 | S3 | `rd/t1b-chaos-s3` | `bb8f6ad` | 1e2772a (through pilot-stale-rerun-v2) |
| T1c | DEV-851 | DynamoDB | `rd/t1c-chaos-dynamodb` | `f2b2f09` | e45f00d (through pilot-ddb-resilience) |
| T1d | DEV-852 | Races on STATE | `rd/t1d-chaos-state-races` | `2159a12` | ee52004 |
| T1e | DEV-853 | Lambda API | `rd/t1e-chaos-lambda` | `44dacc6` | 6ea0bc3 (through pilot-alias-unify) |
| T1f | DEV-854 | Broken new version | `rd/t1f-chaos-broken-version` | `0d8bcc7` | e4d61ba |
| T1g | DEV-855 | AWS credentials | `rd/t1g-chaos-credentials` | `2810fb7` | 64037b1 |
| T1h | DEV-856 | IAM, HTTP API and triggers | `rd/t1h-chaos-iam-httpapi-triggers` | `c91a50b` | 7ec04d0 (through pilot-resume-false-success) |
| T1i | DEV-857 | Human actions | `rd/t1i-chaos-human` | `316cd0b` | 847f32d (through pilot-latest-config) |
| T1j | DEV-858 | Deleting functions | `rd/t1j-chaos-delete` | `4e34b58` | 331ffe2 |
| T1k | DEV-859 | AWS region | `rd/t1k-chaos-region` | `62c8ee4` | 845c931 |


</details>

## Known gaps of the MVP 1 mutation review (DEV-918)

The independent mutation review of the MVP 1 delta (parallel executor, resume and rollback, strategies, throttling) ran several hundred mutations and every survivor that was a missing test got a test. Three mutants were left alive on purpose:

- `rollback_health.go`: a `lease.Guard()` before the healthcheck `Invoke` of a rollback has no test. A deterministic test needs the lease lost between the alias write and the invoke, which is racy against the renewer; the exposure is one invoke of the old version after a lost lease.
- `resume_staged.go` (`stageCtx`): a FAILED `VALIDATE_STAGE` row followed by a resumable split is hard to build in the fakes, so its retry permission is not pinned.
- `resume_staged.go`: the `len(weights) == 1` shape check without the blue check has no test; it only matters for a function with no baseline.
- `exec.go` (`restoreOne`): without the `BlueVersion` check the only difference is the text of the report; accepted.
- `exec.go` (`rollbackIfMoved`): removing the `x.parallel` guard in its default branch only changes the timing (restore inside the lane versus the pooled restore); accepted.
- `exec_parallel.go`: skipping `enterPhase` of the release is not asserted, because the phase progression is not an outcome; accepted.
- `exec_parallel.go`: failing `ENSURE_IAM` through `fail()` instead of `failStep()` ends in the same `BLOCKED` outcome, so no test can tell them apart; accepted.
- `exec_parallel_strategy.go` (`sharedWindow`): no lease guard before the CloudWatch read of a window-judged hold (a canary stage without the window or a gradual bake); the read does not mutate anything; accepted.
- Design note, not fixed: `store.gateWrite` waits for the write gate without honoring the context, so a lease renewal queued behind a write that hangs is not bounded by `RenewTimeout`. The local `Guard` still protects every AWS call, so the exposure is a late renewal, not a late mutation.

## CI lines

The pull request workflow has one job per line: Unit (`go test -timeout 20m -skip TestChaos ./...`) and Chaos (`go test -race -timeout 20m -run TestChaos ./internal/recovery/...`) on every pull request; Fault injection (`go test -race -tags=faultinject -timeout 40m ./internal/recovery/...`: every step of a deploy is cut at every point and the deploy must end in an allowed outcome), Recoverable parity (`go test -tags=parity ./...`: the recoverable mode covers the capabilities of `main`, the matrix of `PARITY.md`) and Classic deploy unchanged (`go test -tags=regression -timeout 20m ./internal/recovery/regression/`, the REG-1 suite: without the recovery flags the deploy makes exactly the same AWS calls as `main`, 44 scenarios against goldens of `main`) only for `mq-bot-*` head branches (the Aviator merge queue, not enabled in this repository yet) and on `workflow_dispatch`. The slow golden tests of `internal/recovery/regression` (about 7 minutes: `TestNoFlagsDeployMatchesMain`, the EXEC-SEAM tests and `TestGoldenIsFromMain`) have the build tag `regression`; the fast rules of the package (`TestRecoveryImportersAreAllowlisted`, `TestDefaultDeployPathDoesNotDependOnRecovery`, `TestResolveWithoutRecoveryConfigIsDisabled`) run in Unit. Merge checklist until Aviator is enabled: `gh workflow run pull_request.yml --ref <branch>` and wait for Fault injection, Recoverable parity and Classic deploy unchanged before merging. The dispatched run is not shown in the checks of the pull request: look for it in Actions and put the link of the green run in the body.
