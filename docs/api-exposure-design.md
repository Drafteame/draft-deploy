# draft-deploy control plane: design

Status: plan only, to see how the target would look, plus a read-only POC (`internal/recovery/opsapi`, `cmd/opsapi-poc`). Nothing here is activated or requested: every change, including the `api-prod` settings, is a recommendation for the team to decide.

Target: every deploy action goes through one draft-deploy API. The web front, GitHub Actions and the CLI become
clients of that API. It is the only place with authorization, the two-person rule, audit and execution.

## 1. Problem

Today, in Drafteame/api, anyone with write access can dispatch `Recover service` or `Manual deploy (V3)` for prod.

- The `api-prod` GitHub Environment has a branch policy (`main`, `v*`), no required reviewers, and `can_admins_bypass: true`.
  - Source: `GET repos/Drafteame/api/environments/api-prod`, read on 2026-12-16.
- Deploy credentials are static AWS keys stored in three GitHub Environments: `api-dev`, `api-feature` and `api-prod`.
- Authorization, approval and audit are split across GitHub settings, workflow YAML, Slack messages and ledger rows.
- Each of them can be bypassed by whoever holds the keys or write access.

| Need | Covered today by | Gap |
|------|------------------|-----|
| See the state of a service now | `draft-deploy status` | Needs AWS credentials for the account |
| See every blocked service | Daily reminder (`status --blocked`) | Once a day |
| Who deployed what, history | OP rows in the ledger, GitHub runs | No view; needs AWS credentials |
| Operate with guardrails | `Recover service`, `Manual deploy (V3)`, Slack Recover button | No approval in prod; no single authz |
| Deploy credentials out of reach | — | Static keys in GitHub; any workflow on `main` can use the prod ones |
| One audit trail for CI, CLI and people | — | Three partial trails |

A read-only dashboard (Datadog, or a page generated from the ledger) closes only the first three rows. The last
three need a control plane, which is why the target is an API and not a dashboard. It is also why phase 1 is
read-only: it builds the foundation (deployment, identity, instances) at no risk.

## 2. Target architecture

```
      front (browser)              CLI (laptop)                 GitHub Actions
      WorkOS JWT                   SigV4, Identity Center       SigV4, GitHub OIDC -> IAM role
           |                            |                            |
           v                            v                            v
  +------------- control plane, one per AWS account (feature, dev, prod) --------------+
  |  web API (JWT authorizer)       iam API (AWS_IAM authorizer)                         |
  |              \                    /                                                  |
  |               API Lambda: authn mapping, authz, two-person rule, idempotency         |
  |                 writes ACTION#<requestId> in the ledger, then StartBuild             |
  |                                   |                                                  |
  |               CodeBuild project "draft-deploy-executor"                              |
  |                 container with the draft-deploy CLI of a pinned version              |
  |                 deploy role of the account, logs, timeout, StopBuild                 |
  |                                   |                                                  |
  |   DynamoDB draft_deploy_state (ledger, also the audit)   S3 draft-deploy-packages-*  |
  +--------------------------------------------------------------------------------------+
           break-glass: CLI direct mode with draft-deploy-breakglass (MFA, 1 h, alerted)
```

### One instance per account

- Accounts: feature `636385746594`, dev `776658659836`, prod `632258128187`.
- Each instance reads and writes only its own ledger and deploys only into its own account. There is no cross-account trust.

### The front

- The front has a **stage selector** (feature, dev, prod). Each stage is a different base URL (`https://deploy.<stage>.<domain>`).
- **There is no cross-account aggregator, on purpose.** It would need one principal trusted by every account, and that is exactly the trust the per-account split removes.
- Views that span stages, such as "everything blocked", are built in the browser. It calls `/blocked` on each instance in parallel, with the same WorkOS token.

### API Lambda

Requests are short: map the identity, decide, record, start the executor. It never deploys in-process.

### Executor: CodeBuild, without Step Functions (decision I1)

