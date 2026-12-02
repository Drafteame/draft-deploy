# Runbook: exit plan for recoverable deploys (three levels)

Audience: the person who has to back out of draft-deploy, or out of its recoverable mode, for ANY service. Every command is
typed by a human. Nothing here is run by an agent or by CI on its own.

Legend: **READ** = reads only. **MUTATES** = changes AWS, DynamoDB or the service.

Sources: `internal/actions/deploy/deploy.go` (the opt-in), `internal/recovery/regression/doc.go`,
`internal/recovery/planner/drift.go` (what drift is), `docs/recovery/runbook-serverless-onboarding.md` (the migration this
undoes), and the AWS CloudFormation import documentation (links in level 3). Level 3 was investigated from the code and the
AWS documentation only; **it has not been run against AWS**. That is why it must be rehearsed (see "Production gate").

## 1. Which level to use

| Symptom | Level | Cost | Reversible |
|---|---|---|---|
| A bug in the draft-deploy CLI itself (a release regressed something) | 1: pin the previous CLI version | none for the service | yes, bump the pin back |
| The recoverable mode misbehaves for one service (ledger stuck, baseline unreadable, DynamoDB or S3 problems, a lease nobody can take), but the plain deploy works | 2: turn the opt-in off for that service | the service loses resume, rollback, adopt and the ledger until it is turned on again | yes (re-enable, then `adopt` the drift, see 3.2) |
| draft-deploy as a whole is not acceptable for the service (decision to go back to Serverless) | 3: move the service back to Serverless | a CloudFormation import (or a recreate with downtime), by hand | no, it is a new migration |

Rule of thumb: always try the cheapest level that removes the problem. A BLOCKED service is NOT a reason for level 2 or 3:
use `status`, then `resume`, `rollback` or `adopt` (`runbook-emergency.md`). Levels 2 and 3 are for when those do not work.

**Production gate.** Level 3 must be rehearsed end to end in dev (on `platform-test`, using the pilot, see
`runbook-pilot-laptop.md` section 3) BEFORE any prod service is migrated to draft-deploy. A migration that has no rehearsed
way back is not allowed in prod. This is tracked as a production gate of the recoverable-deploys rollout. Level 2 must also have
been exercised once in dev.

## 2. Level 1: pin or revert the CLI version

What it is: the CLI is a normal versioned binary. A bad release is undone by running the previous release. It does not touch
AWS, DynamoDB or the ledger format by itself.

- Releases are git tags of `Drafteame/draft-deploy` (`git tag`, `CHANGELOG.md`). Today: v0.2.1 ... v0.4.0.
- CI: backend-ci builds the CLI from a private flake input (`nix/shells/ci-draft-deploy-shell.nix`, package
  `draft-deploy`). Pinning means pointing that flake input (its `flake.lock`) at the previous tag, in a backend-ci PR. I did
  not verify how the input is expressed; read `flake.nix` and `flake.lock` of backend-ci first.
- Laptop: check out the previous tag in a worktree and run it from there (never in the main checkout):

  ```bash
  git -C ~/go/src/github.com/Drafteame/draft-deploy worktree add \
    ~/go/src/github.com/Drafteame/worktrees/draft-deploy/pin-v0.4.0 v0.4.0
  cd ~/go/src/github.com/Drafteame/worktrees/draft-deploy/pin-v0.4.0 && go run . --help
  ```

Preconditions and traps:

- Releases before the recoverable mode (v0.4.0 and older) have NO `--state-table`, `status`, `resume` and so on. Pinning an old
  release on a service that is already migrated in recoverable mode is therefore the same as level 2 (flags-less deploy):
  read section 3 before doing it.
- A newer release may write ledger rows an older recoverable release cannot read. Pin only to a release that has the
  recoverable mode, unless you are also going to level 2.

Verify: `go run . --version` prints the pinned release, then `plan` (READ) on the service shows no unexpected differences.

Lost: nothing.

Not to be confused with `draft-deploy revert`: that command goes back to an earlier version **of a service** (its Lambda aliases), not of the CLI. Pinning the
CLI does not move any alias, and `revert` does not change the CLI. Use level 1 when the CLI is the problem and `revert` (`runbook-emergency.md`, section 16) when
the released code is the problem. `revert` does NOT revert: the IAM permissions of the broken release, its triggers (event source mappings, filters, batch
sizes), its HTTP API (routes, integrations, stage), configuration outside the version (reserved and provisioned concurrency, asynchronous invocation, tags),
data or schema changes, or functions created after the target generation. It prints warnings with the concrete differences it can find and says what it could
not compare.

## 3. Level 2: turn the recoverable mode off for a service

### 3.1 What it is and what the code does

