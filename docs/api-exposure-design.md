# draft-deploy control plane: design

Status: **plan only**, plus a read-only POC (`internal/recovery/opsapi`, `cmd/opsapi-poc`).

- Nothing here is activated or requested.
- Every change is a recommendation for the team to decide, GitHub settings and the spike included.
- Every number is either measured, with its sample and links, or marked **ESTIMATED** on the same line.

Target: every deploy action goes through one draft-deploy API. The web front, GitHub Actions and the CLI are its
clients. It is the only place with authorization, the two-person rule, audit and execution.

## 0. Design rules, in priority order

1. **No added time.** A deploy through the API lasts what it lasts today through the CLI or CI, plus the HTTP request. There are no queues, no polling, no container start-up and no synchronous step that costs seconds.
2. **Easy to deploy and operate.** Few pieces, no clusters, nothing that deploys itself.
3. **Everything centralized.** One authz, one approval model, one audit, one executor.

Hard boundary: nothing in this plan writes to, deploys to or reads AWS prod (`632258128187`). Prod data comes only
from logs of GitHub Actions runs that already happened.

---

## 1. MVP (phase 1): read-only API

**What it is.** A read-only HTTP API over the draft-deploy ledger, one instance per AWS account. A front shows deploy
state to people who have no AWS credentials.

**Included:**

- **Per account** (feature `636385746594`, dev `776658659836`, prod `632258128187`):
  - one API Gateway HTTP API with a JWT authorizer against WorkOS AuthKit (the employee IdP);
  - one API Lambda.
- **Routes**, under `/v1/stages/{stage}/`:

  | Route | State |
  |-------|-------|
  | `services/{service}/status` | In the POC |
  | `blocked` | In the POC |
  | `services` | New reader: Scan on `SK = STATE` |
  | `services/{service}/ops` | New reader: paginated Query on `OP#` |
  | `services/{service}/ops/{operationId}` | New reader |

- **Permissions.** The API Lambda can only read the ledger: IAM `dynamodb:GetItem`, `Query` and `Scan` on `draft_deploy_state`, and in code the store sits on `ReadOnlyDynamoDB` (in the POC).
- **Authorization.** One WorkOS permission, `deploys.read`. Requests are logged one structured line each (POC: `SlogAudit`).
- **Deployment.** Terraform in `infra-draftea` (one module, three instances). The Lambda zip comes from the draft-deploy release, pinned by sha256. The API never deploys itself.

**Not included** (see §5 and later): actions, approvals, the worker, an actions table, Object Lock, more than one
WorkOS client, the CLI through the API, GitHub OIDC and step 0.

**Clients do not change.** The CLI and the GitHub workflows stay exactly as today. The front is a consumer, out of
scope here: any internal front, or a minimal static page.

**Cost to build: ESTIMATED 1–2 engineer-weeks.**

- The Lambda handler around the POC: about 2 days.
- WorkOS authorizer and configuration: about 1 day.
- Three readers and their tests: about 2 days.
- Terraform module: about 2 days.
- Monitors and `entity.datadog.yaml`: about 1 day.

**Cost to run: ESTIMATED under USD 5 per month per account.** API Gateway and Lambda at internal traffic, plus a few
Scans on a small table. Two monitors: 5xx and authorizer denials.

**Gate before building it:** the dev spike of §3. The plan owner set this gate. Technically, the spike measures the
phase 2 pieces (invoke, worker, Step Functions) and decides whether phase 2 is viable; the read-only MVP does not
depend on its results.

---

## 2. Measurements so far

### Prod deploys, from GitHub Actions logs

Source: the `Apply deploy plan` step of `Deploy usertracking (prod)` in `Deploy Services (V2)` runs, read with
`gh run view <run> --job <job> --log`. Only runs where draft-deploy owned the service count. Earlier runs were
Serverless Framework deploys.

