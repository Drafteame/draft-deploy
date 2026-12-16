# draft-deploy control plane: design

Status: **plan only**, to see how the target would look, plus a read-only POC (`internal/recovery/opsapi`,
`cmd/opsapi-poc`). Nothing here is activated or requested. Every change, GitHub settings included, is a recommendation
for the team to decide.

Target: every deploy action goes through one draft-deploy API. The web front, GitHub Actions and the CLI become its
clients. It is the only place with authorization, the two-person rule, audit and execution.

## 0. Design rules, in priority order

1. **The API adds no time to a deploy beyond the HTTP layer.**
   - A deploy through the API lasts what it lasts today through the CLI or CI, plus the request overhead (milliseconds).
   - No queues, no polling, no container start-up and no synchronous step on the critical path that costs seconds.
   - §5 checks every piece against this rule.
2. **Easy to deploy and operate.** Few pieces, no clusters, nothing that deploys itself.
3. **Everything centralized.** One authz, one approval model, one audit, one executor.

## 1. Problem

Facts read from GitHub on 2026-12-16:

**`api-prod` GitHub Environment** of Drafteame/api:

- branch policy `main` and `v*`;
- **no required reviewers**;
- `can_admins_bypass: true`.

**Rulesets** of Drafteame/api:

- `Block main`: pull request with 1 approval, code owners and last-push approval; no bypass actors.
- `Lock release tags`: `v*` tags cannot be updated or deleted.
- `Protect release tags`: creating a `v*` tag is blocked except for one bypass user.

**Prod deploys** start from a `v*` tag push (`Deploy Services (V2)`). Manual and recovery runs come from
`workflow_dispatch` of `Manual deploy (V3)` and `Recover service`.

**Deploy credentials** are static AWS keys in the `api-dev`, `api-feature` and `api-prod` environments.

| Need | Today | Gap |
|------|-------|-----|
| See the state of a service now | `draft-deploy status` | Needs AWS credentials |
| See every blocked service | Daily reminder | Once a day |
| Who deployed what | OP rows, GitHub runs | No view |
| Approval for manual prod actions | — | Anyone with write dispatches prod |
| Deploy credentials out of reach | — | Static keys in GitHub |
| One audit for CI, CLI and people | — | Three partial trails |
| Operate from a front with live state | — | — |

## 2. The cheap alternative first (step 0)

Two changes with no new service close most of the risk. **Recommendation: do them first, whatever happens to the
rest of this plan.**

1. **GitHub OIDC to one IAM role per environment, then delete the static keys.**
   - The role trust pins `sub = repo:Drafteame/api:environment:api-prod` (and the same for dev and feature).
   - Verify whether the OIDC `sub` template can also pin `job_workflow_ref` or `event_name`. If it cannot, `api-prod` must only be referenced by push-triggered workflows; a CI lint checks it.
2. **Split the prod environment.**
   - `api-prod` stays automatic for the `v*` tag push of `Deploy Services (V2)`.
   - `api-prod-manual` gets required reviewers, prevent self-review and no admin bypass. `Manual deploy (V3)` and `Recover service` use it.
   - Prod manual actions then need a second person, and the release flow of the team does not slow down.

| Need | Step 0 | Control plane |
|------|--------|---------------|
| Approval for manual prod actions | Yes (`api-prod-manual`) | Yes |
| Deploy credentials out of reach | Yes (OIDC, short-lived) | Yes |
| Live state for people without AWS credentials | No | Yes (phase 1) |
| One audit for CI, CLI, front and break-glass | No: GitHub runs + CloudTrail + OP rows | Yes |
| Authz independent of GitHub write access | No: GitHub reviewers and environments | Yes |
| Operate from a front | No | Yes |
| Laptop CLI without long-lived prod credentials | No | Yes (phase 2) |

**What is left after step 0** is the front with live state, one audit trail and authz decoupled from GitHub. That
justifies phase 1 (read-only, cheap). It justifies phase 2 (owning the executor, tier 0) only if the team wants to
operate from the front and the gates of §10 pass. **Recommendation:** step 0, then phase 1; decide phase 2 later,
on demand.

## 3. Target architecture

