# Runbook: migrating a service from Serverless to draft-deploy

Audience: the person doing the migration (Nico for the pilot). Nothing in this runbook is run by an agent or by CI:
every command is typed by a human, in order, and each step has a check before the next one.

Source of truth: SPEC "Open decision 3" (retain and delete the stack) and "Onboarding" (step 0 of the deploy). Failure
rows: Annex A CH-09.3 and CH-09.4 of the plan. The code side is `run.CheckNoStack` in
`internal/recovery/run/stackcheck.go`: the onboarding (first deploy) REFUSES to start while the stack exists, in any
state, and also refuses when it cannot verify that it is gone (fail closed).

Legend:

- **READ** = read only, safe to repeat.
- **MUTATES** = changes AWS or the service. Run it with care, one at a time, only after the checks above it passed.

The example is `platform-test` in `dev`. Replace the variables for any other service.

## 0. Preconditions and variables

```bash
export AWS_PROFILE=draftea-dev          # the profile of the account being migrated (dev first, prod later)
export AWS_REGION=us-east-1             # the service's region; use the one in its serverless.yml
export SERVICE=platform-test
export STAGE=dev
export STACK="$SERVICE-$STAGE"          # Serverless names the stack <service>-<stage>
export STATE_TABLE=draft_deploy_state
export PKG_BUCKET=draft-deploy-packages-$STAGE
```

If the service sets a custom stack name (`provider.stackName` in `serverless.yml`), use that value for `STACK`; the
code's `StackName(service, stage)` only derives the default.

Check before starting (all READ):

1. Who you are and where (confirm it is the intended account):

   ```bash
   aws sts get-caller-identity
   ```

   Expected: the account id of the target environment. If it is the other environment, stop.