| | CodeBuild | Step Functions + Fargate |
|---|---|---|
| Pieces to run | One project per account: image, role, timeout | Cluster, task definition, state machine, subnets and public IP or NAT |
| Network | Without VPC config it has internet egress; no NAT | Needs a subnet with a public IP, or NAT (about USD 32 per month per AZ) |
| Start-up | Tens of seconds to provision | Tens of seconds to pull and start the task |
| Maximum duration | 36 h build timeout | No limit (task); 1 year (Standard execution) |
| Cancel | `StopBuild` | `StopExecution` and `StopTask` |
| Logs | Built-in, CloudWatch per build | `awslogs` driver to configure |
| Run id for the lease | Build id (`cb:<build id>`) | Execution name |
| Cost of a 10-minute deploy | Cents (per-minute billing) | About one cent, plus NAT if used |
| Concurrency | Account quota on concurrent builds, adjustable | Fargate task quota |

CodeBuild does the same job with fewer pieces and no network to run. Step Functions would only add orchestration
that the API does not need: the approval wait lives in the API and the ledger, and retries live in the engine.

How it works:

- The API calls `StartBuild` on the `draft-deploy-executor` project.
  - It passes environment overrides: `REQUEST_ID`, the action and its typed parameters.
  - It never passes a buildspec override or free-form flags.
- The project's image holds the draft-deploy CLI of a version pinned in Terraform.
- **Builds stay in CI.** CI runs `draft-deploy prepare`, which builds a content-addressed package (`packages/<svc>/<stage>/<hash>/manifest.json` with the sha256 of each zip). CI uploads it with a presigned URL from the API. The executor deploys only from a package ref and never needs source code or toolchains.

### Where it lives, and how it is deployed without depending on itself

- **Code:** this repo. It needs the engine and the ledger code, which are `internal/`.
- **Images:** the release pipeline (goreleaser) also pushes an executor image per version to ECR.
- **Infrastructure:** Terraform in `infra-draftea`, applied by its CI, never by draft-deploy.
  - Upgrading means changing the image tag; going back means reverting that change.
  - A broken draft-deploy release cannot break the deployment of the control plane.

## 3. Identity and authorization (decision I2)

The API supports **two authentication mechanisms**, and both map to **one permission model**:

| Client | Mechanism | Verified by | Who the API sees |
|--------|-----------|-------------|------------------|
| Front | WorkOS AuthKit JWT (company SSO) | `web` API: API Gateway JWT authorizer (WorkOS issuer) | Person: WorkOS email; WorkOS role permissions |
| CLI | SigV4 with IAM Identity Center credentials (`aws sso login`) | `iam` API: API Gateway `AWS_IAM` authorizer | Person: Identity Center user name (company email) from the session; permission set |
| GitHub Actions | SigV4 with a role assumed through GitHub OIDC (`AssumeRoleWithWebIdentity`) | AWS STS, against the role trust policy, then the `AWS_IAM` authorizer | Machine: the CI role; its trust pins `repo:Drafteame/api:ref:refs/heads/main` and `refs/tags/v*` |

Why two mechanisms and not three:

- The WorkOS device flow for the CLI is not confirmed.
- SigV4 is standard on both laptops and CI.
- Moving GitHub's OIDC check into the IAM trust policy means AWS enforces it, not our code.

The CI role holds only `execute-api:Invoke` on its instance. It has no deploy permission, so there are still no AWS
deploy keys in GitHub. One prerequisite: every engineer who uses the CLI needs IAM Identity Center access to the
account. Engineer use of Identity Center is not confirmed today; if it is missing, adopting it comes before phase 3.

### Mapping to the permission model

The Lambda turns each caller into one `Principal{kind: person|ci, subject, permissions}`:

| Permission | WorkOS role | Identity Center permission set | CI role |
|------------|-------------|-------------------------------|---------|
| `deploys.read` | `deploy-viewer` and above | `DeployViewer` and above | yes |
| `deploys.operate.nonprod` | `deploy-operator` | `DeployOperator` | dev and feature roles: `deploy` only |
| `deploys.operate.prod` | `deploy-operator` | `DeployOperator` | prod role: `deploy` only |
| `deploys.approve.prod` | `deploy-approver` | `DeployApprover` | never |

- The mapping lives in the instance configuration, versioned in Terraform.
- The subject of a person is the **company email, lower-cased**, in both mechanisms. The same person cannot approve their own request by switching from the CLI to the front.
- WorkOS roles, not FGA (decision C8). Ownership (`entity.datadog.yaml` `metadata.owner`) routes approvals and notifications and does not block anyone: incidents cross teams.