```
   front (browser)           CLI (laptop)                     GitHub Actions
   WorkOS JWT, aud per       SigV4, IAM Identity Center       GitHub OIDC JWT, aud per instance
   instance                  (phase 2)
        \                         |                                 /
         v                        v                                v
   +----------------- control plane, one per AWS account (feature, dev, prod) ------------------+
   |  API Lambda (behind API Gateway)                                                            |
   |    verify identity -> authz -> conditional put in draft_deploy_actions -> async invoke      |
   |    reads the ledger (read-only); writes only draft_deploy_actions                           |
   |                                  |  InvocationType=Event (no queue)                         |
   |                                  v                                                          |
   |  worker Lambda: the draft-deploy engine imported as a Go library, in process                |
   |    deploy role of the account; writes only the ledger                                       |
   |    near its deadline it stops at a safe checkpoint and invokes itself (self-chaining)       |
   |                                  |  async destination (off the critical path)               |
   |                                  v                                                          |
   |  recorder Lambda: outcome into draft_deploy_actions; stream -> S3 Object Lock               |
   |                                                                                             |
   |  DynamoDB draft_deploy_state (ledger)   draft_deploy_actions   S3 draft-deploy-packages-*   |
   +---------------------------------------------------------------------------------------------+
      break-glass: CLI direct mode, draft-deploy-breakglass role (Identity Center, MFA, 1 h, alerted)
```

- **One instance per account:** feature `636385746594`, dev `776658659836`, prod `632258128187`. Each reads and writes only its own ledger and deploys only into its own account. There is no cross-account trust.
- **Front.** A stage selector (feature, dev, prod), one base URL per instance. There is no cross-account aggregator, on purpose: it would need a principal trusted by every account. Cross-stage views (everything blocked) are built in the browser from each instance.
- **Executor: a worker Lambda, no extra service.** It imports the engine (`internal/recovery/...`) and runs the same code the CLI runs, against the same ledger, lease and conditional writes. There is no container, no cluster, no queue and no Step Functions.
- **Builds stay in CI.** CI runs `draft-deploy prepare`, which builds and uploads a content-addressed package with a presigned URL from the API. The worker deploys only from a package ref.
- **Where it lives.**
  - **Code:** this repo. The worker needs `internal/`.
  - **Artifacts:** the release workflow uploads the Lambda zips to S3, through its own GitHub OIDC role (no long-lived key).
  - **Infrastructure:** Terraform in `infra-draftea` pins each zip by sha256. It is applied by `infra-draftea` CI, never by draft-deploy, so the control plane never deploys itself.

### Self-chaining (when a run passes 15 minutes)

Measured on 2026-12-15, `usertracking` prod with `gradual 5/20/50/75` took 4 min 8 s:

| Phase | Time |
|-------|------|
| Build and upload | 3 s |
| Prepare (lease, observe, plan) | 18 s |
| Publish | 11 s |
| Traffic swap | 3 min 5 s |

The default prod plan (`DefaultProdSteps` 5/20/50/75, `DefaultProdStageHold` 45 s, the first stage waiting up to
90 s for data, `StrictDefaultBake` 120 s) holds for about 6 minutes, plus publish time. Most runs fit in 15 minutes.
The long tail (many functions under Lambda API throttling, longer holds set in `service.pkl`) may not.

How self-chaining works:

- The worker runs with a deadline of its remaining time minus 60 s.
- At the next safe checkpoint (between stages, never inside an alias move), it records the position in the ledger. That is the same step record that `resume` already uses.
- It hands the lease to the next hop and invokes itself asynchronously with the same `requestId` and hop + 1. The next hop continues from the ledger.
- Holds are measured from the stage start recorded in the ledger, not from the hop start. A hop during a hold therefore adds no time.

## 4. What cannot run in the worker Lambda

| Piece | Why | Where it goes |
|-------|-----|---------------|
| Building packages (`go build`, toolchains, PKL build) | Toolchains and CPU time | CI, `prepare` (unchanged) |
| PKL evaluation at deploy time (`internal/pkg/pkl` runs the `pkl` binary; deploy logs "Evaluating PKL config") | External binary | Resolved in CI and recorded in the package manifest; the worker reads it from the manifest |
| `git rev-parse` (`internal/actions/deploy/resolve.go`) | No checkout | Not needed with a package ref |
| `resume` from the op's `releaseSha` | Today it re-reads the release checkout | Must run from the package manifest and the baseline |
| EJSON service secrets (synced on deploy) | Needs private keys | Either decryption stays in CI and the worker receives a ref, or the worker reads the keys from Secrets Manager. Decided in the spike |
| Zips on disk | `/tmp` holds up to 10 GB | Fine; better if the engine passes S3 refs to `UpdateFunctionCode` and never downloads |
| Memory | Up to 10 GB | Fine |