The recoverable mode is an opt-in made of two settings, `--state-table` and `--package-bucket` (or `DRAFT_DEPLOY_STATE_TABLE`
and `DRAFT_DEPLOY_PACKAGE_BUCKET`). Both or none: only one of them fails hard
(`recovery.ErrIncompleteConfig`). With neither, `deploy` runs the classic path: no DynamoDB or S3 client is created, there is no
ledger, no package, no lease. The comparison against goldens of main ran green on 5ac7bb0 and was retired because nobody uses draft-deploy. `internal/recovery/regression` still pins that the default path does not depend on recovery.

The classic path does not know about the ledger. For a service that was deployed in recoverable mode it means:

- It deploys fine: it reads versions and the `live` alias from AWS, publishes a version and moves the alias with the rollout
  policy, exactly as before. The alias, versions, triggers and HTTP API created by the recoverable deploys are plain AWS
  resources and are reused. There is no marker that makes the classic path refuse.
- DynamoDB is NOT touched. The `STATE` row keeps its last generation, its baseline and `availability`; nothing is deleted.
  An `OP` that was open stays open (do not leave one open: close it with `resume`, `rollback` or `cancel` first, or accept
  that the service stays BLOCKED/BUSY in the ledger until it is turned on again).
- The classic deploy has none of the safeguards: no lease (two deploys can run at once), no per-step ledger, no automatic
  restore after a failure in the middle of a plan (the classic rollout has its own rollback of the alias only), and no
  `status`.
- A flags-less `deploy` also differs in small things: it builds in the deploy process (no package in S3), `--function` is
  allowed, the IAM role and SSM references are resolved as before, and `--source` is recorded in the summary.

### 3.2 Steps

Preconditions (READ):

1. The service is free: `status` says `AVAILABLE`, no reservation and no operation. If not, finish or close the operation
   first (`runbook-emergency.md` sections 7 and 14).

   ```bash
   draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" \
     --state-table "$DRAFT_DEPLOY_STATE_TABLE" --package-bucket "$DRAFT_DEPLOY_PACKAGE_BUCKET"
   ```

2. Nobody else deploys the service while you change the mode (CI frozen for it).
3. Note the state to come back to: `status` generation, and for every function the live version
   (`aws lambda get-alias --region "$REGION" --function-name <fn> --name live --query FunctionVersion --output text`).

Switch it off:

- **Laptop:** run the deploy without the two settings (unset the variables and do not pass the flags):

  ```bash
  unset DRAFT_DEPLOY_STATE_TABLE DRAFT_DEPLOY_PACKAGE_BUCKET DRAFT_DEPLOY_REQUEST_ID
  draft-deploy plan   --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"    # READ, exit 0 or 2
  draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"    # MUTATES
  ```

  The recoverable-only flags (`--reauthorize`, `--adopt-drift`, `--reason`, `--allow-iam-removal`) are refused in this mode.
- **CI:** set the service back to the classic path in its `deploy.yml` (`recovery: { <stage>: false }`, or remove the key, as
  the onboarding runbook introduces it for PILOT-2). I could not verify the exact key in backend-ci (its `draft_deploy.sh` on
  `main` does not pass the recovery flags yet). Merge that change, then redeploy.

Verify (READ): the deploy ends with exit 0 and every function shows `live` on a published version:

```bash
aws lambda get-alias --region "$REGION" --function-name <fn> --name live --query '[Name,FunctionVersion,RoutingConfig]' --output text
```

Expected: `live  <version>  None`. Check the HTTP API stage and the SQS mappings still point at the alias (`aws lambda
list-event-source-mappings --region "$REGION" --function-name <fn>:live`).

What is lost: the ledger of the deploys made in classic mode (there is none), resume and rollback of those deploys, the
lease, the baseline of what runs now. DynamoDB and S3 data are kept.

Turning it on again: set both settings again. The next recoverable deploy compares AWS with the OLD baseline, finds that the
alias and published code moved (drift) and BLOCKS with reason `DRIFT` (exit 2). Take what AWS holds as the new starting
point, which is the intended way:

```bash
draft-deploy adopt --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --alias live --reason "re-enable recoverable mode after classic deploys"
```

(or `deploy --adopt-drift --reason`). Needs the CI-like variables of `runbook-pilot-laptop.md` section 0.

### 3.3 Proposal, not implemented

An explicit `draft-deploy offboard --service-name S --stage T --reason "..."` would record the exit in the ledger (mark STATE as
`OFFBOARDED`, so `status` says so and a recoverable deploy refuses until `onboard` again) instead of leaving a stale `AVAILABLE`
row that later looks like drift. Size: about 300 lines plus tests (one store write, one status text, a check in the
onboarding path). Risk: low for the classic path (it would not read the row), medium for the state machine (a new
availability value touches CONTRACTS). Not needed for the pilot: the "re-enable then adopt" path above works with today's code.

