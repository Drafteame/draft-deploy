# draft-deploy control plane: design

Status: proposal plus a read-only POC (`internal/recovery/opsapi`, `cmd/opsapi-poc`).

Target: every deploy action goes through one draft-deploy API. The web front, GitHub Actions and the CLI become
clients of that API. It is the only place with authorization, the two-person rule, audit and execution.

## 1. Problem

Today, in Drafteame/api, anyone with write access can dispatch `Recover service` or `Manual deploy (V3)` for prod.

- The `api-prod` GitHub Environment has a branch policy (`main`, `v*`) and nothing else:
  - no required reviewers;
  - `can_admins_bypass: true`.
  
  Source: `GET repos/Drafteame/api/environments/api-prod`, read on 2026-12-16.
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

A read-only dashboard (Datadog or a page generated from the ledger) closes only the first three rows. The last
three need a control plane. That is why the target is an API and not a dashboard. It is also why the first phase
is read-only: it builds the foundation (deployment, identity, instances) at no risk.

## 2. Target architecture

```
                 people (front, CLI)               GitHub Actions
                  WorkOS AuthKit JWT              GitHub OIDC token
                          \                          /
                           v                        v
            +---------------- control plane (one per AWS account) ----------------+
            |  API Gateway HTTP API  ->  API Lambda                               |
            |    authn, authz, two-person rule, idempotency, audit                |
            |    writes the REQUEST, starts the execution                         |
            |                                                                     |
            |  Step Functions (Standard)  ->  ECS Fargate task: draft-deploy      |
            |    one execution per operation; timeout, cancel, retries            |
            |    the task holds the deploy role of the account                    |
            |                                                                     |
            |  DynamoDB draft_deploy_state (ledger)   S3 draft-deploy-packages-*  |
            +---------------------------------------------------------------------+
                                       ^
       break-glass: CLI direct mode, draft-deploy-breakglass role (MFA, 1 h, alerted)
```

- **One control plane per account:** feature `636385746594`, dev `776658659836`, prod `632258128187`.
  - Each instance reads and writes only its own ledger and deploys only into its own account.
  - There is no cross-account trust. A compromised dev instance cannot touch prod.
  - Clients choose the instance by stage (`https://deploy.<stage>.<domain>`). The front shows all three side by side.
- **API Lambda.** Requests are short: validate, decide, record, start. It never deploys in-process.
- **Asynchronous executor: Step Functions Standard plus a Fargate task.**
  - A deploy takes minutes. With gradual rollout and bake times it can pass the 15-minute Lambda limit.
  - Step Functions gives a timeout, `StopExecution` for cancel, retries and a visible history.
  - The Fargate task runs the same draft-deploy engine the CLI runs today, with the same ledger, the same lease and the same conditional writes.
- **Builds stay in CI.** CI runs `draft-deploy prepare`: it builds and uploads a content-addressed package (`packages/<svc>/<stage>/<hash>/manifest.json` with the sha256 of each zip).
  - The executor deploys only from a package ref and never needs source code or toolchains.
  - CI uploads through a presigned URL issued by the API, so CI holds no AWS credentials.
- **Where it lives.**
  - **Code:** this repo. It is draft-deploy's own control plane, and it needs the engine and the ledger code, which are `internal/`.
  - **Images:** the release pipeline (goreleaser) also pushes a container image per version to ECR.
- **How it is deployed, without depending on itself:**
  - Terraform in `infra-draftea`, applied by its CI. Never by draft-deploy.
  - Upgrading is a change of the image tag; going back is reverting that change.
  - A broken draft-deploy release cannot break the deployment of the control plane.

## 3. Identity and authorization

| Client | Authn | What the API checks |
|--------|-------|---------------------|
| Front | WorkOS AuthKit (company SSO), JWT on every call | `permissions` claim (organization-scoped, already supported by `AuthWorkOS`) |
| CLI | WorkOS device authorization flow, then the same JWT | Same as the front |
| GitHub Actions | GitHub OIDC token, audience `draft-deploy` | `repository = Drafteame/api`; `ref` is `refs/heads/main` or `refs/tags/v*` for prod; `job_workflow_ref` pinned to the backend-ci deploy workflow |

