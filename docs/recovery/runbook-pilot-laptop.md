# Runbook: the definitive pilot on a laptop (`platform-test`, dev)

Audience: the operator who runs the pilot (knows AWS, not this project). Every command is typed by a human, in order. Nothing
here is run by an agent or by CI.

What the pilot is: `platform-test` in the DEV account (`us-east-2`) is migrated from Serverless to draft-deploy, and
draft-deploy runs from the branch `rd/integration-pilot` ON A LAPTOP, with the AWS profile `draftea-dev`, without merging the
recoverable-deploys PR (#81). Then every recovery scenario is exercised on the real service.

Legend: **READ** = reads only (safe to repeat). **MUTATES** = changes AWS, DynamoDB, S3 or GitHub. Every step has the command,
the expected result and how to check it.

Related runbooks (reused, not repeated): `runbook-serverless-onboarding.md` (the migration steps in full),
`runbook-emergency.md` (alias by hand, `adopt`, exit codes), `runbook-exit.md` (the three exit levels), `CONTRACTS.md`.

> **WARNING: the CI freeze can be bypassed.** The freeze of `platform-test` in dev (`deploy.skip.dev: true`, merged in its own
> api PR) is bypassed by `force_deploy`. During the pilot do NOT run the manual deploy workflow (`deploy_manual_all.yml`) with
> `force_deploy` for `all` services, for `platform-test`, or for the `otel` group, and do NOT run the health check workflow
> (`healthcheck.yml`) for them: it also uses `force_deploy`. Either one would deploy `platform-test` to dev with Serverless and
> clash with the resources draft-deploy manages (CloudFormation tries to create what already exists, or replaces what draft-deploy
> owns). Tell the team before starting and ask them to avoid those two workflows until section 3 is finished.

> **Merge order (hard).** (1) api PR #12465 merged AND its dev deploy finished green -> (2) the freeze PR merged -> (3) ONLY THEN
> delete the `platform-test-dev` stack. Deleting the stack before the freeze is merged lets any push to `main` that touches the
> service (or the global triggers) redeploy it with Serverless over what draft-deploy is about to take.

## 0. Running the CLI from the branch

### 0.1 What the code requires (read from the repo)

| Need | Why | Source |
|---|---|---|
| A checkout of draft-deploy at `rd/integration-pilot` (never the main checkout) | the CLI | `main.go` |
| A clean checkout of the api repo on the branch that has `services/platform-test/service.pkl` (PILOT-2, not part of this runbook), and the shell started INSIDE it | `deploy --service-name` searches `service.pkl` from the git root of the current directory; `rollback`, `status`, `adopt` and `cancel` do not take `-w` | `internal/actions/deploy/resolve.go`, `cmd/commands/root.go` |
| `go` (1.26), `pkl`, `git`, `aws` v2 on the PATH (the repo's `devenv shell` has them) | `pkl eval`, `go build` of each function (`CGO_ENABLED=0 GOOS=linux`, `-trimpath -buildvcs=false`) | `devenv.nix`, `internal/pkg/build`, `internal/actions/prepare` |
| AWS credentials of `draftea-dev` and region `us-east-2` | the SDK config; no region is an error | `internal/pkg/aws/config.go` |
| `GITHUB_RUN_ID`, `GITHUB_RUN_ATTEMPT` (positive integers) | owner of the lease. `deploy` REFUSES without them: "the recoverable mode runs in CI" | `internal/actions/deploy/recovery.go` `owner()` |
| `GITHUB_SHA`: 40 lowercase hex characters | recorded as `releaseSha` in every operation. `deploy` REFUSES without it, before writing anything | `releaseSHA()`, `store.ValidateReleaseSHA` |
| `GITHUB_ACTOR`: a GitHub login | `adopt`, `deploy --adopt-drift`, `--allow-iam-removal`, `--reauthorize` refuse without it (letters, digits, `-`, `_`) | `cmd/commands/adopt/adopt.go`, `recovery.go` |
| `GITHUB_TOKEN` and `GITHUB_REPOSITORY` | `resume`, `rollback`, `takeover` ALWAYS need them (they ask GitHub whether the previous run ended); `adopt` needs them only for a BLOCKED service | `cmd/commands/resume`, `rollback`, `takeover` |
| `--state-table` and `--package-bucket` (or the two `DRAFT_DEPLOY_*` variables) | the opt-in. Both or none; half is an error | `internal/recovery/config.go` |

**So "laptop mode without any `GITHUB_*` variable" does not work with this code.** What to export on a laptop:

- `GITHUB_SHA`: the SHA of `HEAD` of the api checkout. Do not commit in that checkout during the pilot (`resume` must run from
  the same SHA as the operation; `status` prints it as `Release SHA`).
- `GITHUB_RUN_ID` / `GITHUB_RUN_ATTEMPT`: for the deploys that never need a takeover any positive numbers work. But a service
  left BLOCKED or BUSY by a Ctrl-C needs `resume`/`rollback`/`adopt`, and those ask GitHub (`GET /repos/<repo>/actions/runs/<id>/attempts/<n>`)
  whether the run that held the lease is COMPLETED. An invented id fails with `cannot confirm that the previous run ended`.
  Therefore always use the id of a REAL, COMPLETED run, attempt 1, and a DIFFERENT one for every command that takes the
  lease (a command whose run id equals the lease holder's fails with `the lease belongs to this same run attempt`).
  The helper below hands them out one by one.
- `GITHUB_REPOSITORY`: any repository you can read where you took the run ids from (`Drafteame/draft-deploy` is used here).
- `GITHUB_TOKEN`: `$(gh auth token)`. Only reads are needed here (the token is used to cancel a run only if it is still running,
  which a completed run is not). Never echo it.
- `GITHUB_ACTOR`: your own GitHub login. From a laptop nothing verifies it: say "from laptop" in every `--reason`.
- `cancel` records `role:operator` as actor when neither `GITHUB_TRIGGERING_ACTOR` nor `GITHUB_ACTOR` is set, otherwise a hash of
  the login (`CancelActorFromEnv`): run `env -u GITHUB_ACTOR ...` to get `role:operator`.

Why `go build` and not `go run`: the pilot needs (a) the exit code of the CLI (exit codes are part of the contract, `go run`
always exits 1 and only prints `exit status N`), (b) the current directory to be the api checkout (`rollback` and `status` do not
take `-w`) and (c) a process name to signal. Build once from the branch, into the scratch directory; it is the same code:

```bash
cd "$DD_REPO" && go build -o "$PILOT_DIR/draft-deploy" . && "$PILOT_DIR/draft-deploy" --help | head -20
```

`go run .` from `$DD_REPO` with `-w "$API_REPO"` works for `plan`, `deploy` and `prepare` if you prefer it, but read the
`exit status N` line instead of `$?`.

### 0.2 Variables and helpers (copy, edit the three paths)

```bash
export PILOT_DIR="$HOME/pilot-platform-test"            # evidence and scratch; keep every output here
export DD_REPO="$HOME/go/src/github.com/Drafteame/worktrees/draft-deploy/<your-checkout-of-rd-integration-pilot>"
export API_REPO="$HOME/go/src/github.com/Drafteame/worktrees/api/<your-pilot-2-checkout>"
mkdir -p "$PILOT_DIR"

export AWS_PROFILE=draftea-dev
export AWS_REGION=us-east-2          # draft-deploy takes the region from here or from the profile (no --region on deploy)
export REGION=us-east-2              # for the aws commands below, which all carry --region "$REGION"
export AWS_PAGER=""
export SERVICE=platform-test STAGE=dev
export STACK="$SERVICE-$STAGE"
export DRAFT_DEPLOY_STATE_TABLE=draft_deploy_state
export DRAFT_DEPLOY_PACKAGE_BUCKET=draft-deploy-packages-dev
export DRAFT_DEPLOY_RESULT_FILE="$PILOT_DIR/result.json"   # the CLI writes how the deploy ended here (JSON)
export ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
export PK="SERVICE#$ACCOUNT_ID#$REGION#$SERVICE#$STAGE"      # partition key of the service in the state table

cd "$API_REPO" && export GITHUB_SHA=$(git rev-parse HEAD)   # 40 hex; do not commit in this checkout during the pilot
export GITHUB_REPOSITORY=Drafteame/draft-deploy
export GITHUB_TOKEN=$(gh auth token)
export GITHUB_ACTOR=$(gh api user --jq .login)

# completed runs, one per lease holder (attempt 1 always exists)
gh run list --repo "$GITHUB_REPOSITORY" --status completed --limit 40 --json databaseId --jq '.[].databaseId' > "$PILOT_DIR/run-ids.txt"
wc -l < "$PILOT_DIR/run-ids.txt"       # expected: 20 or more
next_run() {
  export GITHUB_RUN_ID=$(head -n 1 "$PILOT_DIR/run-ids.txt") GITHUB_RUN_ATTEMPT=1
  tail -n +2 "$PILOT_DIR/run-ids.txt" > "$PILOT_DIR/run-ids.tmp" && mv "$PILOT_DIR/run-ids.tmp" "$PILOT_DIR/run-ids.txt"
  echo "run id $GITHUB_RUN_ID attempt $GITHUB_RUN_ATTEMPT"
}
dd() { "$PILOT_DIR/draft-deploy" "$@"; }          # always run from $API_REPO
rid() { echo "pilot-$1-$(date +%Y%m%d%H%M%S)"; }  # request id: unique per deploy, see 0.3
ledger() {  # READ: the steps of an operation: ledger op-1
  aws dynamodb query --region "$REGION" --table-name "$DRAFT_DEPLOY_STATE_TABLE" \
    --key-condition-expression 'PK = :pk AND begins_with(SK, :sk)' \
    --expression-attribute-values "{\":pk\":{\"S\":\"$PK\"},\":sk\":{\"S\":\"OP#$1\"}}" \
    --output json | jq -r '.Items[] | [.SK.S, (.kind.S // ""), (.status.S // ""), (.function.S // "")] | @tsv'
}
st() { dd status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --profile "$AWS_PROFILE"; }
cd "$API_REPO"
```

Every shell you open for the pilot must run the block again (the variables are not persisted). `status` and the other
commands take the settings from `DRAFT_DEPLOY_STATE_TABLE` and `DRAFT_DEPLOY_PACKAGE_BUCKET`.

### 0.3 Request id and run id conventions

- `--request-id` (or `DRAFT_DEPLOY_REQUEST_ID`): ANY string; it is hashed, not validated. The same id on a re-run means "the same
  deploy": it answers with the stored result or resumes it. A NEW deploy always needs a NEW id: use `$(rid <scenario>)`. Write
  the id of every deploy in `$PILOT_DIR/log.md`.
- `GITHUB_RUN_ID`: `next_run` before every command that takes the lease: `deploy`, `resume`, `rollback`, `takeover`, `adopt`
  of a BLOCKED service. `status`, `plan`, `cancel` do not need it (cancel takes its own turn without asking GitHub).
- The lease lasts 5 minutes after the last renewal. After a stopped process `status` shows `Reservation: ... expired at ...`
  once `resume`, `rollback` or `adopt` are allowed to take over.

### 0.4 How a deploy ends (exit codes, from `internal/recovery/run/result.go`)

| Exit | Result | Meaning |
|---|---|---|
| 0 | SUCCEEDED | the package is live |
| 1 | FAILED or invalid input | stopped before changing traffic; the service is free |
| 2 | BLOCKED | `status` says why and what to run |
| 3 | ROLLED_BACK / ADOPTED / CANCELLED | closed, but this package is not live |
| 4 | IN_PROGRESS | an operation is open and nobody runs it: `resume` or `rollback` |
| 5 | BUSY | another run holds the service |
| 6 | (`rollback` only) | rolled back, but a restored function failed its healthcheck |

`$DRAFT_DEPLOY_RESULT_FILE` holds `result`, `reason`, `failReason`, `operationId`, `closedGeneration` and `warnings`.
`cat "$DRAFT_DEPLOY_RESULT_FILE"` after every deploy; save it with the scenario.

### 0.5 Precondition checklist (all READ; every line must be true before section 1)

1. Identity and region: `aws sts get-caller-identity --region "$REGION"` prints the DEV account; `echo "$AWS_PROFILE $AWS_REGION"`
   prints `draftea-dev us-east-2`.
2. The state table exists: `aws dynamodb describe-table --region "$REGION" --table-name "$DRAFT_DEPLOY_STATE_TABLE" --query 'Table.TableStatus' --output text` prints `ACTIVE`.
3. The package bucket exists: `aws s3api head-bucket --region "$REGION" --bucket "$DRAFT_DEPLOY_PACKAGE_BUCKET"` prints nothing, exit 0.
4. The identity can do everything the CLI does. The real check is that `plan` and the scenarios do not end in `AccessDenied`;
   the permissions the code uses are:
   - Lambda: `GetFunction`, `GetFunctionConfiguration`, `UpdateFunctionCode`, `UpdateFunctionConfiguration`, `PublishVersion`,
     `GetAlias`, `CreateAlias`, `UpdateAlias`, `ListVersionsByFunction`, `DeleteFunction` (prune and rollback of created
     functions), `InvokeFunction`, `ListTags`, `TagResource`, `UntagResource`, `PutFunctionConcurrency`,
     `DeleteFunctionConcurrency`, `Get/Put/DeleteProvisionedConcurrencyConfig`, `Get/Put/DeleteFunctionEventInvokeConfig`,
     `List/Create/Update/DeleteEventSourceMapping`, `GetPolicy`, `AddPermission`, `RemovePermission`.
   - IAM: `GetRole`, `PassRole` on the function role (and `CreateRole`, `UpdateAssumeRolePolicy`, `PutRolePolicy`,
     `TagRole` only if the service declares a managed role; `PlatformTestLambdaRole-dev` is referenced, not managed).
   - CloudFormation: `DescribeStacks` (the onboarding refuses without it). Lambda `ListTags` too (the onboarding refuses
     without it).
   - CloudWatch: `GetMetricStatistics`. CloudWatch Logs: `PutRetentionPolicy` on `/aws/lambda/*` and `DescribeLogGroups`
     (`logRetentionDays`; without it only a warning, see `docs/log-retention.md`).
   - SSM: `GetParameter`/`GetParameters` (and KMS `Decrypt` when the value is a SecureString) for the `ssm:` references of the
     environment.
   - API Gateway v2: read and update APIs, stages, routes, integrations, deployments; Lambda `AddPermission` for the API.
   - EventBridge: only if the service declares schedule or event bus triggers (platform-test does not).
   - DynamoDB on the state table: `GetItem`, `Query`, `PutItem`, `UpdateItem`, `TransactWriteItems`. S3 on the bucket:
     `GetObject`, `PutObject`, `ListBucket` (without `ListBucket` a missing object answers `AccessDenied`).
5. Tools: `go version` is 1.26 or newer, `pkl --version`, `aws --version` is 2.x, `gh auth status` is logged in.
6. The api checkout: `git -C "$API_REPO" status --short` is clean, `test -f "$API_REPO/services/platform-test/service.pkl" && echo ok` prints `ok`.
7. The service config agrees with what runs. `plan` is read only (no build, no writes); read its output and accept every
   difference before going on (exit 0 = none, 2 = differences, 1 = error):

   ```bash
   dd plan --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" | tee "$PILOT_DIR/plan-before.txt"
   ```

   Look especially at what the FIRST deploy will impose, because draft-deploy is declarative (`internal/actions/prepare/prepare.go`
   `manifestConfig`): service tags are set exactly (a tag on the function that the PKL does not declare is REMOVED, for example
   those Serverless copied from `stackTags`), reserved concurrency that the PKL does not declare is REMOVED, provisioned
   concurrency likewise. Compare `aws lambda list-tags` and `get-function-concurrency` of each function with the PKL.
8. Healthchecks. `PREFLIGHT` invokes the NEW version that this deploy publishes (`p.Version`, built from the api checkout), with `{}` and
   the client context `{"custom":{"isHealth":"true"}}`, before it gets any traffic; an HTTP function must answer a JSON with
   `statusCode` 2xx or the deploy ends FAILED at `PREFLIGHT` (`internal/recovery/steps/alias/health.go`, `Preflight`). The onboarding
   makes no healthcheck of the current version. So the only requirement is that the code that gets built contains the ClientContext
   health detection (api PR #10714, in `main` since `8106a4ff4b`): check that the api checkout has it, and do NOT test the live alias
   by hand (the versions deployed by Serverless predate #10714 and do not recognise the ping):

   ```bash
   git -C "$API_REPO" merge-base --is-ancestor 8106a4ff4b HEAD && echo "api checkout has #10714"
   ```

   Where the old code does matter: the informative healthcheck at the end of `rollback` (S7) runs against the RESTORED version,
   which for the first rollback is the pre-#10714 Serverless version. For `tracehttp` it can report "unhealthy" (`exit=6`, the
   rollback itself is done and no alias is moved again). Expect it and check `st` and `get-alias`; it does not mean the rollback failed.
9. Merge order done: api #12465 merged and its dev deploy finished green, THEN the freeze PR merged, and only then the stack deletion
   of section 1.4. The CI freeze PR of `platform-test` in dev is merged (see the merge order at the top). Evidence: the `deploy.yml` of the
   service on `main` says `skip: { dev: true }`.
10. Nobody else is deploying: no run of `Deploy Services (V2)` in progress (`gh run list --repo Drafteame/api --workflow "Deploy Services (V2)" --limit 5`).
11. Warning acknowledged: no `force_deploy` workflow for platform-test, `all` or `otel` during the pilot (top of this page).

## 1. M1: the last Serverless deploy with Retain, then the stack deletion

The detailed, guarded commands are in `runbook-serverless-onboarding.md` sections 0.2, 1, 2 and 3. This section says what is
specific to the pilot and gives the exact commands in order.

### Every service needs this step before its first deploy: PKL config and the no-op check

Repeats in every migration. The first draft-deploy deploy of a service must be a configuration **no-op**. "No-op" means: no
difference that changes the behaviour of the functions or the traffic (only code and the differences listed in step 4 may remain).
draft-deploy is declarative, so anything the PKL does not declare (tags, reserved concurrency, env keys) is removed.
All commands are READ; the account must be the DEV one (`aws sts get-caller-identity --profile draftea-dev --region us-east-2`).

1. **Write the PKL from the Serverless config.** Copy `services/<svc>/service.pkl` and one `cmd/**/lambda-config.pkl` per function
   from `platform-test` (it amends `@idptemplates/service.pkl`; functions come from `import* "cmd/**/lambda-config.pkl"`). Source of
   each value: `serverless.yml` (runtime, timeout, layers, role), `config/sls/environment.yml` (env), `config/sls/vpc.yml`,
   `config/sls/stackTags.yml` (tags), each `cmd/**/lambda-config.yml` (reserved concurrency, events, timeout). Then correct it
   against AWS (step 3): the live value wins over the YAML when they differ.
2. **Render.** `STAGE=dev pkl eval -f json --project-dir services/<svc> services/<svc>/service.pkl > "$PILOT_DIR/render.json"`
   (inside `devenv shell` if `pkl` is missing; `draft-deploy` renders the same way).
3. **Compare field by field with what AWS has today**, per function (`$LIVE` is the `live` alias; `$LATEST` must agree with it):

   ```bash
   P="--profile draftea-dev --region us-east-2 --output json"; FN=<svc>-dev-<function>
   aws lambda get-function-configuration $P --function-name $FN --qualifier live     > "$PILOT_DIR/cfg-live.json"
   aws lambda get-function-configuration $P --function-name $FN                      > "$PILOT_DIR/cfg-latest.json"
   aws lambda get-function-concurrency $P --function-name $FN                        # reserved; absent = none
   aws lambda get-provisioned-concurrency-config $P --function-name $FN --qualifier live   # NotFound = none
   aws lambda get-function-event-invoke-config $P --function-name $FN --qualifier live     # NotFound = no destinations
   aws lambda list-tags $P --resource arn:aws:lambda:us-east-2:<account>:function:$FN      # ignore aws:* keys
   aws lambda list-event-source-mappings $P --event-source-arn <queue-arn>           # by QUEUE: a call by function name came back empty
   aws lambda get-policy $P --function-name $FN --qualifier live                     # permissions, only to note
   aws logs describe-log-groups $P --log-group-name-prefix /aws/lambda/$FN           # retentionInDays
   aws apigatewayv2 get-routes $P --api-id <api>; aws apigatewayv2 get-stages $P --api-id <api>
   aws apigatewayv2 get-api-mappings $P --domain-name <domain>                      # paginates: follow --next-token
   ```

   Compare memory, timeout, runtime, architecture, role, layers, VPC, reserved and provisioned concurrency, tags, environment
   KEYS (never print values; compare key sets and equality in a script), SQS batch size / response types, routes, CORS and
   `logRetentionDays`. `handler` is not in the PKL (draft-deploy keeps the existing one). Fix the PKL until the only differences
   left are the ones you can justify (release metadata, see step 4).
4. **`draft-deploy plan`** (READ, no build, no writes; exit 0 = no differences, 2 = differences, 1 = error):

   ```bash
   dd plan --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" | tee "$PILOT_DIR/plan-before.txt"
   ```

   Differences that are expected in EVERY migration and do not stop it:
   1. env `APP_VERSION` / `DD_GIT_COMMIT_SHA` (`<modified>`): release metadata, it changes on every release.
   2. HTTP stage `$default` `autoDeploy: true -> false`: needed for the HTTP API rollback, because changes are published with
      explicit deployments. Consequence: a route change made by hand is not published until the next deploy.
   3. An additive `HTTP permission` (invoke permission of the API on the alias) that lives next to the CloudFormation one
      (the old one is cleaned up later).
   4. Tags that the PKL does not declare are removed (the deploy is declarative, as in the non-recoverable deploy).

   Any other difference STOPS the migration (a changed concurrency, an env key `<added>` or `<removed>`, a layer, a route or
   domain mapping to create or delete, a changed memory or timeout): fix the PKL, or decide with the owner that the change is
   wanted and write it down. Save the plan with the evidence.
5. Look for what `plan` cannot see: a second event source mapping on the same queue (other function), extra routes or domain
   mappings, tags that belong to one function only (the PKL tags are service-wide), and layer versions pinned by hand.

### 1.1 Merge of PILOT-1 (api #12465) and its deploy (MUTATES, done by CI)

What the PR changes (checked on the branch `rd/pilot-1-retain`, diff against `main`): only `services/platform-test/plugins/retain-all-resources.js`
(new) and `services/platform-test/serverless.yml` (the plugin added at the end of `plugins:`). The plugin sets
`DeletionPolicy: Retain` on every resource of the compiled template at `before:aws:package:finalize:saveServiceState`, and
returns immediately unless the stage is `dev` (`RETAIN_STAGE = 'dev'`). It adds a resource attribute, not a property: no
replacement is expected (not verified with a real changeset).

Why the deploy it triggers is dev only:

- `.github/workflows/deploy_services.yml`: a push to `main` deploys to `dev` with the commit SHA; prod needs a `v*` tag.
- Change detection runs `Drafteame/backend-ci` (`setup_deploy.yml@v0`). backend-ci's `deploy/detect.py` treats a change to
  `<service>/serverless.yml` as a trigger (api's own copy of `detect.py` does not list it; it is not the one that runs). The
  PR changes `serverless.yml`, so the service is redeployed without `force_deploy`.
- The plugin is a no-op on `prod` and `feature`.

What to look at in the run (READ):

```bash
gh run list --repo Drafteame/api --workflow "Deploy Services (V2)" --limit 5
gh run view <run-id> --repo Drafteame/api            # job "Deploy platform-test (dev)" must be green; no prod job
```

Expected: one run for the merge commit, `stage` dev, the `platform-test` job succeeded. If there is no `platform-test` job (change
detection did not pick it up), STOP and tell the owner: the fallback is the manual workflow limited to this one service, run BEFORE the freeze PR
is merged (with the freeze merged, `force_deploy` would be the bypass the warning at the top is about):
`gh workflow run deploy_manual_all.yml --repo Drafteame/api -f stage=dev -f version=main -f service=platform-test -f force_deploy=false`.

Verify the stack (READ; the file is also the pre-stack-deletion evidence):

```bash
aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" \
  --query 'Stacks[0].[StackName,StackStatus,EnableTerminationProtection,StackId]' --output text
export STACK_ID=$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" --query 'Stacks[0].StackId' --output text)
aws cloudformation get-template --region "$REGION" --stack-name "$STACK" --template-stage Original --output json \
  --query TemplateBody > "$PILOT_DIR/template-original.json"
jq 'if type=="string" then fromjson else . end' "$PILOT_DIR/template-original.json" \
  | jq -r '.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain") | "\(.key) \(.value.Type)"'
jq 'if type=="string" then fromjson else . end' "$PILOT_DIR/template-original.json" | jq '.Resources | length'
aws cloudformation describe-stack-events --region "$REGION" --stack-name "$STACK" --max-items 40 \
  --query 'StackEvents[?contains(ResourceStatus, `REPLACE`) || contains(ResourceStatus, `DELETE`)].[Timestamp,LogicalResourceId,ResourceStatus]' --output text
aws cloudformation list-stack-resources --region "$REGION" --stack-name "$STACK" --output json > "$PILOT_DIR/inventory-$STACK.json"
jq -r '.StackResourceSummaries[] | [.ResourceType,.LogicalResourceId,.PhysicalResourceId,.ResourceStatus] | @tsv' "$PILOT_DIR/inventory-$STACK.json"
```

Expected: `platform-test-dev  UPDATE_COMPLETE  False  arn:...`; NO line from the first `jq` (no resource without `Retain`); a resource
count that equals the number of lines of the inventory (about 18 per the PR); no `REPLACE`/`DELETE` events from this deploy;
every inventory row `*_COMPLETE`. Also save the live state to compare later:

```bash
for fn in $(jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::Function") | .PhysicalResourceId' "$PILOT_DIR/inventory-$STACK.json"); do
  echo "== $fn"
  aws lambda list-aliases --region "$REGION" --function-name "$fn" --query 'Aliases[].[Name,FunctionVersion]' --output text
  aws lambda get-function-configuration --region "$REGION" --function-name "$fn" --query '[Role,MemorySize,Timeout,Runtime]' --output text
  aws lambda list-tags --region "$REGION" --resource "$(aws lambda get-function --region "$REGION" --function-name "$fn" --query Configuration.FunctionArn --output text)" --output json
done | tee "$PILOT_DIR/pre-delete-state.txt"
```

If the template check prints anything or the stack is not `UPDATE_COMPLETE`: do not go on (failure handling is in
`runbook-serverless-onboarding.md` section 1).

### 1.2 What to do with the retained role, queue, event source mapping and HTTP API (recommendation)

What draft-deploy does with each (code read, `internal/resources/iam.go`, `internal/actions/deploy/deploy.go`,
`internal/config/validate.go`, `internal/httpapi/*`, `internal/recovery/run/onboard.go`):

| Retained resource | What draft-deploy does | Recommendation |
|---|---|---|
| IAM role `PlatformTestLambdaRole-dev` | A managed role is created and found by the derived name `<service>-<stage>-<name>` only; a role with that name but without the tag `managedBy=draft-deploy` is refused. A role declared with `ref` is used as is (never read or written). Before anything is written, `deploy` compares the role of the live version with the desired one and fails with `RoleCompatibilityError` if they differ. | Keep it. Declare it in `service.pkl` as an external role by its ARN (`ref`), EXACTLY the string Lambda reports (`aws lambda get-function --function-name <fn> --query Configuration.Role --output text`; not from IAM). draft-deploy then never changes the role: later edits to its policies stay a manual or infra task. Do NOT switch to a managed role while `live` exists (the compatibility check refuses a role change). A wrong `ref` fails before any state is written (the check runs before the recoverable hook), so it is fixable by editing the PKL. |
| SQS queue `platform-test-trace-consumer-dev` | draft-deploy never creates queues; a queue is only known by an external ARN (`resources.queues.<name>.ref`). | Keep it, reference its ARN (`aws sqs get-queue-attributes --queue-url <url> --attribute-names QueueArn`). Do not delete it: it holds messages. |
| Event source mapping (SQS -> function) | `SYNC_TRIGGERS` lists the mappings of `<function>:live` for the queue ARN and updates the one it finds (or creates one if none); it removes mappings of `<function>:live` whose source is not in the PKL. A mapping on the unqualified function is NOT seen: a second mapping on `live` would be created (double consumption), and a mapping bound to `$LATEST` also blocks the rollback of a failed deploy. | READ first (command below). If its `FunctionArn` ends in `:live`: keep it. If it has no qualifier: delete it ONLY after the stack is gone and right before the first deploy (`runbook-serverless-onboarding.md` step 3.7), so the first deploy creates the one on `live`. |
| HTTP API `dev-platform-test` (+ stage, routes, integrations, Lambda permissions) | Found by id (`httpApi.apiId` / `resources.httpApi.ref`), in which case the ownership check is skipped and the existing API is kept and referenced by id (the route check still runs: see below), or by the name `<stage>-<service>`, which is what Serverless names it. Without an id, `deploy` fails on two matches (ambiguity error) and on a single match that lacks the tag `managedBy=draft-deploy` (`HTTP API "<name>" exists but is not managed by draft-deploy`), so an API created by Serverless is always rejected; with zero matches a managed API is created. `plan` and `deploy` use the same rule (name lookup plus the `managedBy` tag) and return the same errors; setting the id is still what makes an existing API reusable. `RECONCILE_HTTP_API` reimports the OpenAPI definition from the PKL, makes the stage manual (Serverless left it `autoDeploy`), creates a deployment and promotes `$default` after the Lambdas, and adds its alias permissions. | Keep it; reference it by id. Capture the current deployment id first (`aws apigatewayv2 get-stage --api-id <id> --stage-name '$default' --query DeploymentId`) and `curl` its routes before and after. Before anything is written, `plan` and `deploy` refuse to reimport an API that has authorizers, routes with an `authorizationType` other than `NONE`, or live routes the PKL does not declare (all listed at once). `deploy --allow-route-removal --reason "<why>"` is the only way to delete routes, and it does not cover authorizers or routes with authorization. Compare the routes (`aws apigatewayv2 get-routes`) with `plan`. |
| Functions, versions, aliases `live` | See 4.1 "first deploy". | Keep. |
| Layer `...-otel-collector-config`, `ServerlessDeploymentBucket` | Not touched. | Keep; the bucket keeps the Serverless zips (storage only). |

```bash
jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::EventSourceMapping") | .PhysicalResourceId' "$PILOT_DIR/inventory-$STACK.json" \
  | while read -r uuid; do aws lambda get-event-source-mapping --region "$REGION" --uuid "$uuid" --query '[UUID,State,EventSourceArn,FunctionArn]' --output text; done
```

Before the stack is deleted, `plan` (READ) must show ZERO role changes and no CREATE of a function, queue or mapping
that exists in the inventory (run it again with the final `service.pkl`):

```bash
dd plan --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"; echo "exit=$?"
```

### 1.3 What the first deploy does with what already exists (code read, `run/onboard.go`, `run/stackcheck.go`)

- It first REFUSES while the CloudFormation stack exists in any state, or cannot be verified (fail closed), and when a function
  carries the tag `aws:cloudformation:stack-name` of a stack that still exists. A tag of a deleted stack is harmless.
  Nothing is written when it refuses.
- If the service has no `STATE` row it ONBOARDS before anything else: `STATE` is reserved, then for each function that has no
  alias `live` it publishes a version of `$LATEST` and creates the alias (a function that does not exist is skipped); where `live`
  exists (the Serverless plugin created it and it was retained) it is ADOPTED as is. Then it takes the photo of AWS and stores it as
  baseline 1 (`baselines/<service>/<stage>/1-<sha256>.json`; `STATE.baselineRef` names the exact key), and writes `OP#op-0`
  kind `ONBOARD`, status `ADOPTED`, generation 1.
- Then the normal deploy of the package continues over that baseline: every function whose code or published configuration
  differs is updated (`UPDATE_CODE`, `PUBLISH_VERSION`, `PREFLIGHT`, `UPDATE_ALIAS` with the gradual rollout), the HTTP API
  and the triggers are reconciled, and the operation closes `SUCCEEDED` at generation 2.
- Never refuses an existing function or alias: it adopts them. It refuses the role and the stack as described above.

### 1.4 Delete the stack (MUTATES, no way back for the stack)

> **WARNING, before you run anything below.** The freeze PR of `platform-test` in dev MUST be merged already, and nobody may run
> the manual deploy workflow or the health check workflow with `force_deploy` for `all`, `platform-test` or the `otel` group
> from now until section 3 is finished: it would redeploy `platform-test` to dev with Serverless and clash with draft-deploy.
> Order: #12465 merged and deployed -> freeze PR merged -> this step.

Preconditions: the checklist 0.5 is all true, the inventory of 1.1 is saved, the role/queue/mapping decision of 1.2 is written in
`service.pkl`. Turn termination protection off first if it is on (`describe-stacks ... EnableTerminationProtection`;
`aws cloudformation update-termination-protection --region "$REGION" --no-enable-termination-protection --stack-name "$STACK_ID"`).
Then the guarded block (it re-checks status and `Retain` and asks you to type the stack name; copy it with the closing `EOF` at column 0):

```bash
export REGION ACCOUNT_ID STACK STACK_ID
bash -euo pipefail <<'EOF'
: "${REGION:?}" "${STACK_ID:?}" "${ACCOUNT_ID:?}" "${STACK:?}"
[ "$(aws sts get-caller-identity --region "$REGION" --query Account --output text)" = "$ACCOUNT_ID" ] || { echo "ABORT: wrong account"; exit 1; }
case "$STACK_ID" in "arn:aws:cloudformation:$REGION:$ACCOUNT_ID:stack/$STACK/"*) ;; *) echo "ABORT: STACK_ID mismatch"; exit 1;; esac
[ "$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK_ID" --query 'Stacks[0].StackStatus' --output text)" = "UPDATE_COMPLETE" ] || { echo "ABORT: not UPDATE_COMPLETE"; exit 1; }
[ "$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK_ID" --query 'Stacks[0].EnableTerminationProtection' --output text)" = "False" ] || { echo "ABORT: termination protection on"; exit 1; }
tpl=$(aws cloudformation get-template --region "$REGION" --stack-name "$STACK_ID" --template-stage Original --output json --query TemplateBody)
tpl=$(printf '%s' "$tpl" | jq 'if type=="string" then fromjson else . end')
printf '%s' "$tpl" | jq -e '(.Resources | type == "object") and ((.Resources | length) > 0)' >/dev/null || { echo "ABORT: template empty"; exit 1; }
bad=$(printf '%s' "$tpl" | jq -r '.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain") | "\(.key) \(.value.Type)"')
[ -z "$bad" ] || { echo "ABORT, no Retain:"; echo "$bad"; exit 1; }
read -r -p "type $STACK to delete it: " answer </dev/tty
[ "$answer" = "$STACK" ] || { echo "ABORT: not confirmed"; exit 1; }
aws cloudformation delete-stack --region "$REGION" --stack-name "$STACK_ID"
echo "delete-stack requested"
EOF
aws cloudformation wait stack-delete-complete --region "$REGION" --stack-name "$STACK_ID"; echo "wait exit=$?"
aws cloudformation describe-stack-events --region "$REGION" --stack-name "$STACK_ID" \
  --query 'StackEvents[?ResourceStatus==`DELETE_SKIPPED`].[LogicalResourceId,ResourceStatus]' --output text
```

Expected: `delete-stack requested`; `wait exit=0`; one `DELETE_SKIPPED` line per resource (that is what `Retain` does).
`DELETE_FAILED`: see `runbook-serverless-onboarding.md` section 2 failure handling.

### 1.5 Verify nothing was deleted or left orphaned (all READ; compare with the inventory)

```bash
aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" 2>&1 | tail -1     # expected: ValidationError ... does not exist
aws cloudformation list-stacks --region "$REGION" --query "StackSummaries[?StackName=='$STACK' && StackStatus!='DELETE_COMPLETE'].[StackName,StackStatus]" --output text   # expected: no output
INV="$PILOT_DIR/inventory-$STACK.json"
sel() { jq -r ".StackResourceSummaries[] | select(.ResourceType==\"$1\") | .PhysicalResourceId" "$INV"; }
for fn in $(sel AWS::Lambda::Function); do
  echo "== $fn"
  aws lambda get-function --region "$REGION" --function-name "$fn" --query 'Configuration.[FunctionName,State,LastUpdateStatus]' --output text
  aws lambda list-versions-by-function --region "$REGION" --function-name "$fn" --query 'Versions[].Version' --output text
  aws lambda list-aliases --region "$REGION" --function-name "$fn" --query 'Aliases[].[Name,FunctionVersion]' --output text
done
sel AWS::IAM::Role | xargs -I{} aws iam get-role --role-name {} --query 'Role.[RoleName,Arn]' --output text
sel AWS::SQS::Queue | xargs -I{} aws sqs get-queue-attributes --region "$REGION" --queue-url {} --attribute-names QueueArn --query Attributes.QueueArn --output text
sel AWS::ApiGatewayV2::Api | while read -r api; do aws apigatewayv2 get-api --region "$REGION" --api-id "$api" --query '[ApiId,Name]' --output text; aws apigatewayv2 get-stages --region "$REGION" --api-id "$api" --query 'Items[].[StageName,AutoDeploy,DeploymentId]' --output text; done
sel AWS::Lambda::EventSourceMapping | xargs -I{} aws lambda get-event-source-mapping --region "$REGION" --uuid {} --query '[UUID,State,EventSourceArn,FunctionArn]' --output text
sel AWS::Lambda::LayerVersion | xargs -I{} aws lambda get-layer-version-by-arn --region "$REGION" --arn {} --query '[LayerVersionArn,Version]' --output text
sel AWS::S3::Bucket | xargs -I{} aws s3api head-bucket --region "$REGION" --bucket {}
# the inventory has no AWS::Lambda::Permission lookups by id: check the resource policy of one alias instead
aws lambda get-policy --region "$REGION" --function-name "<fn>:live" --query Policy --output text | jq '.Statement[].Sid'
```

Expected: the stack is gone and every other command prints the same identifiers as before the deletion; `live` on the same versions
as `pre-delete-state.txt`. `ResourceNotFoundException` on any of them is an INCIDENT: stop (the Retain did not hold).
The `aws:cloudformation:stack-name` tag stays on the retained functions: normal. The orphans: the retained resources have no
owner now except draft-deploy and you; the deployment bucket and its policy stay with the Serverless zips.

Run `plan` again and `curl` the HTTP routes now (record status codes): this is the "before" of the pilot.

## 2. Scenarios

Run them in order. One service, one operator, never two commands at once. After each scenario: `st`, the `get-alias` of the
function involved, `cat "$DRAFT_DEPLOY_RESULT_FILE"` and write the outcome in `$PILOT_DIR/log.md`. Use `tracehttp` as the function to change
(HTTP, no side effects), so that exactly ONE function has a new package each time (functions deploy one after another; if a
later function fails after an earlier one moved its alias, the result is `ROLLED_BACK` instead of `FAILED`).

Rollout flags for the pilot (the shipped default is steps 10,50,100 with 3 minutes between steps and 3 of bake, about 9
minutes per function): `RO="--rollout gradual --rollout-steps 50 --rollout-step-seconds 30 --rollout-bake-seconds 30"`. Resume
must use the same flags the deploy used.

Make the code change with a local edit in `$API_REPO` that you never commit, for example a counter in the body of the response
of `services/platform-test/cmd/http/tracehttp/handler/bootstrap.go` (`"type": "http"` -> `"type": "http-v2"`).
`git diff --stat` shows the edit; `GITHUB_SHA` stays the SHA of `HEAD`.

### S1. Onboarding (first deploy)

Goal: register the service and deploy the package over what Serverless left.

```bash
next_run
export REQ=$(rid onboard); echo "$REQ" >> "$PILOT_DIR/log.md"
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" $RO 2>&1 | tee "$PILOT_DIR/s1.log"; echo "exit=${PIPESTATUS[0]}"
cat "$DRAFT_DEPLOY_RESULT_FILE"
```

Expected: the log shows the account `us-east-2`, `Service: platform-test (4 functions)`, the build of each function, then
`recoverable deploy: result=SUCCEEDED ...`; `exit=0`; result file `SUCCEEDED`, `closedGeneration` 2. The first run takes
several minutes (compile and upload of four packages, then the rollout of every function that changed).

Verify:

```bash
st            # Availability: AVAILABLE, Generation: 2, Reservation: none, Operation: none
aws dynamodb query --region "$REGION" --table-name "$DRAFT_DEPLOY_STATE_TABLE" --key-condition-expression 'PK = :pk' \
  --expression-attribute-values "{\":pk\":{\"S\":\"$PK\"}}" --output json | jq -r '.Items[] | [.SK.S, (.status.S // .availability.S // ""), (.kind.S // "")] | @tsv'
aws s3 ls "s3://$DRAFT_DEPLOY_PACKAGE_BUCKET/baselines/$SERVICE/$STAGE/" --region "$REGION"
aws s3 ls "s3://$DRAFT_DEPLOY_PACKAGE_BUCKET/packages/$SERVICE/$STAGE/" --region "$REGION"
for fn in $(jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::Function") | .PhysicalResourceId' "$PILOT_DIR/inventory-$STACK.json"); do
  aws lambda get-alias --region "$REGION" --function-name "$fn" --name live --query '[Name,FunctionVersion,RoutingConfig]' --output text
  aws logs describe-log-groups --region "$REGION" --log-group-name-prefix "/aws/lambda/$fn" --query 'logGroups[].[logGroupName,retentionInDays]' --output text
done
```

Expected: rows `STATE`, `OP#op-0` (kind `ONBOARD`, status `ADOPTED`) and `OP#<id>` (kind `DEPLOY`, `SUCCEEDED`); a baseline `1-<sha256>.json` and
`2-<sha256>.json`; one package directory (hash); every alias `live  <version>  None` on a version newer than the one in
`pre-delete-state.txt` (for the functions whose zip changed); log groups with the `logRetentionDays` of the PKL; the HTTP routes
answer as before (`curl`), the SQS mapping still points at `:live`.

If it ends differently: exit 1 with `serverless cloudformation stack still exists` / `cannot verify ... is gone`: go back to
1.4/1.5 (nothing was written). `role ... exists but is not managed`, `RoleCompatibilityError`: fix `service.pkl` (1.2). A FAILED
at `PREFLIGHT` ("HTTP status 404/500"): the health check of 0.5 item 8. Any BLOCKED/exit 2: section 4.

### S2. Deploy with a code change

Goal: a normal deploy of one changed function.

```bash
# edit tracehttp as described above, then
next_run
export REQ=$(rid code); echo "$REQ" >> "$PILOT_DIR/log.md"
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" $RO 2>&1 | tee "$PILOT_DIR/s2.log"; echo "exit=${PIPESTATUS[0]}"
```

Expected: `exit=0`, `SUCCEEDED`, generation 3. Verify: `st` (AVAILABLE, generation 3); `ledger <op-id>` (the id is in the result file) lists
`ENSURE_IAM`, `UPDATE_CODE`, `PUBLISH_VERSION`, `PREFLIGHT`, `UPDATE_ALIAS`, `VALIDATE_STAGE`, `RECONCILE_HTTP_API`, `SYNC_TRIGGERS`,
`VALIDATE_SERVICE`, all `CONFIRMED` for `tracehttp`, and nothing for the three unchanged functions; the alias of `tracehttp`
is on a new version, the others did not move; `curl` shows the new body.

### S3. Re-run of the same request id

Goal: the same id never deploys twice.

```bash
next_run
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" $RO; echo "exit=$?"
```

Expected (the id of S2): exit 0 without any new version or alias move (the stored result is answered; the package is verified in the bucket,
nothing is compiled). Verify: `st` still generation 3; `aws lambda list-versions-by-function` of `tracehttp` has no new version. Repeat
with the id of S4 later: it answers the stored FAILED (exit 1).

### S4. Broken version (FAILED, service free)

Goal: a version whose healthcheck fails never takes traffic.

How to break it safely: make the HTTP handler of `tracehttp` answer 500 to the health ping only. The health check sends `{}` with
the client context `isHealth`; a real request carries a `requestContext`, so the edit below keeps real traffic untouched (the
alias does not move anyway):

```go
// at the top of the func(ctx context.Context, event events.APIGatewayV2HTTPRequest) in tracehttp/handler/bootstrap.go
if event.RequestContext.HTTP.Method == "" {
    return events.APIGatewayV2HTTPResponse{StatusCode: 500}, nil
}
```

```bash
next_run
export REQ=$(rid broken); echo "$REQ" >> "$PILOT_DIR/log.md"
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" $RO 2>&1 | tee "$PILOT_DIR/s4.log"; echo "exit=${PIPESTATUS[0]}"
cat "$DRAFT_DEPLOY_RESULT_FILE"
```

Expected: `exit=1`; result `FAILED`, `failReason` `VERIFIED_NOT_APPLIED`, `failedStep` = the `PREFLIGHT` step, message
`HTTP status 500` (`runbook-emergency.md` section 12.1). Verify: `st` is `AVAILABLE` at the SAME generation as before (3), no
reservation; `ledger <op-id>`: `PUBLISH_VERSION` CONFIRMED, `PREFLIGHT` FAILED, no `UPDATE_ALIAS`; the alias `live` of `tracehttp` is
on the same version as before and `curl` still answers the old body. What is NOT reverted: `$LATEST` and the newly published version hold the broken code (neither gets traffic: the alias did not move). Then remove the edit (`git checkout -- services/platform-test`) and rerun S3's check with this request id: exit 1, nothing new.

If it is ROLLED_BACK (exit 3) instead of FAILED, an earlier function moved its alias before the failure: only one function should
have changed; look at `ledger`.

### S5. Rollback

Important: in this tree `rollback` works only on an OPEN operation (BLOCKED, or a stopped RUNNING one). On a SUCCEEDED deploy it
refuses (`no open operation` / final operation: `internal/recovery/recover/rollback_run.go` `load`). So going back after a
successful deploy is NOT `rollback`: it is a forward deploy of the previous code (S2 again with the edit reverted), or the
emergency path (`runbook-emergency.md`). `runbook-serverless-onboarding.md` section 5 ("deploy, then rollback") does not apply as written: it
would be refused. The rollback is exercised in S7 (after a Ctrl-C in the middle of a rollout).

### S6. Console change, drift, adopt

Goal: a change made outside draft-deploy blocks the next deploy and `adopt` takes it as the new starting point.

What counts as drift (`internal/recovery/planner/drift.go`): the published version the alias points to (code, memory, timeout, role, layers,
env names, VPC), the alias itself, tags and async config. A change to `$LATEST` configuration only is NOT drift (changing memory in the
console edits `$LATEST`: the next deploy overwrites it and warns `the $LATEST configuration of <fn> differs from the manifest`).
So do TWO changes:

a. The harmless non-drift check, in the console: Lambda -> `platform-test-dev-tracehttp` -> Configuration -> General -> memory +64 MB
   (on `$LATEST`). Then run `plan` (READ): it shows a difference. A deploy would overwrite it. Revert it in the console.
b. The real drift: add a tag to the function (a console edit of Tags works too):

   ```bash
   FN_ARN=$(aws lambda get-function --region "$REGION" --function-name platform-test-dev-tracehttp --query Configuration.FunctionArn --output text)
   aws lambda tag-resource --region "$REGION" --resource "$FN_ARN" --tags pilot-drift=1       # MUTATES
   ```

Run a deploy with a harmless code edit (S2 style):

```bash
next_run
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$(rid drift)" $RO; echo "exit=$?"
```

Expected: `exit=2` (BLOCKED, reason `DRIFT`); `st` shows `Availability: BLOCKED` and `Next: draft-deploy adopt ...`; nothing changed in AWS.
A BLOCKED service is taken over only after GitHub confirms its run ended and its reservation expired (up to 5 minutes: `st` says `expired at`).
Then:

```bash
next_run
dd adopt --service-name "$SERVICE" --stage "$STAGE" --alias live --region "$REGION" --reason "pilot S6: tag added by hand, from laptop"; echo "exit=$?"
```

Expected: `exit=0`, `Adopted operation op-<id> ... what AWS holds is now generation 4 (s3://.../baselines/.../4-<sha>.json)`; `st`
`AVAILABLE`, generation 4. (If `adopt` says `lease has not expired yet`, wait and retry with the next run id; each retry needs another run id.)
Then deploy again with a NEW request id and a new package (a new `rid`, same edit): the new baseline includes the tag, the deploy
sets the tags to the PKL and removes `pilot-drift` (declarative tags). Verify: `aws lambda list-tags` no longer has it; `exit=0`.

Alternative in one command (service free, not BLOCKED): `deploy --adopt-drift --reason "pilot S6, from laptop"` (and a NEW
request id) adopts only if drift exists and deploys on top (`runbook-emergency.md` section 8).

### S7. Ctrl-C and resume or rollback

Goal: a process stopped in the middle of a rollout leaves a recoverable service.

How the interruption behaves (`internal/recovery/run/exec.go`): the first Ctrl-C cancels the work context. The deploy writes the
block with its own 30 second context and the service ends BLOCKED (reason `MANUAL_INTERVENTION` when nothing was pending, or
`AWS_RESULT_UNKNOWN` if a call was in flight), exit 2. The reservation is NOT released: it expires after 5 minutes. A second Ctrl-C does
nothing (the signal handler keeps catching it); a hard kill (`kill -9`) leaves the service BUSY with the operation RUNNING until the
lease expires.

Where to interrupt: during the rollout, with the alias split. The deploy logs nothing per step, so watch from a second terminal
(run the block of 0.2 there). Use a slow rollout so the window is wide:

```bash
# terminal 1
next_run; export REQ=$(rid ctrlc); echo "$REQ" >> "$PILOT_DIR/log.md"
dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$REQ" \
  --rollout gradual --rollout-steps 10,50 --rollout-step-seconds 120 --rollout-bake-seconds 30; echo "exit=$?"
# terminal 2: poll until the alias is split, then press Ctrl-C in terminal 1
while true; do aws lambda get-alias --region "$REGION" --function-name platform-test-dev-tracehttp --name live \
  --query '[FunctionVersion,RoutingConfig.AdditionalVersionWeights]' --output text; sleep 5; done
```

The marker is `RoutingConfig.AdditionalVersionWeights` showing `0.1` (step 10%) or `0.5`: that is the step `UPDATE_ALIAS`/`VALIDATE_STAGE` of
`tracehttp`. Another marker: `st` shows `Operation: op-<id> DEPLOY, RUNNING, ... phase ROLLING_OUT`; `ledger <op-id>` shows the last step and its status.
(A harmless edit to `tracehttp` is needed so that there is something to roll out.)

Expected after Ctrl-C: terminal 1 ends `exit=2`, `result=BLOCKED reason=MANUAL_INTERVENTION` (or `AWS_RESULT_UNKNOWN`). `st`: `BLOCKED`,
`Reservation: ... expires at <future>`; the alias is still split (a rollout stage). Do not move the alias by hand.

Wait until `st` says `expired at` (5 minutes), then choose:

- **Rollback** (the alias goes back to the previous version at 100%, `exit=0`; `6` if a restored function fails its informative healthcheck, which is expected here for `tracehttp` while the previous version is the pre-#10714 one):

  ```bash
  next_run
  dd rollback --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --profile "$AWS_PROFILE"; echo "exit=$?"
  ```

  Verify: `st` `AVAILABLE`, generation +1, the last operation `ROLLED_BACK`; `get-alias` has no `RoutingConfig` and the previous version;
  `curl` answers the old body. Rollback runs from any checkout (it does not compare `GITHUB_SHA`) but needs the cwd in the api
  checkout to compute the healthchecks.
- **Resume** (finish the deploy forward; do it in a second round of S7): the shell must have `GITHUB_SHA` equal to the operation's
  `Release SHA` (`st` prints it) and the same rollout flags:

  ```bash
  next_run
  dd resume --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" \
    --rollout gradual --rollout-steps 10,50 --rollout-step-seconds 120 --rollout-bake-seconds 30; echo "exit=$?"
  ```

  Expected: `exit=0`, `resume platform-test/dev: SUCCEEDED (operation op-..., generation N)`, the alias on the new version with no split.
  `resume` refuses without writing if `GITHUB_SHA` differs (message names the right SHA).
- Hard kill variant (optional): `pkill -9 -f '/draft-deploy deploy'`; `st` shows `BUSY` until the lease expires; the same two commands
  take it over.

If `rollback` or `resume` says `cannot confirm that the previous run ended`, the run id of the deploy was not a real completed run (0.1).
`takeover` and `adopt` of a BLOCKED service ask GitHub the same question, so there is no way out from the laptop for that service
except moving the alias by hand (`runbook-emergency.md` section 5) and, once the lease holder can be confirmed, `adopt`. Use real run ids from the start.

### S8. Cancel

`cancel` closes an open operation that touched nothing: it needs an operation whose only step is `PREFLIGHT` (or none), on a BLOCKED
service, a BUSY one with an expired lease, or an AVAILABLE one with an open operation. It refuses any other (use `resume` or `rollback`).

A deploy that fails at preflight (S4) is FINAL (FAILED), so there is nothing to cancel there. To get an open operation with no steps:
interrupt a deploy in the seconds between the reservation and its first step (the deploy observes AWS and plans before the first step). Best effort,
not deterministic on a laptop (the `DRAFT_DEPLOY_FAULT_CUT` cut needs a `faultinject` build tag; it is NOT in this binary):

```bash
# terminal 1: a deploy of a package with a change (S2 style) that is already built in the bucket is not needed; just start it
next_run; dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" --request-id "$(rid cancel)" $RO; echo "exit=$?"
# terminal 2: as soon as status shows an operation, interrupt terminal 1 with Ctrl-C
until st 2>&1 | grep -q 'Operation: .*op-'; do sleep 1; done; echo "now Ctrl-C in terminal 1"
```

Then, after the reservation expired (`st` says `expired`), and only if `ledger <op-id>` shows no step except `PREFLIGHT`:

```bash
env -u GITHUB_ACTOR dd cancel --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --profile "$AWS_PROFILE" --reason "pilot S8 cancel, from laptop"; echo "exit=$?"
```

Expected: exit 0; the operation `CANCELLED` with `cancelActor` `role:operator`; the service AVAILABLE and the generation unchanged. If cancel refuses
(`a step may have touched AWS`), it is correct: close it with `resume` or `rollback` as in S7 and record that S8 could not be exercised
on the laptop.

### S9. Removal of IAM permissions (`--allow-iam-removal`)

Not exercised: `platform-test` references its role by ARN (`ref`) and the flag needs a role managed by draft-deploy
(`--allow-iam-removal needs a service with a managed IAM role`). Not cheap; leave it for a service with a managed role.

## 3. Exit plan

Full procedures, conditions and the production gate are in `runbook-exit.md`. For the pilot:

- **Level 2** (turn the recoverable mode off): run the deploy without `DRAFT_DEPLOY_STATE_TABLE`/`DRAFT_DEPLOY_PACKAGE_BUCKET`/`--state-table`/`--package-bucket`.
  The classic path deploys the same functions, aliases, triggers and API without any DynamoDB or S3 call; the `STATE` row, baselines and
  packages stay untouched and become stale. Re-enabling later blocks with `DRIFT` and is resolved with `adopt`. Rehearse it once
  here: unset the two variables, make a harmless edit, `dd deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"`
  (exit 0), check the alias moved, set the variables again, `st` (still AVAILABLE, old generation), deploy with the flags (exit 2, BLOCKED `DRIFT`),
  `adopt`, deploy again (exit 0).
- **Level 3** (back to Serverless): recommended for this dev service: RECREATE (delete the draft-deploy-owned functions, API and mappings, deploy
  with Serverless; a few minutes of downtime of a test service, new API id; queue and role are kept or recreated by name). Import over the existing resources is
  possible for every type involved (Function, Version, Alias, Permission, EventSourceMapping, Role, Queue, HttpApi) but needs a
  template with the logical IDs and version hashes Serverless will generate and cannot be checked before it is applied; it
  is the option for a prod service and must be rehearsed in dev first. Steps and reasoning: `runbook-exit.md` section 4. Doing level 3 once
  on `platform-test` at the end of the pilot is the production gate.

## 4. If something goes wrong mid-pilot

| Where | What can happen | Way back |
|---|---|---|
| 1.1 (the Serverless deploy) | failed run, `UPDATE_ROLLBACK_*`, no `platform-test` job | nothing was deleted; `runbook-serverless-onboarding.md` section 1 failure handling; do not delete the stack |
| 1.4 (stack deletion) | `DELETE_FAILED` | `delete-stack --retain-resources <ids>` (onboarding runbook section 2); retained resources are safe |
| 1.5 | a resource is missing | incident: stop, nothing else mutates; the function code is in `$PILOT_DIR` evidence and the package bucket of the deployment bucket |
| S1 refused before writing | stack still exists, tag, role, compatibility, `GITHUB_*` missing | fix and rerun; nothing was written |
| S1 or any deploy BLOCKED (exit 2) | `status` gives the reason and `Next:` | `resume` (forward), `rollback` (back), `adopt` (after checking AWS); the order of preference is in `runbook-emergency.md` section 1 |
| the state table or `status` unreachable | cannot read the lease | `runbook-emergency.md` section 3: verify no run is active, move the alias by hand (section 5), `adopt` later |
| last resort for traffic | the service answers wrong and the tool cannot help | `aws lambda update-alias --region "$REGION" --function-name <fn> --name live --function-version <previous version> --routing-config AdditionalVersionWeights={}` (with `--revision-id` as in `runbook-emergency.md` section 5), then `adopt` |
| the retained resources | they are outside the ledger | untouched by any rollback: functions are only updated, never deleted (except those a deploy created, which is not the case here) |
| escalation | the recoverable mode itself misbehaves | level 2, then level 3 (`runbook-exit.md`) |

Always: do not edit the state table by hand, do not move an alias while `status` shows a live reservation, write every command in `$PILOT_DIR/log.md`.

### 4.00 CI lines and the merge checklist

`.github/workflows/pull_request.yml` has one job per test line, so a failing line is visible by name:

| Job | Command | When |
|---|---|---|
| Unit | `go test -timeout 20m -skip TestChaos ./...` | every pull request |
| Chaos | `go test -race -timeout 20m -run TestChaos ./internal/recovery/...` | every pull request |
| Fault injection | `go test -race -tags=faultinject -timeout 40m ./internal/recovery/...` | head branch starting with `mq-bot-`, or `workflow_dispatch` |
| Recoverable parity | `go test -tags=parity ./...` | same as Fault injection |

**Fault injection** cuts every step of a deploy at every point (a lost response, a timeout, a kill) and checks that the deploy ends in one of the allowed outcomes. **Recoverable parity** (`go test -tags=parity`): the recoverable mode covers the capabilities of `main` (the matrix of `PARITY.md`). The two slow lines are meant for the merge queue (Aviator opens `mq-bot-*` draft pull requests); draft-deploy does not use Aviator yet, so they have no automatic trigger today. The comparison against goldens of main ran green on 5ac7bb0 and was retired because nobody uses draft-deploy.

**Model-based test of sequences** (`internal/recovery/run/model_sequence_test.go`): a seeded generator builds sequences of operations (deploy, a failure at a step, a clean and a dirty cancel, resume, rollback, adopt, takeover, revert, an old package, a change by hand) on the fakes, a small reference machine says what each one must do, and after every operation the test checks one owner and a turn that only goes up, a generation that only goes up with one closed operation each, a way out for every open operation (walked for real at the end of each sequence) and an alias that matches the last confirmed move of the ledger (or the baseline). `TestModelSequences` is the short version (40 fixed seeds, at most 12 operations, about a second) and runs in the Unit line; `TestChaosModelSequences` is the long one (300 seeds, at most 20 operations) and runs in the Chaos line because its name starts with `TestChaos`. `DRAFT_DEPLOY_MODEL_SEEDS` and `DRAFT_DEPLOY_MODEL_LEN` make it longer. A violation prints the seed and the sequence; replay it with `go test ./internal/recovery/run -run TestModelSequences -seed N` (or `DRAFT_DEPLOY_MODEL_SEED=N`).

**Merge checklist (until Aviator is enabled):** before merging, dispatch the two slow lines on the branch to merge and wait for Fault injection and Recoverable parity to pass:

```
gh workflow run pull_request.yml --ref <branch>
```

`workflow_dispatch` takes the ref it is dispatched on and has no inputs. The dispatched run does not appear in the checks of the pull request: look for it in the Actions tab (Pull Request workflow) and put the link of the green run in the body of the pull request. The Unit and Chaos lines run on the pull request itself.

### 4.0 Rollout defaults per stage

To roll out a service in prod, pass no rollout flags. The deploy goes through five stages (5, 20, 50, 75 and 100 percent) of about 45 s each, so expect roughly 3 to 4 minutes of exposure. A rollback means the new version had an error before the rate could be judged, or a rate above the threshold (0.75%) and more than double the old version's rate. A function without enough traffic is judged by the healthcheck and any error rolls it back; having no data is never a failure. `--rollout direct` is refused in prod and in every strict stage, whether it comes from the flag or from `rollout.strategy` in `service.pkl`, before anything is deployed. A killed deploy resumes from the stage found in AWS and keeps counting from the first move. In dev and feature, a deploy waits 60 s after 100% while it pings the new version every 20 s; `--rollout-watch-seconds 0` skips the wait; the watch of `direct` accepts any value of 0 or more, within the dev limits (each wait up to 60 s, 240 s of checks in total).

### 4.1 Throttling that stays BLOCKED: three multi-call steps

Most throttling is harmless. A call that AWS keeps refusing with 429 after the retries and the 3 minute waiting cap ran out is treated as a definite rejection: nothing was applied, so the operation closes FAILED when no alias moved, or ROLLED_BACK when some did. Three steps are the exception: ENSURE_IAM (the execution role and its policies), RECONCILE_HTTP_API (the API definition, permissions and the stage promotion) and SYNC_TRIGGERS (event source mappings, EventBridge rules and targets). Each makes several calls in a row, so a throttle that exhausts the retries in the middle can leave part of the step applied (for example the role created with one of its policies, the API definition reimported but the stage not promoted, or the queue mapping created but the schedule target missing). That is a real partial state, not a clean rejection, so the operation ends BLOCKED with reason AWS_ERROR and the service stays reserved. `status` shows the cause: for ENSURE_IAM and RECONCILE_HTTP_API a line "step N failure: throttle: ..." under the failed step, and for SYNC_TRIGGERS a "lane failure <function>: throttle: ..." line (also `failureCause` and `laneFailures` in `status --json`). The way out depends on how far the release got. ENSURE_IAM runs before any function is touched, so `resume` runs it again (every call is idempotent) and finishes the release as SUCCEEDED with the same AWS state as an uninterrupted deploy. RECONCILE_HTTP_API and SYNC_TRIGGERS run after the aliases moved; the run already restored them to the previous version, and `resume` refuses that state on purpose (it would otherwise read the restore as a finished rollout), so run `rollback` (or `adopt` if the current state is the one to keep).

## Leftovers to clean at the end of the pilot (do not touch them before)

Each deletion needs the owner's explicit yes.

- Lambda `platform-test-dev-deploytest` (September test function, shares the role, not part of the service).
- Lambda functions `test-platform-test-dev-tracehttp`, `test-platform-test-dev-traceconsumer`, `test-platform-test-dev-eventtracktest`
  (September leftovers) and the event source mapping `3315cd40-b3ab-4955-a183-ecd290aa8bf5` from the queue to
  `test-platform-test-dev-traceconsumer:live`, already DISABLED (reversible with `--enabled`); it competed with the real consumer.
- CloudWatch log groups `/aws/lambda/platform-test-dev-*` of functions that no longer exist (`otelsmoke`, `rdsproxy*`,
  `readreplicapoc*`, `redisclustertest`, `tracecaller`).
- The Serverless deployment bucket `platform-test-dev-serverlessdeploymentbucket-yroq2cy07uji` (zips of old deploys).
- The invoke permission of `valkeyload` created by CloudFormation (`platform-test-dev-ValkeyloadLambdaPermissionHttpApi-...`)
  once the draft-deploy one (`draft-deploy-httpapi-esjwqzhx47`) exists; same for `tracehttp`.
- The duplicated `tracehttp` integration of the HTTP API (`etprjh0` / `j68sqxb`) if draft-deploy reconciles it.
- Reserved concurrency of `valkeyload`: `serverless.yml` says 10 and AWS has 500 (manual change, kept so the first deploy is a no-op);
  decide the value after the pilot.

## 5. What this pilot does not cover

- Takeover with GitHub down, and `adopt`/`resume`/`rollback` of a BLOCKED service driven by a real CI run: here the lease holder is a completed
  run id that you borrowed, which is not the same as a live CI run (GitHub cancel of a RUNNING run, the `actions: write` scope, `GITHUB_TRIGGERING_ACTOR`).
- The CI deploy path: backend-ci's `draft_deploy.sh`, the `recovery:` switch in `deploy.yml`, the result file consumed by Slack, the freeze `skip` and
  `force_deploy` behaviour, `GITHUB_RUN_ATTEMPT` re-runs ("Re-run failed jobs" and `resume` from the operation's commit).
- GitHub-driven runs (queues of concurrent deploys, `concurrency` groups), prod (approvals, Slack announcement of `--adopt-drift`), and services with a managed role.

After #81 is merged and the CI path is wired, cover them with these follow-up checks (a ticket each): (1) a CI deploy of `platform-test` in dev with
`recovery: { dev: true }` that ends SUCCEEDED and writes the result file; (2) a CI run cancelled mid-rollout, then `Re-run failed jobs` and `resume`; (3) `takeover`
from a second CI run after the first one is cancelled; (4) a CI-driven `adopt` of a BLOCKED service; (5) the freeze and `force_deploy` behaviour with the `draft-deploy` type;
(6) level 3 rehearsed in dev before any prod service (production gate).