These are the feasibility gate of phase 2 (§10). The extra piece is added only if an action cannot be made to
checkpoint or cannot drop one of these dependencies. Even then, the minimum is to keep that one action on today's CI
path, not to add a container service.

## 5. Latency budget (rule 1)

Compared with the same deploy started today by CI or the CLI.

| Step | Path | Added time | Notes |
|------|------|-----------|-------|
| API Gateway | Critical | ~10–30 ms | Estimate |
| Verify JWT (WorkOS or GitHub OIDC) | Critical | <1 ms warm; ~100 ms to fetch the JWKS on a cold container | JWKS cached per container |
| SigV4 verification (CLI) | Critical | Included in API Gateway | Phase 2 |
| Authz | Critical | <1 ms | In memory |
| Idempotency and request record (conditional put, `draft_deploy_actions`) | Critical | ~5–10 ms | Required: it is the control. One write |
| Read STATE for `expectedGeneration` | Critical | ~5 ms | One GetItem |
| Async invoke of the worker | Critical | ~20–50 ms | `InvocationType=Event`, no queue in our code |
| Worker cold start (Go, arm64) | Critical | ~100–300 ms (estimate); 0 when warm | Provisioned concurrency 1 in prod removes it, if measured as needed |
| Engine run | Critical | 0 | Same engine, same AWS calls as today |
| Self-chaining hop | Critical only outside holds | 0 inside a hold; ≤ one cold start otherwise | Hops are placed in holds |
| Outcome record, audit stream, Slack | Off | 0 | Async destination and DynamoDB stream |
| Usertracking or Datadog export | Off | 0 | Async copies |
| CI waiting for the result | Not the deploy | ≤1 s after the end | Long-poll `GET /actions/{id}?wait=25` returns when the state changes; it never adds to the deploy itself |
| Human approval (manual prod actions) | Policy, not HTTP | Human time | Not for CI deploys; rollback to a known generation is one person (§7) |

**Total on the critical path: well under one second.** It must be measured before phase 2 (n = 5 per action, §10).

**Rejected by rule 1:**

| Option | Cost |
|--------|------|
| CodeBuild | Tens of seconds to provision a build |
| Fargate | Tens of seconds to pull and start a task |
| Step Functions as a queue in front of either | Adds start-up time and pieces |
| Dispatching GitHub workflows | Minutes of runner start-up |

## 6. Identity and authorization

| Client | Mechanism | Verified by | Principal |
|--------|-----------|-------------|-----------|
| Front | WorkOS AuthKit JWT; **a WorkOS client (audience) per instance**, at least prod separate | API Lambda, cached JWKS, `aud` of this instance | Person: WorkOS email; WorkOS role |
| GitHub Actions | GitHub OIDC JWT, **audience per instance** | API Lambda: signature, `aud`, then the claims below | CI: repository, ref, sha, workflow, actor, run id |
| CLI (phase 2) | SigV4, IAM Identity Center | API Gateway `AWS_IAM` | Person: Identity Center user; permission set |

**Why the CI token is checked by our code, not by an IAM role.** SigV4 would hide `sha`, `event_name`,
`workflow_ref`, `actor` and `run_id`. The API needs them to bind a deploy to reviewed code and to audit who caused it.
A prod CI deploy is accepted only if all of these hold:

- `repository = Drafteame/api` and `event_name = push`.
- `job_workflow_ref` is the backend-ci deploy workflow at its pinned ref.
- `workflow_ref` is `Deploy Services (V2)` on `refs/heads/main` or a `refs/tags/v*` ref.
- The token's `sha` equals the commit recorded in the package manifest.
- For a tag, that `sha` is a commit of `main`. The API keeps a **main-commit registry**, fed by the push-to-`main` runs, which present their own OIDC token on every merge. Merges are squash-only, so the tag target is that commit. No GitHub credential is needed. A tag on an unreviewed commit is refused even when the tag bypass user creates it.