| Rejected | Why |
|----------|-----|
| Cognito (platform-idp RFC-002) | Dev-only pool and a second employee IdP |
| GitHub OAuth for people | Ties deploy rights to repo write access; offboarding follows GitHub, not the company SSO |
| SigV4 / IAM for people | AWS credentials on laptops and in browsers are what this removes |
| Static API keys (lambda-rollback) | No actor; one leaked key is full access |

### Permissions

Granted through WorkOS roles, organization-scoped. Decision C8: roles, not FGA.

| Permission | Allows |
|------------|--------|
| `deploys.read` | Every read, every service and stage |
| `deploys.operate.nonprod` | Actions in dev and feature |
| `deploys.operate.prod` | Requesting prod actions |
| `deploys.approve.prod` | Approving another person's prod request |

Ownership (`entity.datadog.yaml` `metadata.owner`) routes approvals and notifications. It does not block anyone:

- Incidents cross teams.
- FGA would need relations kept in sync with 75 entity files for a check whose value is low next to the two-person rule.

### Two-person rule (prod)

1. **A person's prod action.** It creates a request `PENDING_APPROVAL` bound to the sha256 of its exact parameters.
   - A different WorkOS subject with `deploys.approve.prod` approves it within 30 minutes.
   - Only then does the execution start.
2. **CI's prod deploy of a merged commit.** It is already approved by the pull request review that `main`'s branch protection requires.
   - The API accepts it because the OIDC claims prove the run is on `main` or a `v*` tag, from the pinned workflow.
3. **No single-person override in the API.** The emergency path is the break-glass role (§6), outside the API, alerted and audited.

## 4. Endpoints and shared identifiers

Under `/v1` on each instance (an account can hold more than one stage, so the stage stays in the path), JSON, `Cache-Control: no-store`. Account, region, table and bucket come from the
instance configuration, never from the request.

| Endpoint | Phase |
|----------|-------|
| `GET /stages/{stage}/services`, `GET /stages/{stage}/services/{service}/status`, `GET /stages/{stage}/blocked` | 1 (`status` and `blocked` are in the POC) |
| `GET /stages/{stage}/services/{service}/ops`, `.../ops/{operationId}` | 1 |
| `POST /stages/{stage}/services/{service}/actions` with `{action, params, reason}`; action is `deploy`, `rollback`, `revert`, `resume`, `cancel` or `takeover` | 2 |
| `POST /requests/{requestId}/approve`, `GET /requests/{requestId}` | 2 |
| `POST /packages/uploads` (presigned PUT for a content-addressed package) | 3 |

`adopt`, `exit` and `reauthorize` stay CLI-only until there is demand. They need judgement and are rare.

These identifiers are the same in every phase, so phase 1 does not close the door on phase 3:

| Identifier | Shape | Meaning |
|------------|-------|---------|
| `requestId` | `req-<ulid>`; the client's `Idempotency-Key` maps to it | One action request, its approval and its outcome |
| `operationId` | `op-<16 hex>` (ledger, unchanged) | The ledger operation the execution created or continued |
| `runRef` | `gha:<run_id>/<attempt>` (phase 2) or `sfn:<execution name>/<attempt>` (phase 3) | Who executes. Also the prefix of the lease owner |

One engine change keeps the door open. `resume` and `takeover` ask GitHub whether the holder's run ended. That
check moves behind a `RunChecker` interface keyed by the `runRef` prefix: GitHub for `gha:`, Step Functions
`DescribeExecution` for `sfn:`. Ledgers with both kinds of owners then stay valid.

## 5. Phases