### Two-person rule (prod)

- **A person's prod action** needs approval by another person (§5).
- **CI's prod deploy of a merged commit** is accepted without a second approval in the API. The pull request review that `main`'s branch protection requires already approved it, and the role trust proves the call comes from `main` or a `v*` tag of Drafteame/api.
- **No single-person override in the API.** The emergency path is break-glass (§7).

## 4. Endpoints and shared identifiers

Under `/v1` on each instance (an account can hold more than one stage, so the stage stays in the path), JSON,
`Cache-Control: no-store`. Account, region, table and bucket come from the instance configuration, never from the request.

| Endpoint | Phase |
|----------|-------|
| `GET /stages/{stage}/services`, `GET /stages/{stage}/services/{service}/status`, `GET /stages/{stage}/blocked` | 1 (`status` and `blocked` are in the POC) |
| `GET /stages/{stage}/services/{service}/ops`, `.../ops/{operationId}` | 1 |
| `POST /stages/{stage}/services/{service}/actions` with `{action, params, reason}`; action is `deploy`, `rollback`, `revert`, `resume`, `cancel` or `takeover` | 2 |
| `POST /actions/{requestId}/approve`, `POST /actions/{requestId}/reject`, `GET /actions/{requestId}` | 2 |
| `POST /packages/uploads` (presigned PUT for a content-addressed package) | 2 |

`adopt`, `exit` and `reauthorize` stay CLI-only (break-glass) until there is demand. They need judgement and are rare.

These identifiers are the same in every phase:

| Identifier | Shape | Meaning |
|------------|-------|---------|
| `requestId` | `req-<ulid>`; the client's `Idempotency-Key` maps to it | One action request, its approval and its outcome |
| `operationId` | `op-<16 hex>` (ledger, unchanged) | The ledger operation the execution created or continued |
| `runRef` | `gha:<run_id>/<attempt>` (today) or `cb:<build id>` (executor) | Who executes. Also the prefix of the lease owner |

One engine change keeps old and new runs compatible. `resume` and `takeover` ask GitHub whether the holder's run
ended. That check moves behind a `RunChecker` interface keyed by the `runRef` prefix: GitHub for `gha:`,
CodeBuild `BatchGetBuilds` for `cb:`. Ledgers that hold both kinds of owners stay valid during the migration.

## 5. Action requests and approvals (decision I5)

**Where they are stored.** In the ledger of the instance, under the service partition
(`PK = SERVICE#<acct>#<region>#<service>#<stage>`, `SK = ACTION#<requestId>`). They sit next to the operations
they start. Every transition is a conditional write, like the rest of the ledger. This is a contract change to the
key layout (`docs/recovery/CONTRACTS.md`): `ACTION#` is a new SK family that existing readers never match (`OP#`,
`STATE`, `REQUEST#`).

**What a request records:**

- `requestId`;
- the requester's subject and kind;
- the action and its typed parameters;
- `paramsHash`: the sha256 of the canonical JSON of action, service, stage and parameters. Every ref in it is resolved at creation: `version` becomes a commit SHA, and the package ref and `expectedGeneration` are recorded;
- `reason` and `createdAt`;
- then, as it moves on: the approver, `approvedAt`, `runRef`, `operationId`, the outcome and `closedAt`.

**States**, forward only:

```
PENDING_APPROVAL -> APPROVED -> STARTED -> SUCCEEDED | FAILED
       |               |
       +-> REJECTED    +-> EXPIRED
       +-> EXPIRED
```

Non-prod requests and CI deploys are created as `APPROVED`.

**Expiry.**

- A prod request expires **30 minutes** after creation if nobody approves it.
- An approved request must start within **10 minutes** of approval.
- Expiry is checked inside the conditional write that starts it: `expiresAt > :now`.

**Invalidation.**

- Parameters are immutable: there is no edit endpoint, so a change is a new request with a new approval.
- `version` is pinned to a SHA when the request is created, so a branch that moves cannot change what was approved.
- The start write also requires the service's current generation to equal `expectedGeneration`. If anything deployed in between, the approved request cannot start and a new one is needed. The engine's own conditional writes remain the final guard.

**Approval.** A conditional update:

```
status = PENDING_APPROVAL AND requesterSubject <> :approver AND expiresAt > :now
```