Any `workflow_dispatch` token is refused for prod actions. A manual action is made by a person through the front or
the CLI, and goes through approval.

**Permissions** (WorkOS roles, no FGA; Identity Center permission sets mirror them; mapping versioned in Terraform):

| Permission | Allows |
|------------|--------|
| `deploys.read` | Every read |
| `deploys.operate.nonprod` | Actions in dev and feature |
| `deploys.operate.prod` | Requesting prod actions; one-person actions of §7 |
| `deploys.approve.prod` | Approving another person's prod request, **only through the front** until both directories are proven to come from the same source (decision M5) |

Ownership (`entity.datadog.yaml`) routes approvals and notifications; it does not block anyone.

## 7. Actions, approvals and the one-person rule

**Product decision, made explicit (M1).** Recommendation:

| Action | People | Why |
|--------|--------|-----|
| `rollback`, `revert` to a generation that was already live | One, with a mandatory reason, an immediate alert and a review afterwards | It restores code that already ran in prod. A 30-minute approval wait in an incident would push people to break-glass |
| `cancel`, `takeover`, `resume` of an approved op | One, with a reason | No new code |
| `deploy` of new code, manual | Two | New code with no pull request gate behind it |
| `deploy` from CI (§6 checks) | Pull request review | Already reviewed by `Block main` |

**Where requests and approvals live.**

- Table: `draft_deploy_actions`, per account. Key: `PK = SERVICE#<acct>#<region>#<service>#<stage>`, `SK = ACTION#<requestId>`.
- A request records:
  - the requester's subject and kind;
  - the action and its typed parameters;
  - `paramsHash`: the sha256 of the canonical JSON, with `version` resolved to a commit SHA;
  - the package ref, `expectedGeneration`, `reason` and `createdAt`;
  - later: the approver, `approvedAt`, `runRef`, `operationId` and the outcome.
- States, forward only: `PENDING_APPROVAL → APPROVED → STARTED → SUCCEEDED | FAILED`, plus `REJECTED` and `EXPIRED`.

**Expiry.**

- A pending prod request expires after 30 minutes.
- An approved one must start within 10 minutes.
- Both are checked inside the conditional write that starts it.

**Invalidation.**

- Parameters are immutable, and `version` is pinned to a SHA.
- The start write requires the current generation to equal `expectedGeneration`.
- Any change means a new request.

**Approval** is one conditional update:

```
status = PENDING_APPROVAL AND requesterSubject <> :approver AND expiresAt > :now
```

It records the approver's subject and `approvedAt`.

**Shared identifiers**, valid in every phase:

| Identifier | Meaning |
|------------|---------|
| `requestId` (`req-<ulid>`) | Mapped from `Idempotency-Key` |
| `operationId` (`op-<hex>`) | The ledger operation |
| `runRef` | Who executes: `gha:<run>/<attempt>` today, `lambda:<requestId>/<hop>` for the worker. Also the lease owner prefix |

`resume` and `takeover` check the previous owner through a `RunChecker` keyed by that prefix: GitHub for `gha:`, the
actions table for `lambda:`.

## 8. Audit

**Source of truth: `draft_deploy_actions`.** It is a separate table, so the audit has its own IAM boundary (B3):

| Writer | Writes to the actions table | Writes to the ledger |
|--------|-----------------------------|----------------------|
| API Lambda | Requests, approvals | No (read-only) |
| recorder Lambda | Outcomes, from the worker's async destination | No |
| worker Lambda | No | Yes |
| break-glass role | No | Yes |

**Tamper evidence.**

- A DynamoDB stream of the table goes to S3 with Object Lock in compliance mode (1 year).
- CloudTrail data events are on for the table.
- A rewrite of a row is visible against the locked copy. Nobody can delete the locked copy, including the account root, until retention ends.

**Off the critical path (rule 1).** Only the request record is synchronous, because it is the control. Outcomes, the
stream, Slack and any usertracking or Datadog copy are asynchronous.

**Break-glass.** It cannot write the actions table. Its audit is CloudTrail (`AssumeRoleWithSAML` for Identity Center
sessions, plus every API call) and the OP rows it writes in the ledger.

Reads are access logs, not audit (POC: `SlogAudit`).