| Phase | What ships | Front | GitHub workflows | CLI |
|-------|-----------|-------|------------------|-----|
| **0, now** | GitHub settings: required reviewers on `api-prod`, prevent self-review, admins cannot bypass. This design and the POC | — | Unchanged; prod now needs a second person in GitHub | Unchanged |
| **1, read-only** | Control plane instances with the API Lambda and read routes; WorkOS login | Reads | Unchanged | Unchanged; may read through the API |
| **2, actions by dispatch** (optional transition) | Action requests, approval, audit; the API dispatches the existing workflows with `request_id` | Reads and actions | Gain a first `guard` job: with OIDC it asks the API to confirm `request_id` is approved and matches the parameters. Prod runs without it fail. Static keys still in GitHub | Unchanged |
| **3, the API executes** | Step Functions plus Fargate executor; presigned package upload; deploy from package ref | Same | Become clients: build, `prepare`, upload, then `POST /actions` with OIDC and wait for the result. `Recover service` is retired. Static AWS keys are deleted from GitHub (dev first, prod last) | Actions call the API by default; direct mode only with the break-glass role |
| **4, clean-up** | Remove the GitHub-run lease code path once no `gha:` owner is open | Same | Same | Same |

Phase 2 is optional. It exists only if the front must operate before the executor is ready. Skipping it removes the
GitHub App, the most valuable credential of the transition (C3).

## 6. Emergency path (API down)

- **Before phase 3.** The current path: GitHub Actions UI plus the CLI runbook (`docs/recovery/runbook-emergency.md`). Nothing depends on the control plane.
- **From phase 3 on: break-glass.** The CLI in direct mode, with the `draft-deploy-breakglass` role of the account.
  - The role is assumable only through IAM Identity Center, by a small named group, with MFA, for at most one hour.
  - An EventBridge rule on its `AssumeRole` CloudTrail event posts to Slack and opens an incident record.
  - The CLI refuses direct mode without `--reason`, and writes the actor and the reason in the OP row.
  - It uses the same ledger and the same lease as the executor, so there is no split brain. When the API comes back, it shows what break-glass did.
  - Every use is reviewed after the incident.
- **Admin bypass of `api-prod`.** It is not an emergency path. It is turned off in phase 0, so the only emergency path is the alerted one.

## 7. Security

### Threat model

| Threat | Control |
|--------|---------|
| Stolen employee token | Short WorkOS token TTL; prod needs a second person; audit by WorkOS subject |
| Self-approval | Approver ≠ requester, checked on WorkOS subject |
| Forged CI identity | GitHub OIDC signature, audience, `repository`, `ref` and pinned `job_workflow_ref`; a workflow edited on a branch cannot pass for prod |
| Compromised workflow on `main` | Same exposure as today, through code review only. Phase 3 shrinks it: CI holds no AWS keys, and one deploy needs a package plus an authorized request |
| Malicious package | Content-addressed; the executor checks every zip sha256 against the manifest; only an authorized request deploys it |
| Input injection | Typed parameters and enums only; no free-form flags (`extra_args` is not exposed) |
| Compromised dev instance | No cross-account trust; it cannot reach prod |
| Compromised prod API Lambda | It can start executions, not deploy by itself: the deploy role belongs to the Fargate task. Approval records and audit still apply |
| CSRF | Bearer token in a header; no cookies; CORS allowlist of the front origin |
| Scan cost or denial of service | API Gateway throttling; 30 s cache on Scan-backed reads; per-subject action limit |
| Information disclosure | Typed views only; errors carry a code and a request id (POC: `apiError`) |
| Replayed action | `Idempotency-Key` and a conditional put on `REQUEST#<id>` |

### Least privilege, per account

| Principal | Permissions |
|-----------|-------------|
| API Lambda, phase 1 | `dynamodb:GetItem`, `Query`, `Scan` on `draft_deploy_state` of its own account. In code, the store sits on `ReadOnlyDynamoDB` (in the POC) |
| API Lambda, phase 2+ | Plus its request rows, `states:StartExecution`/`StopExecution` on its own state machine, and an S3 presign for the packages prefix |
| Fargate executor role | Today's CI deploy permissions for the account, nothing more; trusted only by `ecs-tasks.amazonaws.com` with `aws:SourceArn` of its cluster |
| Break-glass role | Same as the executor; Identity Center group with MFA; alerted |

### Credentials