| Run | Tag | Apply step | Upload | Prepare | Publish | Live at | Strategy |
|-----|-----|------------|--------|---------|---------|---------|----------|
| [48863397149](https://github.com/Drafteame/api/actions/runs/48863397149) | v0.1460.0 | 95 s | — | — | — | — | gradual 5/20/50/75 |
| [49302545197](https://github.com/Drafteame/api/actions/runs/49302545197) | v0.1461.0 | 85 s | — | — | — | — | gradual 5/20/50/75 |
| [49321821566](https://github.com/Drafteame/api/actions/runs/49321821566) | v0.1462.0 | 99 s | — | — | — | — | gradual 5/20/50/75 |
| [49540063018](https://github.com/Drafteame/api/actions/runs/49540063018) | v0.1464.0 | 247 s | 2.7 s | 18.4 s | 11.5 s | 218 s | gradual 5/20/50/75, bake 0 |

"—": the draft-deploy version of that run did not log phases.

- **n = 4 for totals:** median 97 s, max 247 s. **n = 1 for the phase breakdown.**
- **Below the n = 5 required. No conclusion is drawn from these numbers.**
- In the one run with phases, the traffic swap took 185 s (from publish to "live at"). The configured holds were 4 stages of 45 s, 180 s in total. That leaves about 5 s of real work. This is n = 1.

### Dev deploys

One run with phase logs: [49822357077](https://github.com/Drafteame/api/actions/runs/49822357077).

| Apply step | Upload | Prepare | Publish | Live at | Strategy |
|------------|--------|---------|---------|---------|----------|
| 63 s | 3.5 s | 13.5 s | 11.6 s | 33 s | direct |

n = 1.

### Why the sample is small, and how to grow it

- Phase logs exist only since draft-deploy 0.18.x (runs from 2026-12-15).
- Only three services are on draft-deploy today: `usertracking`, `live-stats` and `platform-test`. The `live-stats` prod runs inspected (11 tags, v0.1455.0 to v0.1466.0) log no phases.

**Gate:** collect at least 5 strict-stage runs with phase logs from normal releases, then report the median and p95 of
upload, prepare, publish, swap, and configured holds versus real work. Nothing is triggered for it; the data arrives
with releases and service migrations.

### Defaults read from code (configuration, not measurements)

| Setting | Value |
|---------|-------|
| `DefaultProdSteps` | 5/20/50/75 |
| `DefaultProdStageHold` | 45 s |
| `FirstDatapointMaxWait` | 90 s |
| `StrictDefaultBake` | 120 s |

Source: `internal/recovery/strategy/resolve.go` and `feasibility.go`.

## 3. Dev spike: measure the critical path (not executed; runs only if phase 1 is approved)

**Purpose.** Replace every ESTIMATED row of the latency budget (§4) with measurements. It runs in dev
(`776658659836`) only, never in prod, and triggers no deploy workflow.

**Resources**, all tagged `purpose=opsapi-spike`, `owner=platform` and `expires=<date + 2 days>`:

| Resource | Role in the spike |
|----------|-------------------|
| API Gateway HTTP API, no authorizer | Measures API Gateway overhead alone |
| A second HTTP API with a JWT authorizer, or JWT verification inside the API Lambda with a test key | Measures JWT cost |
| API Lambda (Go, arm64) | Verifies the JWT, does one conditional `PutItem` on a temporary table, then `Invoke` with `InvocationType=Event` on the worker. Logs epoch-ms timestamps at each point |
| Worker Lambda (Go, arm64) | Built from this repo with the engine imported. Its handler logs the epoch-ms start and runs one read-only `status` against the dev ledger. No write, no deploy |
| Step Functions Standard state machine with one Lambda task | Why: §5.2 chooses between self-chaining and a Step Functions loop by this number (async invoke versus `StartExecution`). Dropped if §5.2 settles on self-chaining |
| DynamoDB table `opsapi-spike-actions` | On-demand, temporary |

**Metrics**, each n = 5 cold and n = 5 warm, reported as median and max:

1. API Gateway overhead: client time minus Lambda duration.
2. JWT verification in the Lambda.
3. Conditional `PutItem` latency.
4. Async invoke: the API's log timestamp to the worker handler start.
5. `StartExecution` to the worker handler start.
6. Worker cold start (`Init Duration` in the `REPORT` line) and warm start.
7. Worker zip and binary size.

A cold start is forced by updating an environment variable between invocations.

**Runbook:**

- A script with `set -euo pipefail` and profile `draftea-dev` creates the resources.
- Loops are capped at 5 + 5 invocations per metric.
- Teardown deletes everything tagged `purpose=opsapi-spike` (found with `aws resourcegroupstaggingapi get-resources --tag-filters Key=purpose,Values=opsapi-spike`). A final listing must come back empty.
- If the run aborts, the `expires` tag marks leftovers for the same teardown.

**Needs an OK before running:** AWS writes in dev (creating and deleting the resources above).

## 4. Latency budget (rule 1), all ESTIMATED until §3 runs

| Step | Path | Added time |
|------|------|-----------|
| API Gateway | Critical | ESTIMATED 10–30 ms |
| JWT verification (cached JWKS) | Critical | ESTIMATED <1 ms warm, ~100 ms when a cold container fetches the JWKS |
| Authz | Critical | ESTIMATED <1 ms |
| Conditional put of the request | Critical | ESTIMATED 5–10 ms |
| Starting the worker: async invoke, or `StartExecution` (§5.2) | Critical | ESTIMATED 20–100 ms |
| Worker cold start (Go, engine imported) | Critical | ESTIMATED 100–300 ms; 0 warm |
| Engine run | Critical | 0: same engine and AWS calls as CI. To confirm with a multi-service release in dev (§5.4) |
| Continuation between checkpoints | Critical only outside holds | 0 inside a hold; otherwise one invoke |
| Outcome, audit copies, Slack | Off | 0, asynchronous |
| CI waiting for the result | Not the deploy | Long-poll returns at most ESTIMATED 1 s after the end |

Critical-path total: **ESTIMATED under 1 s**.

---

## 5. Later phases (hardening), each behind its gate

### 5.1 Step 0, no new service (recommended first)

1. **GitHub OIDC to one IAM role per environment, then delete the static AWS keys.** The trust pins `sub = repo:Drafteame/api:environment:api-prod`, and the same for the other environments. To verify: whether the `sub` template can also pin `job_workflow_ref` or `event_name`.
2. **Split prod by ref.** `api-prod` (branch policy `main`, `v*`, no reviewers) serves the `v*` tag push, `Manual deploy (V3)` from `main`, and `Recover service`: the normal release needs no new approval, and rollback or recover is one person. `api-prod-manual` (required reviewers, prevent self-review, no admin bypass) serves `Manual deploy (V3)` from any ref that is not `main` or `v*`. Every `main` commit is already reviewed: the `Block main` ruleset has no bypass actors and requires a pull request, one approval, code owners and last-push approval. `can_admins_bypass` is turned off on both, and every manual prod run (`Manual deploy (V3)`, `Recover service`) posts a Slack alert.

Control on `api-prod` runs: `Manual deploy (V3)` takes a free `version` input (branch, tag or SHA). Its
`validate_prod_version` job, which runs from `main` and is covered by `Block main`, resolves it to a SHA and refuses
anything that is not `main` or a `v*` release tag on `main`. Step 0 keeps that check; without it a run from `main` with
`version=<other SHA>` would put unreviewed code in prod with one person.

**Open decision: the non-main path.** Today code not on `main` cannot reach prod: the workflow check above plus the
`api-prod` branch policy (`main`, `v*`). `api-prod-manual` would open that door (for example, a hotfix without a
merge), with two people. Recommended: keep the door closed unless a concrete need is named. Then `api-prod-manual`
and all approval machinery in §5.2 go away (`PENDING_APPROVAL`, approve and reject endpoints,
`deploys.approve.prod`, expiries, front-only approval), and no two-person rule is needed.

Accepted residual: anyone with write access can manually deploy a reviewed `main` commit to prod, alerted. Today that
run can also weaken the rollout (`error_threshold`, `bake_seconds`, `step_seconds`, `steps`, `strategy`); prod
requires a `reason` and the alert lists the changed values.

Facts read on 2026-12-16 with `gh api`:

- `api-prod` has only a branch policy (`main`, `v*`) and `can_admins_bypass: true`.
- Rulesets: `Block main` (1 approval, code owners, last push, no bypass); `Lock release tags`; `Protect release tags` (creating `v*` is blocked except for one bypass user).

What is left after step 0: one audit, authz decoupled from GitHub, and actions from the front. That is what phase 2
would add.

### 5.2 Phase 2: the API executes

**Gate:**

- The spike passes (§3).
- A feasibility spike shows the six actions (deploy, rollback, revert, resume, cancel, takeover) run in a Lambda from a package ref. It must cover:
  - no checkout;
  - PKL resolved by CI into the manifest (the engine runs the `pkl` binary today);
  - an EJSON decision;
  - `resume` without `releaseSha`.
- The migration of the 74 services has finished.
- One WorkOS client (audience) per instance; the MVP uses one client, which is acceptable for read-only.

**Executor: the draft-deploy engine imported into a worker Lambda, in process.** There is no container, cluster or
build service. CodeBuild and Fargate were rejected by rule 1: they take tens of seconds to start.

**How runs continue past 15 minutes.** Two options, to be decided by spike measurements:

| | Self-chaining (async invoke of itself) | Step Functions Standard, 3 states (invoke worker sync → `continue` loops back → catch records the outcome) |
|---|---|---|
| Delivery | At least once, 2 retries by default, throttle retries for up to 6 h | Synchronous invoke; retries only as configured |
| Throttled worker | Silent backoff | The task fails at once and visibly |
| Duplicate hop | Possible: needs a lease handoff fenced by hop number | Not by design; the fence stays as defence |
| Dead run (OOM, timeout) | Needs a watchdog | Catch records `FAILED`; the execution history shows it |
| Version skew | Must invoke a qualified version | The execution input pins the version ARN |
| Recursion guard | Lambda stops about 16 chained invokes; it must be set explicitly per function | Not involved |
| Extra pieces | Watchdog and recorder | One state machine; no recorder |
| Start time | ESTIMATED 20–50 ms | ESTIMATED tens of ms (measured in §3) |

**Recommendation:** Step Functions, if §3 confirms the start time. It removes the watchdog, the recorder and the
ambiguous retries.

**Required in both options:**

- Reserved concurrency for the worker and the API, sized to the largest release.
- No automatic retries.
- A hop cap in code.
- The lease handoff is a conditional write on the hop number.
- A throttled start fails fast and raises an alert.
- An alarm on any action `STARTED` with no live run and no ledger heartbeat for N seconds. It marks the action `FAILED` and the service `BLOCKED`. The on-call runs `resume` or `rollback` from the front.

**Execution binding (N3).**

- The worker receives only `requestId`. The original OIDC token of a CI deploy is stored in the action row and read from there, never passed in the execution input, so it does not land in the Step Functions history; `states:GetExecutionHistory` is restricted anyway. It reads the action row (read-only on the actions table) and checks its state and `paramsHash`.
- It binds the run in one ledger transaction:
  - put `EXEC#<requestId>` if absent, so a request runs once;
  - check that `STATE.generation` equals `expectedGeneration`.
- For CI deploys, the worker verifies the OIDC token again. A compromised API Lambda can then no longer deploy new code.
- For people's actions, the API Lambda is part of the trusted base. A forged approval is visible afterwards in the locked audit copy.
- The version is pinned: the API records the qualified worker version in the action, and every continuation uses it (N5).

**Identity.**

| Client | Mechanism |
|--------|-----------|
| Front | WorkOS JWT, one client per instance |
| GitHub Actions | GitHub OIDC JWT, checked by the API |
| CLI | SigV4 with IAM Identity Center |

Approvals go only through the front, until both directories are proven to come from the same source.

**CI binding (B1, N4).** A prod CI deploy requires:

- `event_name = push`;
- `workflow_ref` of `Deploy Services (V2)` on `main` or a `v*` tag;
- `job_workflow_ref` of the backend-ci deploy workflow;
- a package whose upload was authenticated by a token with the **same `sha`, `run_id` and push event**. The API stores that binding with the package hash when it issues the presigned URL; the manifest is not trusted for it;
- for a tag, a **main-commit record**: every push to `main` presents its OIDC token to each instance (`POST /commits`).
  - Repair when that run failed: re-run the job in GitHub. The re-run keeps the sha and the event.
  - There is no backfill endpoint, so there is no bypass.
  - `POST /commits` runs in its own non-blocking job: a failure never blocks a merge.
  - A tag pushed before its commit record lands is refused. The tag run retries the check for up to 2 minutes, then fails with the re-run instruction.

`workflow_dispatch` tokens are refused for prod deploy actions. They are accepted only to upload a package bound to
a `requestId`, with token sha equal to the request sha. A one-person manual deploy also needs that sha in the
main-commit record. A non-main deploy (only if that path is kept) also needs the request `APPROVED`.

Order for a manual deploy: request, approval when needed, then the dispatch build and upload, then start. Build plus
upload of one service took 21.1 s in one run (prepare 18.4 s, upload 2.7 s, MEASURED n=1), plus runner start-up
(ESTIMATED 30–90 s). The approval-to-start expiry is therefore 30 minutes, ESTIMATED with margin; the spike measures it.

One-person prod requests may not weaken safety: a higher error threshold, shorter bake or hold, fewer steps or a
different strategy are refused; break-glass covers the rare real need. `Recover service` today takes free-form
`extra_args`; phase 2 removes it, since the API takes no free-form flags.

**backend-ci.** `v0` is a moving tag: backend-ci `release.yml` force-moves it (`git tag -f`), and today it points to
`4cc2d55` (v0.47.0). backend-ci merge and tag rights are therefore a root of trust (§5.3). The API records
`job_workflow_sha` in the audit. Pinning by SHA was rejected: every backend-ci release would block prod deploys until
the pin changes.

**People rules** (product decision):

| Action | People |
|--------|--------|
| `rollback`, `revert` to one of the last 3 generations and within 14 days | One, with a reason, an immediate alert and a review afterwards |
| `cancel`, `takeover`, `resume` of an approved op | One |
| Manual `deploy` of code on `main` | One: `Block main` already reviewed it. The sha must be in the main-commit record; no safety-weakening overrides |
| Manual `deploy` of code not on `main` | Two |
| CI `deploy` (merge to `main` deploys dev, `v*` tag deploys prod) | Pull request review (`Block main`), no new approval |

The two-person path is the only way code not on `main` reaches prod. Its package upload token is bound to the
approved request, not to a push event.

**Requests and approvals.**

- Table: `draft_deploy_actions` per account (`SK = ACTION#<requestId>`).
- States, forward only: `PENDING_APPROVAL → APPROVED → STARTED → SUCCEEDED | FAILED`, plus `REJECTED` and `EXPIRED`.
- Expiry: 30 minutes pending, 30 minutes from approval to start (ESTIMATED, see the order above).
- Parameters are immutable, and `version` is pinned to a SHA.
- Approval is one conditional update: `requesterSubject <> :approver AND expiresAt > :now`.

**Audit.** The actions table is the source of truth, with its own IAM boundary:

| Principal | Actions table | Ledger |
|-----------|---------------|--------|
| API Lambda | Writes | Reads only |
| Worker | Reads only | Writes |
| Break-glass role | No access | Writes |
| Step Functions role (DynamoDB integration) | Writes `STARTED` and the outcome | No access |

Its stream goes to S3 Object Lock in compliance mode, and CloudTrail data events are on.

**The front shows worker logs by `requestId`.** Debugging a deploy must not need AWS access.

**Measurement before go-live:** n = 5 per action, through the API versus today, including a release of many services
at once in dev. The worker in prod shares Lambda API rate limits with every concurrent deploy.

**Migration credential (M4):** a GitHub App with `actions: read`, installed only on Drafteame/api, while `gha:` lease
owners can be open. It cannot cancel runs. It is removed in phase 3, and it is the only long-lived credential.

### 5.3 Roots of trust and other doors (gate before deleting the prod path through GitHub)

| Door | Plan |
|------|------|
| People and roles with write on prod Lambda, CloudFormation or `draft_deploy_state` | Inventory by someone with prod read; keep only the worker, break-glass and the Terraform apply role |
| Principals with `lambda:InvokeFunction` on the worker or `states:StartExecution` on the state machine | In the same inventory |
| `infra-draftea` merge rights and apply credentials | Owns the permission mapping, the roles and the artifact hashes. Code owners `platform`, two approvals, apply through OIDC |
| backend-ci merge and tag rights | `v0` moves; same review rules |
| WorkOS admins, GitHub org admins, the `v*` tag bypass user | Named lists; changes alerted |

The control plane enforces on top of these people; it cannot protect against them.

### 5.4 Break-glass (API down, from phase 2)

- The CLI in direct mode with `draft-deploy-breakglass`.
- The role is assumed through Identity Center only, with MFA, for at most one hour.
- The alert fires on `AssumeRoleWithSAML` (AWS documentation; the drill confirms it). `--reason` is client-side and is not the control.
- It uses the same ledger and lease, so there is no split brain.
- **Gate before deleting the GitHub prod path:** a drill with the API off, done by a member of the real group, with the time measured and the alert checked.

### 5.5 Phase 3: clean-up

Remove the `gha:` path and the GitHub App.

## 6. Alternatives

| Option | Verdict |
|--------|---------|
| Engine in process in a worker Lambda | Chosen |
| CodeBuild, Fargate | Rejected: rule 1 (tens of seconds to start) and rule 2 |
| API dispatching GitHub workflows | Rejected: runner start-up; a GitHub App with `actions: write`; GitHub stays a bypass |
| Drafteame/api as home | Rejected: deployed by the pipeline it controls; cannot import the engine |
| platform-idp as home | Rejected: static keys, an API key with no actor, a second IdP |
| One instance for all accounts | Rejected: cross-account deploy trust |
| Step 0 only | Valid if the team does not want a front or one audit trail |

## 7. The POC in this PR (MVP seed)

What it proves:

- `StatusReader` serves HTTP unchanged.
- The order authenticate → validate → authorize → read → log holds. A refused request never touches the table, and every request leaves one log record.
- The store works over a client that cannot write.

What is simulated: `SimulatedAuthenticator` believes the `X-Opsapi-Sim-*` headers.

- Every principal it returns is flagged.
- The policy refuses it unless `AllowSimulated` is set.
- `cmd/opsapi-poc` listens only on loopback and is not in the release.

```bash
go run ./cmd/opsapi-poc --stage dev --account 776658659836 --state-table draft_deploy_state --profile <dev profile>
curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
  localhost:8088/v1/stages/dev/services/platform-test/status
```

## 8. Open risks

1. Too few measured prod runs (§2). The sample grows with releases.
2. The latency budget is ESTIMATED until §3 runs.
3. The phase 2 feasibility gate may fail for some action. That action then stays on CI.
4. IAM Identity Center for engineers is not confirmed.
5. The OIDC `sub` customization is not verified.