## 9. Roots of trust and other doors (B4)

"Only place with authz" is true only when these are closed or named. Each is a gate before deleting the prod keys (§10):

| Door | Today | Plan |
|------|-------|------|
| People and roles with write on prod Lambda, CloudFormation or `draft_deploy_state` | Not inventoried | Inventory with IAM Access Analyzer by someone with prod read. Keep only the worker, break-glass and the Terraform apply role |
| `infra-draftea` merge rights and its apply credentials | Holds the permission mapping, the roles and the artifact hashes: whoever merges there is effectively an approver | Code owners `platform` plus two approvals on control-plane paths; apply through an OIDC role; credentials inventoried |
| Lambda artifacts | — | Uploaded by the draft-deploy release workflow through a GitHub OIDC role scoped to one S3 prefix; pinned by sha256 in Terraform |
| WorkOS admins | Not inventoried | Named list; role changes alerted |
| GitHub org admins | Can change rulesets (`Block main`, tag rules) | Named list; ruleset changes alerted |
| `Protect release tags` bypass user | One user can create `v*` tags | Covered by the main-commit registry (§6); review whether one user is enough |

**The real root of trust** is the people who can merge to `infra-draftea`, administer the AWS accounts, administer
WorkOS roles and administer the GitHub org. The control plane enforces on top of them; it cannot protect against them.

## 10. Phases and gates

| Phase | What ships | Front | GitHub workflows | CLI |
|-------|-----------|-------|------------------|-----|
| **Step 0** (recommended, §2) | OIDC roles per environment; `api-prod-manual` | — | Short-lived credentials; manual prod needs a second person | Unchanged |
| **1, read-only** | Instances with the API Lambda and read routes, **web only** (WorkOS); no `iam` API (M6) | Reads, stage selector | Unchanged | Unchanged (reads the ledger directly) |
| **2, the API executes** (decided later, behind gates) | Actions table, approvals, worker and recorder Lambdas, main-commit registry, CI OIDC, `iam` API for the CLI | Reads and actions | Build, `prepare`, upload, then `POST /actions` with the OIDC token and long-poll the result. `Recover service` and `Manual deploy (V3)` are retired. Static keys are gone after step 0 | Actions through the API; direct mode only with break-glass |
| **3, clean-up** | `gha:` path of `RunChecker` and its GitHub credential removed | Same | Same | Same |

**Gates before any phase 2 infrastructure (M2):**

1. A spike proves the six actions run in the worker from a package ref. That covers: no checkout; PKL resolved in the manifest; the EJSON decision; `resume` without `releaseSha`; self-chaining at checkpoints.
2. An n = 5 measurement per action of end-to-end time, today versus through the API. It must meet rule 1.
3. The migration of the 74 services to recoverable deploys has finished. Two migrations do not overlap.

**Gate before deleting the prod path through GitHub (M3).** A break-glass drill with the API turned off, done by a
member of the real group, with the time measured and the alert checked. The alert fires on `AssumeRoleWithSAML`,
which is what Identity Center sessions log; the drill confirms it. `--reason` is client-side and is not the control;
the alert is.

**Credential during migration (M4).** While any `gha:` lease owner can still be open, `RunChecker` needs to read
GitHub run status. That credential is a GitHub App installed only on Drafteame/api, with `actions: read`.

- Its key lives in Secrets Manager.
- It cannot cancel runs: a takeover of a live `gha:` run is refused, and a person cancels the run in GitHub.
- It is deleted in phase 3.
- It is the only long-lived credential of the design.

## 11. Emergency path (API down)

- **Before phase 2:** today's path, the GitHub Actions UI plus the CLI runbook (`docs/recovery/runbook-emergency.md`).
- **From phase 2:** break-glass. The CLI in direct mode with `draft-deploy-breakglass`.
  - The role is assumed only through Identity Center, by a small named group, with MFA, for at most one hour.
  - `AssumeRoleWithSAML` triggers a Slack alert.
  - It uses the same ledger and lease as the worker, so there is no split brain.
  - Every use is reviewed after the incident.

## 12. Security