It records the approver's subject, kind and `approvedAt`. Rejection works the same way, with a reason.

## 6. Phases

| Phase | What ships | Front | GitHub workflows | CLI |
|-------|-----------|-------|------------------|-----|
| **1, read-only** | Instances with the API Lambda (`web` and `iam` APIs) and read routes | Reads, with the stage selector | Unchanged | Unchanged; may read through the API |
| **2, the API executes** | Action requests, approvals, the CodeBuild executor, presigned package upload, `RunChecker` | Reads and actions | Become clients: build, `prepare`, upload, then `POST /actions` as the OIDC CI role and wait for the result. `Recover service` is retired. Static AWS keys are deleted from GitHub (dev first, prod last) | Actions call the API by default; direct mode only with the break-glass role |
| **3, clean-up** | Remove the GitHub-run lease code path once no `gha:` owner is open | Same | Same | Same |

The transitional phase where the API dispatches workflows was dropped. It added a GitHub App with `actions: write`,
the most valuable credential of that design, for a short period. Until phase 2, the current path is unchanged.

**Recommendation for the team, not part of the plan:** required reviewers and "prevent self-review" on `api-prod`,
with admin bypass off, until phase 2.

- **Impact:** every prod deploy, including the deploy of a `v*` tag, waits for a second person. That changes the release flow of the whole team.
- **Benefit:** closes today's gap (§1), where a single person can dispatch prod.
- **Owner:** the team decides; a GitHub admin applies it.

## 7. Emergency path (API down)

- **Until phase 2.** The current path: GitHub Actions UI plus the CLI runbook (`docs/recovery/runbook-emergency.md`).
- **From phase 2 on: break-glass.** The CLI in direct mode, with the `draft-deploy-breakglass` role of the account.
  - The role is assumable only through IAM Identity Center, by a small named group, with MFA, for at most one hour.
  - An EventBridge rule on its `AssumeRole` CloudTrail event posts to Slack.
  - The CLI refuses direct mode without `--reason`. It writes an `ACTION#<requestId>` row with kind `breakglass`, the actor and the reason before acting, so the audit stays in one place (§9).
  - It uses the same ledger and the same lease as the executor, so there is no split brain. When the API comes back, it shows what break-glass did.
  - Every use is reviewed after the incident.

## 8. Security

### Threat model

| Threat | Control |
|--------|---------|
| Stolen employee token or SSO session | Short WorkOS token TTL and Identity Center session; prod needs a second person; audit by subject |
| Self-approval | Approver ≠ requester, by lower-cased email across both mechanisms, inside the conditional write |
| Forged CI identity | GitHub OIDC trust policy pins repository and ref; a workflow on a branch cannot assume the prod role |
| Compromised workflow on `main` | Same exposure as today, through code review only. CI holds only `execute-api:Invoke`, and a deploy needs a package plus an authorized request |
| Malicious package | Content-addressed; the executor checks every zip sha256 against the manifest; only an authorized request deploys it |
| Input injection | Typed parameters and enums only; no free-form flags; no buildspec override in `StartBuild` |
| Compromised dev instance | No cross-account trust; it cannot reach prod |
| Compromised prod API Lambda | It can start builds of one fixed project, not deploy by itself (the deploy role belongs to the project). Requests, approvals and audit still apply |
| CSRF on the front | Bearer token in a header; no cookies; CORS allowlist of the front origin |
| Scan cost or denial of service | API Gateway throttling; 30 s cache on Scan-backed reads; per-subject action limit |
| Information disclosure | Typed views only; errors carry a code and a request id (POC: `apiError`) |
| Replayed action | `Idempotency-Key` mapped to `requestId`; conditional put of `ACTION#<requestId>` |

### Least privilege, per account

| Principal | Permissions |
|-----------|-------------|
| API Lambda, phase 1 | `dynamodb:GetItem`, `Query` and `Scan` on `draft_deploy_state`. In code, the store sits on `ReadOnlyDynamoDB` (in the POC) |
| API Lambda, phase 2 | Plus `PutItem`/`UpdateItem` limited to `ACTION#` items (`dynamodb:LeadingKeys` cannot match a SK, so this is enforced in code and by tests); `codebuild:StartBuild`, `StopBuild` and `BatchGetBuilds` on the executor project; S3 presign for the packages prefix |
| Executor project role | Today's CI deploy permissions for the account, nothing more; trusted only by `codebuild.amazonaws.com` with `aws:SourceArn` of the project |
| CI role (GitHub OIDC) | `execute-api:Invoke` on its instance only |
| Break-glass role | Same as the executor; Identity Center group with MFA; alerted |

