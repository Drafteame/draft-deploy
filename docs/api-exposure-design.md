# Exposing draft-deploy through an API: design

Status: proposal plus a read-only POC (`internal/recovery/opsapi`, `cmd/opsapi-poc`).
Scope: how a future web front reads deploy state and asks for deploy actions without
weakening the guarantees draft-deploy and its CI already give.

## Summary of decisions

| # | Decision | Why, in one line |
|---|----------|------------------|
| D1 | The HTTP service lives in **Drafteame/api** as its own service (`services/deploy-console`). draft-deploy exports the read model as a public, versioned Go package | Identity, permissions, audit, service ownership and the workflows it triggers are already in api |
| D2 | **Reads** go straight to the ledger (`draft_deploy_state`), read-only, through draft-deploy's own reader | The same code as `draft-deploy status`, so the CLI and the front cannot disagree |
| D3 | **Actions are never executed by the API.** It dispatches the existing workflows (`Recover service`, `Manual deploy (V3)`) | CI stays the only holder of deploy credentials, the only lease owner and the GitHub Environment gate |
| D4 | **Authn: WorkOS AuthKit** (the employee IdP of the backoffice). **Authz: WorkOS permissions + service ownership** from `entity.datadog.yaml` | One employee identity, one permission catalog, and audit events keyed by WorkOS ids already exist |
| D5 | **Prod actions need two people**: a requester and a different approver, both holding prod permissions, bound to the exact parameters | A GitHub App dispatch hides the requester from GitHub, so GitHub's "prevent self-review" cannot do it |
| D6 | **Audit**: actions become usertracking audit events (`admin_service_*`, new target type `service`), with a durable request record first; reads only go to logs | Reuses the admin-audit contract; best-effort delivery is backed by our own record |

## 1. Where the API lives

| Option | For | Against |
|--------|-----|---------|
| **draft-deploy** (this repo) | Same module as the ledger code; `internal/` imports work | A CLI repo with no deploy pipeline, no IdP integration, no audit pipeline. Every API change would ship as a CLI release and a backend-ci flake bump |
| **platform-idp** | Platform team home; `lambda-rollback` already moves aliases; RFC-002 names a future web console | `lambda-rollback` authenticates with one shared static API key, records no actor, and writes to AWS directly (`s3:*`, `dynamodb:*`, `lambda:UpdateAlias`), which is the pattern to avoid. The Cognito + Google pool of RFC-002 exists in dev only and would be a second employee IdP next to WorkOS. CI uses static AWS keys. `control-plane/` (Echo server + Next.js console) has no auth and only lives on an unpushed branch |
| **api** | Employee auth (`projects/framev2/engine/http/middlewares/workos.go`), permission catalog (`services/admins/pkg/permissions/permissions.yaml`), audit pipeline (`domains/usertracking/events/domain/README.md`), ownership (`entity.datadog.yaml`, 75 files), and both workflows to dispatch (`.github/workflows/recover_service.yml`, `deploy_manual_v3.yml`) | Product monorepo; cannot import draft-deploy `internal/`; the console is deployed by the pipeline it observes |

**Decision D1: api.** Everything the API must trust (who is asking, what they may do, where it is recorded,
which workflow runs) is already in api. platform-idp would need a second IdP, a new authz model and a new
dispatch path. draft-deploy keeps ownership of the ledger format: it exports the reader as a public package
(for example `pkg/ledger`: `StatusReader`, `ServiceStatus`, `BlockedReport`, a paginated `ListOps`), versioned
like the `status --json` contract (`schemaVersion`, fields only added within a version). The POC lives here
only because that package does not exist yet; its code moves with it.

The circular dependency is accepted on purpose: the console is a convenience, never the only path. When it is
down, the GitHub Actions UI and the CLI runbook (`docs/recovery/runbook-emergency.md`) still work, and nothing
in an incident depends on the console being deployed.

## 2. Endpoints

All under `/v1`, JSON, `Cache-Control: no-store`. The stage selects the account and region from server
configuration; a request can never name an account, a table or a region.

### Reads (D2)

| Endpoint | Source | Cost |
|----------|--------|------|
| `GET /stages/{stage}/services` | Scan, filter `SK = STATE` (new reader) | One Scan; cache 30 s |
| `GET /stages/{stage}/services/{service}/status` | `StatusReader.Service` (**in the POC**) | 2 GetItem + 3 Query |
| `GET /stages/{stage}/blocked` | `StatusReader.Blocked` (**in the POC**) | One Scan; cache 30 s |
| `GET /stages/{stage}/services/{service}/ops?cursor=` | New `ListOps`: Query `begins_with(SK, "OP#")`, sorted by `closedAt` | Grows with the service history (STEP and FUNCTION rows share the prefix) |
| `GET /stages/{stage}/services/{service}/ops/{opId}` | `GetOp` + `ListSteps` + `ListFunctions` | 1 GetItem + 2 Query |
| `GET /requests/{requestId}` | The API's own request table + GitHub run status | 1 GetItem + 1 GitHub call |