| Threat | Control |
|--------|---------|
| Stolen employee token | Audience per instance (a dev token is useless in prod); short TTL; two people for new code |
| Self-approval | Approvals only through the front; approver ≠ requester inside the conditional write |
| `workflow_dispatch` posing as CI | `event_name = push` required; dispatch is a person and goes through approval |
| Tag on unreviewed code | Main-commit registry; tag creation ruleset |
| Compromised workflow on `main` | Code review (`Block main`); the token only lets it deploy the reviewed sha |
| Malicious package | Content-addressed; the worker checks every zip sha256; the manifest sha must equal the token sha |
| Input injection | Typed parameters and enums only; no free-form flags |
| Compromised dev instance | No cross-account trust; prod audience differs |
| Compromised API Lambda | It can invoke the worker with a request, not deploy; it cannot touch the ledger; requests are audited and locked |
| Audit tampering | Separate table; no write for the worker or break-glass; Object Lock copy; CloudTrail data events |
| Scan cost or denial of service | API Gateway throttling; 30 s cache on Scan reads; per-subject action limit |
| Information disclosure | Typed views; errors with a code and a request id (POC: `apiError`) |

**Least privilege, per account:**

| Principal | Permissions |
|-----------|-------------|
| API Lambda | Read on `draft_deploy_state` (the store also sits on `ReadOnlyDynamoDB`, in the POC); write on `draft_deploy_actions`; `lambda:InvokeFunction` on the worker; S3 presign for packages |
| worker Lambda | Today's CI deploy permissions for the account; read/write on `draft_deploy_state`; `lambda:InvokeFunction` on itself |
| recorder Lambda | Write on `draft_deploy_actions` only |
| break-glass role | Same as the worker; Identity Center with MFA; alerted |

## 13. Cost and operation

- **AWS, per account:**
  - API Gateway and Lambda are close to free at internal traffic.
  - Worker time is billed per millisecond (a 6-minute deploy at 1 GB costs about half a cent).
  - Two DynamoDB tables on demand, and an S3 Object Lock bucket.
  - Expected under USD 10 per month per account. There is no NAT, no cluster and no build service.
- **Owner:** `platform`.
  - Monitors: 5xx, authorizer denials, worker errors and timeouts, chained hops, break-glass use, expired approvals.
  - Each instance has an `entity.datadog.yaml`.

## 14. Alternatives

| Option | Verdict |
|--------|---------|
| **Worker Lambda with the engine in process** | Chosen: meets rule 1, fewest pieces |
| CodeBuild, Fargate, Step Functions | Rejected by rule 1 (start-up time) and rule 2 (more pieces) |
| API dispatching GitHub workflows | Rejected: runner start-up time, a GitHub App with `actions: write`, and GitHub stays a bypass |
| Drafteame/api as home | Rejected: deployed by the pipeline it controls; cannot import the engine |
| platform-idp as home | Rejected: static keys, API key with no actor, a second IdP |
| One instance for all accounts | Rejected: cross-account deploy trust |
| Step 0 only, no control plane | Valid if the team does not want a front or one audit trail (§2) |

## 15. The POC in this PR (phase 1 seed)

What it proves:

- `StatusReader`, the code behind `draft-deploy status`, serves HTTP unchanged.
- The order authenticate → validate → authorize → read → log holds. A refused request never touches the table, and every request leaves exactly one log record.
- The store works over a client that cannot write.

What is simulated: `SimulatedAuthenticator` believes the `X-Opsapi-Sim-*` headers.

- Every principal it returns is flagged.
- The policy refuses it unless `AllowSimulated` is set.
- `cmd/opsapi-poc` listens only on a loopback IP and is not in the release.

Not included: actions, WorkOS, OIDC, SigV4, the worker and infrastructure.

```bash
go run ./cmd/opsapi-poc --stage dev --account 776658659836 --state-table draft_deploy_state --profile <dev profile>
curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
  localhost:8088/v1/stages/dev/services/platform-test/status
```

## 16. Open risks

1. **The phase 2 feasibility gate (§4, §10) may fail for some action.** That action then stays on the CI path.
2. **The latency numbers in §5 are estimates.** They must be measured.
3. **IAM Identity Center for engineers is not confirmed.** It is needed for the CLI from phase 2.
4. **The OIDC `sub` customization for step 0 is not verified.** Does it support `job_workflow_ref` or `event_name`?
5. **WorkOS outage.** The front stops; CI and the CLI keep working.