## 4. Level 3: move a service back to Serverless

### 4.1 What is needed

The migration (`runbook-serverless-onboarding.md`) left the service as plain AWS resources with no stack. Going back means that
a CloudFormation stack must own them again, or be created again. There are two ways:

| Way | What happens | Downtime | Risk |
|---|---|---|---|
| A. Import | create a stack by CloudFormation resource import over the existing resources, then deploy with Serverless | none if done right | high: the template must describe each resource exactly; import cannot change anything |
| B. Recreate | delete the draft-deploy resources, deploy with Serverless so it creates them again | yes (functions, API id, queue) | low-medium, but destructive |

### 4.2 What the AWS documentation says about import

Source: CloudFormation User Guide, "Import AWS resources into a CloudFormation stack manually" and "Resource type support"
(`resource-import-supported-resources`). Read on 2026-11-30.

- Import supported types relevant here: `AWS::Lambda::Function`, `AWS::Lambda::Version`, `AWS::Lambda::Alias`,
  `AWS::Lambda::Permission`, `AWS::Lambda::EventSourceMapping`, `AWS::Lambda::LayerVersion`, `AWS::IAM::Role`,
  `AWS::SQS::Queue`, `AWS::S3::Bucket`, `AWS::ApiGatewayV2::Api`, `Stage`, `Integration`, `Route` (all listed as importable;
  `AWS::S3::BucketPolicy` is importable but not drift-detectable).
- The template must describe the WHOLE stack (existing and imported resources) and every resource to import must have a
  `DeletionPolicy` (any value).
- Each resource is identified by an identifier property and its real value (for example the function name, the role name, the
  queue URL). Get them from `aws cloudformation get-template-summary`.
- An import changeset cannot create, delete or change resources. Properties are NOT compared with reality: CloudFormation
  does not check that the template matches. AWS recommends drift detection right after the import.
- A resource cannot belong to two stacks in the same region, and the old stack must not own it any more (it does not: it was
  deleted with Retain).
- Only one level of nesting.

### 4.3 What this means for platform-test (Serverless side)

From `services/platform-test/serverless.yml` and `config/sls/deploymentSettings.yml` in the api repo:

- Serverless generates logical IDs (`<Fn>LambdaFunction`, `<Fn>LambdaVersion<hash>`, `HttpApi`, `HttpApiRoute...`,
  `<Fn>LambdaPermissionHttpApi`, `<Fn>EventSourceMappingSQS...`) and one `AWS::Lambda::Version` per deploy with a hash of the
  code. `serverless-plugin-lambda-deployments` adds the `live` aliases; with `syncAlias: true` it points them at the stack's
  version after every deploy; `stableVersions` and content addressed zips try to avoid publishing versions.
- To import, the template must contain exactly the resources that exist, with the logical IDs a later `sls deploy` will
  generate (otherwise the next deploy would create duplicates and fail with "already exists"), and the version hash in the
  `Version` logical ID must match the version you import. Both can only be had by running `sls package` for the SAME commit
  and stage and cutting the resulting `cloudformation-template-update-stack.json` down to the importable set. That is a
  manual, per-service, error-prone step.
- Everything draft-deploy changed is NOT in the template and will be reverted by the first Serverless deploy after the import:
  tags (draft-deploy sets the service tags exactly), reserved and provisioned concurrency, async invoke config, the API stage
  `autoDeploy` (draft-deploy makes it manual), the API definition (reimported by draft-deploy from the PKL), and any version
  retention.
- The Lambda functions also carry versions published by draft-deploy that CloudFormation does not know. Serverless prune
  (`serverless-prune-plugin`, 5 versions) will clean them up by its own rules.

### 4.4 Recommendation

For dev and for a service like `platform-test` (test traffic, no data in the queue worth keeping): **way B, recreate**, as the
rehearsal of level 3. Reasons: import needs the exact logical IDs and hashes of Serverless and the template cannot be checked
against AWS before it is applied; a mistake leaves a half-imported stack that Serverless cannot update, and the way out of that
is to recreate anyway. Recreate has a known cost (a few minutes of downtime of a test service, a new API id) and a known
procedure, and it can be rehearsed repeatedly in dev.

For a production service with traffic: recreate is not acceptable as is. Use import (way A) and rehearse it in dev first on a
copy of the service. If the rehearsal fails, the service does not migrate to draft-deploy. That is what the production gate says.

I did not run either way. The steps below are the plan to rehearse, not a verified procedure.

### 4.5 Way B, recreate: steps (dev)

Preconditions:

- The service is free in draft-deploy (`status` AVAILABLE) and frozen in CI, EXCEPT the Serverless deploy you are going to do.
- The api branch to deploy has `serverless.yml` of the service, and `deploy.yml` with `type: serverless-go` and the freeze
  (`deploy.skip.dev`) for the draft-deploy period removed only when you are ready.
- Save an inventory of everything that exists (READ), so that you know what to delete and what you lose:

  ```bash
  mkdir -p "$PILOT_DIR/exit"
  for fn in $(aws lambda list-functions --region "$REGION" --query "Functions[?starts_with(FunctionName, '$SERVICE-$STAGE-')].FunctionName" --output text); do
    aws lambda get-function --region "$REGION" --function-name "$fn" > "$PILOT_DIR/exit/fn-$fn.json"
    aws lambda list-aliases --region "$REGION" --function-name "$fn" > "$PILOT_DIR/exit/aliases-$fn.json"
    aws lambda list-event-source-mappings --region "$REGION" --function-name "$fn" > "$PILOT_DIR/exit/esm-$fn.json"
  done
  aws apigatewayv2 get-apis --region "$REGION" --query "Items[?Name=='$STAGE-$SERVICE']" > "$PILOT_DIR/exit/api.json"
  ```

Steps (MUTATES, one resource type at a time, each with its own confirmation, because deletes cannot be undone):

1. Delete the event source mappings (`aws lambda delete-event-source-mapping --uuid <uuid>`), so that the queue stops being
   consumed by deleted functions. Messages stay in the queue.
2. Delete the HTTP API (`aws apigatewayv2 delete-api --api-id <id>`). The invoke URL changes: tell the users of the endpoint.
3. Delete the functions (`aws lambda delete-function --function-name <fn>`, no qualifier: it deletes all versions and
   aliases). Delete the log groups only if you want to lose the logs.
4. Delete the role and the queue ONLY if Serverless is going to create them with the same names
   (`PlatformTestLambdaRole-dev`, `platform-test-trace-consumer-dev`): a Serverless create with an existing name fails with
   "already exists". Keeping them and removing them from `serverless.yml` is the alternative (changes the Serverless config).
   Deleting the queue drops its messages.
5. Remove the retained `ServerlessDeploymentBucket` only if the new stack creates a bucket with the same name (it is generated,
   so normally no clash).
6. Deploy with Serverless (CI `deploy.yml` `type: serverless-go`, or the manual workflow, with the freeze removed).
7. Verify (READ): the stack is `CREATE_COMPLETE`, every function exists with its alias `live`, the API answers, the queue is
   consumed, and `draft-deploy status` is irrelevant now.
8. Clean the ledger only when you are sure the service will not come back to draft-deploy: leave the rows (they are harmless;
   a later migration finds a `STATE` row and goes the "already onboarded" way, so delete them in dev before migrating again,
   see `runbook-emergency.md` section 11 "dev-only reset").

Lost: downtime, the API id and URL, queued messages if the queue is recreated, function versions and logs, the ledger and
baseline.

### 4.6 Way A, import: outline (to rehearse, not to follow blind)

1. Freeze the service. Save the inventory as above.
2. In a clean checkout of the api commit that is deployed, run `sls package --stage dev` (needs SSM, so it needs AWS: this
   is a decision for the owner). Take `.serverless/cloudformation-template-update-stack.json`.
3. Make the importable template: keep the resources that exist, add `DeletionPolicy: Retain` to each, drop what does not exist
   (`ServerlessDeploymentBucket` if you do not import it; old `Version` resources; the stack Outputs may stay).
4. Create the import changeset with the identifiers (`aws cloudformation create-change-set --change-set-type IMPORT
   --resources-to-import ...`), review it (`describe-change-set`: every change must be `Import`, none `Add`/`Modify`/`Remove`),
   execute it, wait for `IMPORT_COMPLETE`.
5. Run stack drift detection and read it. Differences are what the first `sls deploy` will change.
6. Do a first `sls deploy` on a branch with no code change and read the changeset before it executes where Serverless allows it
   (`sls deploy --noDeploy`/package diff, or `aws cloudformation list-change-sets`). Expect it to revert the items listed in 4.3.
7. Verify that nothing was replaced (no `DELETE_*` events for Lambdas, no new API id).

Stop conditions: any `Add` or `Remove` in the import changeset, a resource that the changeset says it cannot import, or a drift
you cannot explain. Delete the changeset and do way B or stay on draft-deploy.

## 5. Checklist

- [ ] Level chosen from the table in section 1, and why.
- [ ] Service frozen in CI; nobody deploys it meanwhile.
- [ ] `status` AVAILABLE (levels 2 and 3), generation and live versions written down.
- [ ] Verification of the level done and recorded.
- [ ] For level 3: it was rehearsed in dev before this service was migrated (production gate).