No raw-row endpoint. Rows hold baseline refs, lease owners and fencing epochs that a front does not need;
the typed views (`schemaVersion` 1) are the contract. Actors stay hashed as the ledger stores them.

### Actions (D3)

| Endpoint | Dispatches | Typed inputs only |
|----------|-----------|-------------------|
| `POST /stages/{stage}/services/{service}/deploy` | `Manual deploy (V3)` | `version` (main or a `v*` tag in prod), `functions`, `strategy`, `reason` |
| `POST /stages/{stage}/services/{service}/{action}` with action in `rollback`, `revert`, `resume`, `cancel`, `takeover` | `Recover service` | `function`, `reason` |
| `POST /requests/{requestId}/approve` | Nothing; unlocks a prod dispatch | — |

Out of the API on purpose: `adopt`, `exit`, `reauthorize` and `extra_args`. They are rare, need judgement or
take free-form flags; they stay workflow and CLI only.

**Why dispatch rather than execute.** Executing in the API would mean:

- giving a web-facing Lambda deploy credentials for every account, while today they exist only in GitHub Environments (`api-dev`, `api-feature`, `api-prod`);
- re-implementing the GitHub Environment approval and the per-service concurrency groups (`recover-<service>-<stage>`, `manual-deploy-v3-<stage>-<service>`);
- running without a GitHub run. `resume` and `takeover` check that the holder's run has ended, and the runbook trusts the actor only in CI.

Dispatching keeps all of it unchanged. The price:

- minutes of runner start-up;
- a dependency on GitHub during incidents (the CLI runbook is the fallback);
- the workflows need a `requested_by` input and a `request_id` input echoed in `run-name`, so the API can find the run it started and the Slack message names the person, not the app.

Every input is validated twice: by the API against strict types, and again by `scripts/bash/draft_deploy_recover.sh`
in backend-ci, which already refuses reserved flags.

**Idempotency.** Each action takes an `Idempotency-Key` header. The API writes `REQUEST#<key>` to its own table
with a conditional put (TTL 24 h) before dispatching. A retry returns the first result and never dispatches
twice. Workflow concurrency groups queue runs; they do not deduplicate. `deploy` keeps draft-deploy's own
`REQUEST#<hash>` idempotency on top.

## 3. Authentication and authorization (D4, D5)

**Authn: WorkOS AuthKit.** The front signs employees in with AuthKit. The API checks the JWT on every request:
an API Gateway HTTP API JWT authorizer against the WorkOS issuer, then the existing `AuthWorkOS` middleware for
permissions.

| Rejected | Why |
|----------|-----|
| Cognito | In api it holds customers only. The platform-idp pool is dev-only and would be a second employee IdP |
| GitHub OIDC | Issues tokens to workflows, not people |
| GitHub OAuth (users) | Would tie deploy rights to repo write access and has no audit pipeline |
| SigV4 | Puts AWS credentials in a browser |

**Authz.** New permissions in `services/admins/pkg/permissions/permissions.yaml`:

| Permission | Allows |
|------------|--------|
| `deploys.read` | Every read, every service and stage. State holds no secrets, and an incident must not wait on team membership |
| `deploys.operate.nonprod` | Actions in dev and feature on services the caller's team owns |
| `deploys.operate.prod` | Requesting prod actions on services the caller's team owns |
| `deploys.approve.prod` | Approving another person's prod request, any service |

Ownership is `metadata.owner` of the service's `entity.datadog.yaml` (`games`, `account-payments`, `backend`,
`igaming`, `platform`). It is resolved at build time into a service → team map shipped with the API, never read
from the request. Team membership comes from WorkOS FGA, which `AuthWorkOS` already uses by default: a
`deploy_service` resource whose `owner` relation points to the team. `platform` operates any service.

**Two-person rule for prod (D5).** A prod action creates a request `PENDING_APPROVAL` bound to a hash of its exact
parameters. A different person with `deploys.approve.prod` approves it within 30 minutes; only then the API dispatches.
The `api-prod` GitHub Environment approval stays as a second gate. It cannot replace ours: the dispatch comes from
the GitHub App, so GitHub sees the app, not the requester, and its "prevent self-review" cannot stop someone from
approving their own request.

## 4. Security

### Threat model