### Credentials

- No AWS keys in GitHub after phase 2.
- No GitHub App.
- The WorkOS issuer comes from the existing `workos` secret.
- Nothing else is long-lived.

## 9. Audit: one source of truth (decision I6)

**The ledger is the source of truth.** Every action request, approval, start and outcome is an `ACTION#<requestId>`
row in `draft_deploy_state` of the account, next to the `OP#` row it produced. That covers:

- people from the front and the CLI;
- CI;
- break-glass.

Rows are never deleted: the ledger contract has no TTL.

Rejected as the source:

- **usertracking events.** Delivery is best-effort. They are keyed by WorkOS employee ids, so they cannot represent the CI role or an Identity Center session. They live in the api product stack.
- **A separate audit table.** A second store that can disagree with the ledger it describes.

Anything else is a copy:

- Slack notifications.
- An optional export to Datadog.
- API access logs: one line per read (POC: `SlogAudit`). Reads change nothing, so they are logs, not audit.

## 10. Cost and operation

- **AWS, per account:**
  - API Gateway plus Lambda are close to free at internal traffic.
  - CodeBuild is billed per build minute: cents per deploy.
  - ECR storage holds the executor images.
  - Expected well under USD 30 per month per account, with no NAT.
- **Owner:** the `platform` team.
  - Monitors: 5xx, authorizer denials, failed or timed-out builds, break-glass use, expired approvals.
  - Each instance has an `entity.datadog.yaml`.
- **Contract:** ledger views keep `schemaVersion`; fields are only added within a version. `ACTION#` is documented in `CONTRACTS.md` before phase 2.

## 11. Where it lives: alternatives

| Option | Verdict |
|--------|---------|
| **draft-deploy (code) + infra-draftea (Terraform)** | Chosen. Owns the engine and the ledger; deployed by Terraform, outside draft-deploy's and api's blast radius |
| Drafteame/api | Rejected. Product monorepo; deployed by the pipeline it would control; cannot import the engine |
| platform-idp | Rejected. Deploys with static keys in GitHub; `lambda-rollback` uses one shared API key with no actor; a second IdP (Cognito, dev-only) |
| One instance for all accounts | Rejected. Cross-account deploy trust from one place; a non-prod compromise reaches prod |
| API dispatching GitHub workflows | Rejected as a phase. It needs a GitHub App with `actions: write` over the repo, and GitHub stays a bypass |

## 12. The POC in this PR (phase 1 seed)

What it proves:

- `StatusReader`, the code behind `draft-deploy status`, serves HTTP unchanged.
- The order authenticate → validate → authorize → read → audit holds. A refused request never touches the table, and every request leaves exactly one log record.
- The store works over a client that cannot write.

What is simulated: `SimulatedAuthenticator` believes the `X-Opsapi-Sim-*` headers.

- Every principal it returns is flagged.
- The policy refuses it unless `AllowSimulated` is set.
- `cmd/opsapi-poc` listens only on a loopback IP and is not in the release (goreleaser builds `main.go`).

Not included: actions, WorkOS, SigV4, the executor and infrastructure.

```bash
go run ./cmd/opsapi-poc --stage dev --account 776658659836 --state-table draft_deploy_state --profile <dev profile>
curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
  localhost:8088/v1/stages/dev/services/platform-test/status
```

## 13. Open risks

1. **Deploy from a package ref without source.** Unverified for every action.
   - `prepare` uploads packages, but each command still has to prove it runs from the package and the baseline alone, with no checkout.
   - Today `resume` runs "from the op's `releaseSha`". That is phase 2 work.
2. **IAM Identity Center for engineers.** Needed for the CLI from phase 2. Use is not confirmed.
3. **CodeBuild concurrency quota.** Must cover a burst of merges deploying many services at once. Size the quota before phase 2.
4. **WorkOS outage.** The front stops; the CLI and CI keep working through SigV4.