2. The stack exists and nobody else is deploying it:

   ```bash
   aws cloudformation describe-stacks --stack-name "$STACK" \
     --query 'Stacks[0].[StackName,StackStatus,EnableTerminationProtection]' --output text
   ```

   Expected: `platform-test-dev  UPDATE_COMPLETE  False` (or `CREATE_COMPLETE`). A state ending in `_IN_PROGRESS`
   means a deploy is running: wait. `*_FAILED` or `UPDATE_ROLLBACK_COMPLETE`: fix that first (see "Failure
   handling" in step 1).

3. Freeze the service. Agree with the team that nobody deploys this service (Serverless, console, CI) until step 5
   is done. Pause the CI release for it if there is one. (Annex A CH-09.4: Serverless over a migrated service makes
   CloudFormation try to create resources that already exist.)

4. The package bucket and state table exist and are the real names (`draft_deploy_state`,
   `draft-deploy-packages-<env>`):

   ```bash
   aws s3api head-bucket --bucket "$PKG_BUCKET"
   aws dynamodb describe-table --table-name "$STATE_TABLE" --query 'Table.TableStatus' --output text
   ```

   Expected: `head-bucket` prints nothing and exits 0; `describe-table` prints `ACTIVE`.

5. Save the inventory of the stack now. After step 2 this is no longer available from CloudFormation:

   ```bash
   aws cloudformation list-stack-resources --stack-name "$STACK" --output json > "inventory-$STACK.json"
   jq -r '.StackResourceSummaries[] | [.ResourceType,.LogicalResourceId,.PhysicalResourceId,.ResourceStatus] | @tsv' \
     "inventory-$STACK.json"
   ```

   Expected: one line per resource (Lambda functions, `AWS::Lambda::Version`, permissions, log groups, IAM role,
   HTTP API pieces, ...), all in `CREATE_COMPLETE` or `UPDATE_COMPLETE`. Keep this file: step 3 compares against it.

## 1. Last Serverless deploy with `Retain` (MUTATES)

Goal: every resource of the stack carries `DeletionPolicy: Retain`, so deleting the stack in step 2 deletes nothing
in AWS. For the pilot this is PILOT-1 (`chore(platform-test): retain resources before stack removal`) in the api
repo: it adds `DeletionPolicy: Retain` to every resource in `serverless.yml`, including the ones Serverless
generates (Lambda functions and versions, log groups, IAM role, HTTP API, and so on; use `resources.extensions` or
the plugin the PR uses so the generated ones are covered too).

1. Merge and deploy that change with the normal Serverless pipeline, one last time. **MUTATES**: this is a normal
   Serverless deploy, run by CI or by you, not by an agent.

2. Verify (READ). Every resource of the deployed template must say `Retain`:

   ```bash
   aws cloudformation get-template --stack-name "$STACK" --template-stage Original --query TemplateBody --output json \
     | jq -r '.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain") | "\(.key) \(.value.Type)"'
   ```

   Expected: NO output. Any line printed is a resource that would be deleted with the stack: go back, fix
   `serverless.yml`, deploy again, and repeat this check. Do not go on with a single line printed.

   Also confirm the deploy finished:

   ```bash
   aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text
   ```

   Expected: `UPDATE_COMPLETE`.

Failure handling:

- Deploy failed and the stack is `UPDATE_ROLLBACK_COMPLETE`: the template is still the old one (no Retain). Fix the
  cause and deploy again; do not delete the stack.
- Stack is `UPDATE_ROLLBACK_FAILED`: run `aws cloudformation continue-update-rollback --stack-name "$STACK"`
  (**MUTATES**) and read the failure reason with
  `aws cloudformation describe-stack-events --stack-name "$STACK" --max-items 20` (READ).
- Undo: this step has no undo needed. `Retain` only matters when something is deleted.

## 2. Delete the CloudFormation stack (MUTATES, no way back for the stack)

Run only if step 1's check printed nothing and the inventory file from step 0 exists.

1. Termination protection must be off (READ; if it prints `True`, turn it off with
   `aws cloudformation update-termination-protection --no-enable-termination-protection --stack-name "$STACK"`,
   which **MUTATES**):

   ```bash
   aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].EnableTerminationProtection' --output text
   ```

2. Delete (**MUTATES**):

   ```bash
   aws cloudformation delete-stack --stack-name "$STACK"
   aws cloudformation wait stack-delete-complete --stack-name "$STACK"
   ```

   Expected: `delete-stack` prints nothing; `wait` returns 0 after a few minutes (long-running: no output until it
   finishes). The deletion events should all say `DELETE_SKIPPED` (that is what `Retain` does):

   ```bash
   aws cloudformation describe-stack-events --stack-name "$STACK" \
     --query 'StackEvents[?ResourceStatus==`DELETE_SKIPPED`].[LogicalResourceId,ResourceStatus]' --output text
   ```

   After deletion `describe-stack-events` by name stops working; use the stack id from `describe-stacks` before the
   delete if you want the events afterwards.

Failure handling:

- `wait` times out or the stack ends `DELETE_FAILED`: read the reason
  (`aws cloudformation describe-stack-events --stack-name "$STACK" --max-items 20`). Typical cause: a resource that
  could not be deleted and does not have `Retain` (go back to step 1 and fix), or a dependent resource in use. Retry
  the delete only after fixing; it can be retried with `delete-stack --retain-resources <LogicalId> ...` for the
  failed logical ids (**MUTATES**) when the resource is already gone or must be kept.
- Undo: the stack cannot be brought back, but nothing in AWS was deleted. The service keeps running as it is. If you
  need Serverless to manage it again, that is a new CloudFormation import; ask before doing it.

## 3. Verify nothing was left behind (READ)

Three questions: the stack is gone, every retained resource still exists, and nothing orphaned will break the first
deploy.

1. The stack no longer exists. This is exactly what `run.CheckNoStack` will check:

   ```bash
   aws cloudformation describe-stacks --stack-name "$STACK"
   ```

   Expected (non-zero exit): `An error occurred (ValidationError) when calling the DescribeStacks operation: Stack
   with id platform-test-dev does not exist`. If it prints a stack, in any state, the onboarding will refuse to run.
   Any other error here (AccessDenied, throttling, timeout) is NOT proof the stack is gone: fix the access and ask
   again; the code also refuses in that case.

2. The stack does not appear in the account any more, not even as leftover:

   ```bash
   aws cloudformation list-stacks \
     --query "StackSummaries[?StackName=='$STACK' && StackStatus!='DELETE_COMPLETE'].[StackName,StackStatus]" --output text
   ```

   Expected: no output (a `DELETE_COMPLETE` entry is fine, it is history).

3. Every Lambda still exists, with its versions and the alias that triggers will use. For each function in the
   inventory:

   ```bash
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::Function") | .PhysicalResourceId' \
     "inventory-$STACK.json" | while read -r fn; do
     echo "== $fn"
     aws lambda get-function --function-name "$fn" --query 'Configuration.[FunctionName,State,LastUpdateStatus,Version]' --output text
     aws lambda list-versions-by-function --function-name "$fn" --query 'Versions[].Version' --output text
     aws lambda list-aliases --function-name "$fn" --query 'Aliases[].[Name,FunctionVersion]' --output text
   done
   ```

   Expected per function: `Active  Successful  $LATEST`, then a list of versions (`$LATEST 1 2 ...`), then the
   aliases (maybe empty: the first deploy creates `live`, see step 4). `ResourceNotFoundException` means the function
   was deleted: STOP, this is an incident, do not onboard (the code is not what failed; step 1 did not hold).

4. The other retained resources exist. Spot-check by type from the inventory:

   ```bash
   # IAM role
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::IAM::Role") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws iam get-role --role-name {} --query 'Role.[RoleName,Arn]' --output text
   # log groups
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Logs::LogGroup") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws logs describe-log-groups --log-group-name-prefix {} --query 'logGroups[].logGroupName' --output text
   # HTTP API
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::ApiGatewayV2::Api") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws apigatewayv2 get-api --api-id {} --query '[ApiId,Name]' --output text
   ```

   Expected: one line per resource in the inventory. A missing one is an incident: stop.

5. No orphan that will break the first deploy. The first deploy creates or updates what `service.pkl` declares; a
   retained resource with the same name is fine, but a resource that exists under a different name than draft-deploy
   will use, or that draft-deploy wants to create and already exists, can fail the first deploy with `AlreadyExists`.
   Compare the physical names in the inventory against the names draft-deploy resolves (READ; `--dry-run` prints
   the resolved config and deploys nothing):

   ```bash
   draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --dry-run --profile "$AWS_PROFILE"
   ```

   Expected: function names, role and log group names equal to the physical ids in `inventory-$STACK.json`. Any
   difference is a decision for a human (rename in `service.pkl`, or leave the old resource unused and delete it
   later by hand). Do not go on with an unexplained difference.

6. Nothing still ties the service to CloudFormation: no function carries the `aws:cloudformation:stack-name` tag
   that would make a later reader think the stack is alive (tags are only informational; this is a note, not a
   blocker):

   ```bash
   aws lambda list-tags --resource "$(aws lambda get-function --function-name <one-function> --query 'Configuration.FunctionArn' --output text)"
   ```

Undo: nothing to undo in this step. If a check fails after step 2 there is no stack to go back to; fix forward (see
the failure notes in each check). Record the outputs in the ticket.

## 4. First deploy with draft-deploy (the onboarding) (MUTATES)

What happens (SPEC, step 0, case B): the onboarding first runs `run.CheckNoStack` (refuses if the stack exists or
cannot be checked), then creates the `STATE` row already reserved, then takes the photo of what is in AWS as
`observed-op-0.json`, makes sure every function has a published version and the `live` alias pointing at it (creating
them over the code that already runs if missing), and closes with `generation 1`, `baseline-1.json` and an `OP#op-0`
of kind `ONBOARD`, status `ADOPTED`. Then the normal deploy continues.

Prerequisites: steps 1 to 3 done; `deploy.yml` of the service says `type: draft-deploy` and `recovery: { dev: true }`
(PILOT-2); the service is frozen.

Before: confirm there is no state yet (READ):

```bash
aws dynamodb query --table-name "$STATE_TABLE" \
  --key-condition-expression 'PK = :pk' \
  --expression-attribute-values '{":pk":{"S":"SERVICE#<account-or-env-prefix>#platform-test#dev"}}' \
  --select COUNT
```

Replace the PK prefix with the one `draft-deploy status` prints (the key format is in `docs/recovery/CONTRACTS.md`).
Expected: `Count: 0`. A non-zero count means the service was already onboarded or an onboarding was interrupted: do
not run the first deploy; use `draft-deploy status` and the recover commands.

Run (**MUTATES**, from the CI job `deploy.yml` of backend-ci with the draft-deploy preset, or locally with a
profile if that is what was agreed). The CI command is the same one `scripts/bash/draft_deploy.sh` runs:

```bash
draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --source CI \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
```

The flags can also come from the environment: `DRAFT_DEPLOY_STATE_TABLE` and `DRAFT_DEPLOY_PACKAGE_BUCKET`. Both
must be set or none (half configured fails loudly).

Verify (READ):

```bash
draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
```

Expected: availability `AVAILABLE`, generation at least `1` (`1` if the first deploy did only the onboarding, `2` if
it also deployed the package), baseline present, and the `OP#op-0` operation `ONBOARD` / `ADOPTED`. Then per function:

```bash
aws lambda get-alias --function-name <function> --name live --query '[Name,FunctionVersion]' --output text
```

Expected: `live  <version>`, a version that exists in `list-versions-by-function`.

Failure handling:

- Error `serverless cloudformation stack still exists ... stack "platform-test-dev" is in state ...`: the stack is
  still there; go back to step 2. Nothing was written (the check runs before the STATE row).
- Error `cannot verify that the serverless cloudformation stack is gone`: the check could not ask CloudFormation (read
  the wrapped cause: AccessDenied means the role needs `cloudformation:DescribeStacks`; throttling or timeout: retry).
  Nothing was written. Do not bypass it.
- The deploy fails after the onboarding wrote state: do not delete rows by hand. Use `draft-deploy status`, then the
  recover commands (`resume`, `rollback`) as the emergency runbook says. A failed first deploy is rolled back to
  `baseline-1`, the photo of what Serverless left.
- Undo: `draft-deploy rollback` (next step) returns to baseline 1 (what Serverless left). The stack is not coming
  back; that is expected.

## 5. Test rollback (MUTATES)

Goal: prove, on the migrated service, that a rollback goes back to a known good state, before anyone depends on it.
Do it in dev, once, with the service still frozen.

1. Make a small, harmless second deploy so there is something to roll back from (for example a changed env var
   value, a log level). Deploy it as in step 4 (**MUTATES**), and note the version of each function before and after:

   ```bash
   aws lambda get-alias --function-name <function> --name live --query FunctionVersion --output text
   ```

2. Roll back (**MUTATES**):

   ```bash
   draft-deploy rollback --service-name "$SERVICE" --stage "$STAGE" --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
   ```

3. Verify (READ):

   ```bash
   draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
   aws lambda get-alias --function-name <function> --name live --query FunctionVersion --output text
   ```

   Expected: the last operation `ROLLED_BACK`, availability `AVAILABLE`, and each `live` alias back on the version it
   had before step 1's second deploy; the configuration (env vars, memory, timeout) equal to that version's.
   If `draft-deploy status` and AWS disagree, that is a bug: stop and report it with both outputs.

Failure handling: if the rollback ends `BLOCKED`, `status` prints the reason and the suggested command; do not edit
the state table by hand. Undo: a new normal deploy puts the service forward again.

## Done: the migration is finished when

All of these hold (and are written in the ticket with the command outputs):

1. `describe-stacks --stack-name "$STACK"` fails with `ValidationError ... does not exist`.
2. Every Lambda, role, log group and API from the inventory still exists (step 3).
3. `draft-deploy status` shows the service `AVAILABLE`, with `generation >= 1`, a baseline, and `OP#op-0` `ONBOARD`.
4. Every function has the `live` alias on an existing version, and triggers point at the alias.
5. The test rollback in dev ended `ROLLED_BACK` and AWS matches `status`.
6. Nobody deploys the service with Serverless or the console from now on (CH-09.4); the Serverless pipeline for it
   is removed or skipped.

## Notes and assumptions

- The agent that wrote this runbook did not run any command in it. Commands and expected outputs were written from
  the SPEC, the plan, the AWS CLI documentation and the current draft-deploy flags (`--service-name`, `--stage`,
  `--source`, `--state-table`, `--package-bucket`, `--dry-run`, `--profile`).
- `status` and `rollback` are still stubs when this was written. Their flags here assume they take the same
  `--service-name` and `--stage` as `deploy`; confirm with `draft-deploy <command> --help` when R tasks land.
- The state row key (`PK`) format is in `docs/recovery/CONTRACTS.md`; the `status` output is the reference.
- prod: repeat the whole runbook with `AWS_PROFILE`, `STAGE=prod` and `PKG_BUCKET=draft-deploy-packages-prod`, with
  approval; do not start prod before dev ended with the criterion above.