- **No AWS keys in GitHub** after phase 3.
- **GitHub App (phase 2 only).**
  - Installed only on Drafteame/api, with `actions: write` and `metadata: read`.
  - Private key in Secrets Manager of the prod account, encrypted with KMS, rotated every 90 days. GitHub allows two live keys, so rotation has no gap.
  - If it leaks: the attacker can dispatch any workflow in Drafteame/api. Prod runs still stop at the `api-prod` required reviewers (phase 0) and at the `guard` job, which wants an approved request.
  - To revoke it: delete the key in the App settings.
- **WorkOS issuer and client id** come from the existing `workos` secret.

### Audit

The API is the one writer of the audit trail for every client:

1. A durable `REQUEST#<requestId>` row is written before anything starts. It holds the subject, the client kind, the parameters hash, the approver, the `runRef` and the outcome.
2. Then an audit event is emitted:
   - for people: usertracking `admin_service_<action>_requested` / `_approved`, with a new target type `service` and `targetId = <service>/<stage>`;
   - for CI: the same event with the OIDC subject.

Reads are logged as one structured line each (POC: `SlogAudit`).

## 8. Cost and operation

- **AWS, per account:** API Gateway plus Lambda are close to free at internal traffic.
  - Step Functions Standard costs USD 0.025 per 1,000 transitions.
  - Fargate at 1 vCPU and 2 GB costs about USD 0.05 per hour, so a 10-minute deploy costs about USD 0.01.
  - Expected under USD 30 per month per account, plus ECR storage.
- **Network.** A public subnet with a public IP for the task avoids a NAT gateway (about USD 32 per month per AZ).
- **Owner.** The `platform` team.
  - Monitors: 5xx, authorizer denials, executions failed or timed out, break-glass use.
  - Each instance has an `entity.datadog.yaml`.
- **Contract.** Ledger views keep `schemaVersion`. Fields are only added within a version.

## 9. Where it lives: alternatives

| Option | Verdict |
|--------|---------|
| **draft-deploy (code) + infra-draftea (Terraform)** | Chosen. Owns the engine and the ledger; deployed by Terraform, outside draft-deploy's and api's blast radius |
| Drafteame/api | Rejected. Product monorepo; deployed by the pipeline it would control; cannot import the engine |
| platform-idp | Rejected. Its deploys depend on static keys in GitHub; `lambda-rollback` uses one shared API key with no actor; a second IdP; slow cadence. Its useful parts (a future console, Cognito) do not outweigh that |
| One instance for all accounts | Rejected. Cross-account deploy trust from one place; a non-prod compromise reaches prod |

## 10. The POC in this PR (phase 1 seed)

What it proves:

- `StatusReader`, the code behind `draft-deploy status`, serves HTTP unchanged.
- The order authenticate → validate → authorize → read → audit holds. A refused request never touches the table, and every request leaves exactly one audit record.
- The store works over a client that cannot write.

What is simulated: `SimulatedAuthenticator` believes the `X-Opsapi-Sim-*` headers.

- Every principal it returns is flagged.
- The policy refuses it unless `AllowSimulated` is set.
- `cmd/opsapi-poc` listens only on a loopback IP and is not in the release (goreleaser builds `main.go`).

Not included: actions, dispatch, WorkOS, audit events, executor, infrastructure.

```bash
go run ./cmd/opsapi-poc --stage dev --account 776658659836 --state-table draft_deploy_state --profile <dev profile>
curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
  localhost:8088/v1/stages/dev/services/platform-test/status
```

## 11. Open risks

1. **Deploy from a package ref without source.** Unverified for every action.
   - `prepare` uploads packages, but each command still has to prove it runs from the package and the baseline alone, with no checkout.
   - Today `resume` runs "from the op's `releaseSha`". That is phase 3 work.
2. **WorkOS device flow for the CLI.** Not yet confirmed for AuthKit. The fallback is a browser login that hands a short-lived token to the CLI.
3. **Phase 0 depends on GitHub admins.** Required reviewers and "prevent self-review" on `api-prod` are a settings change only an admin can make.
4. **WorkOS outage.** People cannot reach the API; CI can, through OIDC. Break-glass covers people.