| Threat | Control |
|--------|---------|
| Stolen employee token | Short WorkOS token TTL; prod needs a second person; every action audited with the WorkOS id |
| Insider approves own prod action | Requester ≠ approver, checked by the API on WorkOS subject |
| CSRF | Bearer token in a header, no cookies; CORS allowlist of the console origin only |
| Input injection into workflows | Enums and regexes in the API (service `^[a-z0-9][a-z0-9-]{0,62}$`, version `main` or `v*`); no `extra_args`; backend-ci validates again |
| Confused deputy: the API dispatches anything | GitHub App installed only on Drafteame/api with `actions: write` + `metadata: read`; the API calls a fixed allowlist of two workflow files |
| API compromised | It holds no AWS write credentials: worst case is dispatching workflows, still behind the `api-prod` approval, or reading the ledger |
| Wrong account read | Account, region and table come from server config per stage, never from the request (POC: `Backend`) |
| Cost or denial of service via Scan | API Gateway throttling; 30 s cache on Scan-backed endpoints; per-user action limit |
| Information disclosure | Typed views only; errors carry a code and a request id, never internals (POC: `apiError`) |
| Replay of an action | `Idempotency-Key` + conditional put |

### Least privilege

- **API role, reads.** `dynamodb:GetItem`, `dynamodb:Query`, `dynamodb:Scan` on the `draft_deploy_state` table of each stage, plus `kms:Decrypt` if the table uses a customer key. The prod table is reached through a cross-account role with that policy and nothing else. No S3, no Lambda, no write action.
- **Defense in depth in code.** The store is built over `ReadOnlyDynamoDB`, which refuses every write before any call (in the POC). A wrong IAM policy alone cannot turn the API into a writer.
- **API role, actions.** `secretsmanager:GetSecretValue` on the GitHub App key and `dynamodb:PutItem`/`GetItem` on its own request table.

### Audit (D6)

Reads are logged as one structured line per request (POC: `SlogAudit`). They are not admin actions, and their
volume would flood the audit table.

Actions go to the usertracking audit contract:

- Event types: `admin_service_deploy_requested`, `admin_service_rollback_requested`, … and `admin_service_action_approved`, registered in `internalEventTypes`.
- Target type: a new `service` type in `audit.go`, with `targetId = <service>/<stage>`.
- Metadata: `permission`, `reason`, `requestId` and the run URL.
- The employee fields are filled by `trackevent` from the WorkOS context.

That delivery is best-effort. So the API first writes the request record to its own table (durable, conditional),
then emits the event. GitHub run logs and the OP row actor fields are the second trail.

### Rate limits and secrets

- **Rate limits.** API Gateway stage throttling (for example 20 rps, burst 40). Actions are also limited per user in the API (for example 10 per minute). draft-deploy's own limiter is an outbound one for the Lambda control plane and does not apply here.
- **Secrets.** The GitHub App private key lives in Secrets Manager and is rotated. The WorkOS issuer and client id come from the existing `workos` secret. No AWS deploy credential ever reaches the API.

## 5. Cost and operation

- **AWS.** A few Lambdas behind an HTTP API, DynamoDB reads on a small table and a request table with TTL. Expected under USD 10 per month at internal traffic. The GitHub App is free.
- **Owner.** The `platform` team, with an `entity.datadog.yaml` and monitors on 5xx rate and authorizer denials.
- **When the console is down.** Use the GitHub Actions UI and the CLI runbook. Nothing else changes.
- **Contract drift.** The API pins a draft-deploy module version. A ledger change that breaks the reader bumps `schemaVersion`, as `status --json` already does.

## 6. The POC in this PR

What it proves:

- `StatusReader` (the code behind `draft-deploy status`) serves HTTP unchanged.
- The order authenticate → validate → authorize → read → audit holds. A refused request never touches the table, and every request leaves exactly one audit record.
- The store works over a client that cannot write.

What is simulated and marked so:

- `SimulatedAuthenticator` believes the `X-Opsapi-Sim-User` and `X-Opsapi-Sim-Permissions` headers. Every principal it returns is flagged `Simulated`, the policy refuses it unless `AllowSimulated` is set, and `cmd/opsapi-poc` refuses any listen address that is not a loopback IP.

What it does not do:

- No actions, no dispatch, no WorkOS, no usertracking events, no deploy.
- `cmd/opsapi-poc` is not in the release (goreleaser builds `main.go` only).

Run it against a stage's table with read-only credentials:

```bash
go run ./cmd/opsapi-poc --stage dev --account <dev account id> --state-table draft_deploy_state --profile <dev profile>
curl -H 'X-Opsapi-Sim-User: me@example.com' -H 'X-Opsapi-Sim-Permissions: deploys.read' \
  localhost:8088/v1/stages/dev/services/platform-test/status
```

## 7. Open questions

1. **Team membership source.** WorkOS FGA (`deploy_service` owner relation) versus WorkOS roles per team. FGA is the default of `AuthWorkOS` but needs the relations kept in sync with `entity.datadog.yaml`.
2. **Break-glass.** Should `platform` get a single-person prod path with a mandatory reason and a Slack alert, for when no second approver is awake?
3. **Run correlation.** Whether the dispatch API returns the run id directly, or the API finds the run by the `request_id` echoed in `run-name`.
4. **Two services without `entity.datadog.yaml`** (`services/users`, `services/private`). They cannot be operated until they have an owner.
