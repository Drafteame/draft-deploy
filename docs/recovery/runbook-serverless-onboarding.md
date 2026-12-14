# Runbook: migrating a service from Serverless to draft-deploy

Audience: the person doing the migration (Nico for the pilot). Nothing in this runbook is run by an agent or by CI:
every command is typed by a human, in order, and each step has a check before the next one.

> **Status banner: this runbook is not fully executable yet.**
>
> - `draft-deploy status` and `draft-deploy rollback` exist in this tree with their own flags (`--service-name`, `--stage`, ...).
>   Do not invent flags: run `draft-deploy <command> --help` and use what it prints. `status` only reads the recorded
>   state; it does not query AWS and does not print the baseline key.
> - The state table and package bucket come from the infra PRs #4415 / #4416, which are OPEN (not applied) at the time
>   of writing. Step 0.4 fails until they are applied.

Source of truth: SPEC "Open decision 3" (retain and delete the stack) and "Onboarding" (step 0 of the deploy). Failure
rows: Annex A CH-09.3 and CH-09.4 of the plan. The code side is in `internal/recovery/run/stackcheck.go`:

- `CheckNoStack(ctx, cfn, stackName)`: the onboarding (first deploy) REFUSES to start while the stack exists, in any
  state, and also refuses when it cannot verify that it is gone (fail closed).
- `CheckFunctionsNotManagedByStack`: a second check that does not depend on the stack name. If a function carries the
  tag `aws:cloudformation:stack-name` AND the stack that tag names still exists, the onboarding refuses (this
  covers a custom `provider.stackName`). A tag whose stack is already gone is a harmless leftover and does not
  refuse. If the stack named by the tag cannot be checked, it refuses (fail closed).
- S6/G1 always call BOTH checks: `CheckNoStack` with the explicit `stackName` from the service config
  (`CheckNoServerlessStack` only as a fallback when there is none) and `CheckFunctionsNotManagedByStack`.

Legend:

- **READ** = read only, safe to repeat.
- **MUTATES** = changes AWS or the service. Run it with care, one at a time, only after the checks above it passed.

Copy the `bash -euo pipefail <<'EOF'` blocks from the rendered Markdown (or strip the list indentation): the closing
`EOF` must start at column 0 or the heredoc never ends.

The example is `platform-test` in `dev`. Replace the variables for any other service.

## 0. Preconditions and variables

```bash
export AWS_PROFILE=draftea-dev          # assumed name: CONFIRM it is the profile of the account being migrated
export AWS_PAGER=""                     # no pager: some aws calls run inside `while read` loops and would block on less
export REGION=us-east-2                 # platform-test dev: ${opt:region,"us-east-2"} in its serverless.yml (PILOT-1, api #12465)
export SERVICE=platform-test
export STAGE=dev
export STACK="$SERVICE-$STAGE"          # Serverless default <service>-<stage>; use provider.stackName if the service sets one
export STATE_TABLE=draft_deploy_state
export PKG_BUCKET=draft-deploy-packages-$STAGE   # the -dev suffix follows the S3 module convention: CONFIRM with head-bucket (0.4)
```

Every `aws` command below carries `--region "$REGION"` on purpose: not every AWS CLI version honors `AWS_REGION`,
and a wrong region makes step 3.1 answer "Stack ... does not exist" for a stack that is alive in another region.
The region comes from the service's own `serverless.yml`, not from the shell default.

Check before starting (all READ):

1. Who you are, which region, which account (confirm they are the intended ones; stop if not):

   ```bash
   echo "profile=$AWS_PROFILE region=$REGION"
   aws configure list
   aws sts get-caller-identity --region "$REGION"
   export ACCOUNT_ID=$(aws sts get-caller-identity --region "$REGION" --query Account --output text)
   echo "account=$ACCOUNT_ID region=$REGION stage=$STAGE"
   grep -n 'region' services/$SERVICE/serverless.yml     # in the api repo: the region Serverless really deploys to
   ```

   Expected: the account id of the target environment, `region` equal to what `serverless.yml` resolves for this
   stage. Write both in the ticket (they are part of the "done" criterion).

2. The stack exists, in this region, and nobody else is deploying it. Capture its id (needed after deletion, when the
   name stops working) and keep full evidence:

   ```bash
   aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" \
     --query 'Stacks[0].[StackName,StackStatus,EnableTerminationProtection,StackId]' --output text
   export STACK_ID=$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" --query 'Stacks[0].StackId' --output text)
   aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" --output json > "describe-$STACK.json"
   aws cloudformation get-template --region "$REGION" --stack-name "$STACK" --template-stage Original --output json > "template-original-$STACK.json"
   ```

   Expected: `platform-test-dev  UPDATE_COMPLETE  False  arn:aws:cloudformation:us-east-2:<acct>:stack/platform-test-dev/<uuid>`.
   A state ending in `_IN_PROGRESS` means a deploy is running: wait. `*_FAILED` or `UPDATE_ROLLBACK_COMPLETE`: fix
   that first (see "Failure handling" in step 1). Re-run the `get-template` evidence capture right after step 1 (the
   file saved here is the pre-Retain template).

3. Freeze the service. Agree with the team that nobody deploys this service (Serverless, console, CI) until step 5
   is done. Pause the CI release for it if there is one. (Annex A CH-09.4: Serverless over a migrated service makes
   CloudFormation try to create resources that already exist.)

4. The package bucket and state table exist (READ). These come from infra #4415 / #4416; until they are applied this
   fails, and the migration waits:

   ```bash
   aws s3api head-bucket --region "$REGION" --bucket "$PKG_BUCKET"
   aws dynamodb describe-table --region "$REGION" --table-name "$STATE_TABLE" --query 'Table.TableStatus' --output text
   ```

   Expected: `head-bucket` prints nothing and exits 0 (if it says 404, the real bucket name differs from the
   `-<env>` convention: take it from the infra module outputs); `describe-table` prints `ACTIVE`.

5. Save the inventory of the stack now. After step 2 this is no longer available from CloudFormation:

   ```bash
   aws cloudformation list-stack-resources --region "$REGION" --stack-name "$STACK" --output json > "inventory-$STACK.json"
   jq -r '.StackResourceSummaries[] | [.ResourceType,.LogicalResourceId,.PhysicalResourceId,.ResourceStatus] | @tsv' \
     "inventory-$STACK.json"
   ```

   Expected: one line per resource, all in `CREATE_COMPLETE` or `UPDATE_COMPLETE`. For platform-test that is Lambda
   functions, `AWS::Lambda::Version`, `AWS::Lambda::Alias` named `live` (created by `serverless-plugin-lambda-deployments`),
   permissions, the IAM role `PlatformTestLambdaRole-dev`, the HTTP API pieces (Api, Stage, routes, integrations), the SQS
   queue `platform-test-trace-consumer-dev` with its `AWS::Lambda::EventSourceMapping`, and maybe a layer. There are
   NO log groups in the stack (`disableLogs: true`). Keep the file: step 3 compares against it.

6. **NEEDS_NICO: decision, BEFORE step 2 (the point of no return).** Decide how draft-deploy will own what Serverless
   leaves behind, because step 4 can fail AFTER the stack is deleted if this is not settled. What the code does
   (read from the repo, nothing run):

   - `EnsureRole` (`internal/resources/iam.go`) computes the role name `<service>-<stage>-<name>`
     (`platform-test-dev-<name>`) from `service.pkl`. With a `ref` it returns the string as is and neither reads nor
     writes IAM. Without a `ref` it reads that derived name: if the role does not exist it creates it (tag
     `managedBy=draft-deploy`); if it exists WITHOUT the tag `managedBy=draft-deploy` it fails with
     `role "..." exists but is not managed by draft-deploy`.
   - Before touching anything `deploy` runs `ObserveRole` and `CheckRoleCompatibility`
     (`internal/actions/deploy/deploy.go`, `internal/deployer/role_compatibility.go`): if the `live` alias already
     exists and the role of the live version differs from the desired one, the deploy fails with
     `RoleCompatibilityError` ("execution role change is not supported during gradual rollout"). In platform-test
     `live` exists (the lambda-deployments plugin creates it and it is retained), so the role cannot be changed in the
     first deploy.
   - The retained role is `PlatformTestLambdaRole-dev`, a different name from the derived one, and an IAM role cannot
     be renamed.
   - Queues are never created by draft-deploy ("queue creation remains an infrastructure concern"): a queue is
     declared with `ref` to an external ARN, and the function `sqs` event uses that ARN.
   - The deploy ends with "sync events": for each `sqs` event it lists the event source mappings of
     `<function>:<alias>` for that queue ARN and updates the one it finds, or creates one if none. It also deletes
     mappings of `<function>:<alias>` whose queue is not in the PKL.

   **Role.** The only viable option is (a).

   - (a) Keep the retained role with `ref` in `service.pkl`. The `ref` must be the EXACT ARN string that Lambda
     reports as `Role` of the live version, because it is compared as a plain string with what Lambda reports.
     Copy it from Lambda, NOT from IAM (`aws iam get-role` can return a different Path and the strings would differ):

     ```bash
     aws lambda get-function --region "$REGION" --function-name <fn> --query Configuration.Role --output text
     ```

     Any difference makes the first deploy fail after the point of no return. I did not run `pkl`; confirm the
     exact PKL field in the service template. **Before step 2, `draft-deploy plan` (READ) must show ZERO role
     changes** for every function, with the `ref` already written:

     ```bash
     draft-deploy plan --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"
     ```

   - (b) Adopt a role by tagging it: only for a role that ALREADY has the derived name
     `<service>-<stage>-<name>`; it does not apply to `PlatformTestLambdaRole-dev`. The exact tag is key `managedBy`,
     value `draft-deploy` (`config.ManagedBy`), and adopting also lets draft-deploy rewrite the trust policy and the
     policies declared in the PKL. **MUTATES**, with the account guard:

     ```bash
     export REGION ACCOUNT_ID STACK STACK_ID
     bash -euo pipefail <<'EOF'
     : "${REGION:?}" "${ACCOUNT_ID:?}"
     [ "$(aws sts get-caller-identity --region "$REGION" --query Account --output text)" = "$ACCOUNT_ID" ] || { echo "ABORT: wrong account"; exit 1; }
     aws iam tag-role --role-name <derived-name> --tags Key=managedBy,Value=draft-deploy
     EOF
     ```

   - (c) Move to a role of its own (declare a managed role and let the first deploy create it): **NOT VIABLE while
     `live` exists** (`RoleCompatibilityError`, see above). It would need the role to be changed outside
     draft-deploy first. Do not choose it.

   **SQS queue `platform-test-trace-consumer-dev`.** It stays as the retained, infra-style resource: nobody manages it
   after the migration except by hand or by infra code. Declare it in `service.pkl` with `ref` to its ARN
   (`aws sqs get-queue-attributes --region "$REGION" --queue-url <url> --attribute-names QueueArn`) so the function
   `sqs` event resolves. Decision needed from Nico: whether to move it to infra code (Terraform) later.

   **Retained event source mapping: look at it NOW (READ).** The inventory from 0.5 already exists, so find out
   before step 2 which case applies. The sync only finds a mapping that targets `<function>:live`:

   ```bash
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::EventSourceMapping") | .PhysicalResourceId' "inventory-$STACK.json" \
     | while read -r uuid; do
       aws lambda get-event-source-mapping --region "$REGION" --uuid "$uuid" --query '[UUID,State,EventSourceArn,FunctionArn]' --output text
     done
   ```

   - If `FunctionArn` ends in `:live`, the first deploy finds it by queue ARN and updates it. Nothing to do.
   - If it targets the unqualified function (no `:live`), the sync will not see it and will CREATE a second mapping on
     the alias: two consumers on one queue (double processing). Then the old mapping has to be deleted, but NOT now:
     it is done in step 3.7, after the stack is gone and just before step 4, so that there is neither drift nor
     double consumption in the window.

   Anything else in the inventory that `service.pkl` does not declare: leave it, delete it later by hand, or declare it.

   Step 3.5 (below) re-checks this decision against what draft-deploy resolves after the stack is gone. **If the
   decision is not taken, do not go to step 2.**

**Keep CI from deploying the service while it has no stack (DEV-967).** Almost any merge to `main` of `api` deploys about
29 services, because change detection follows Go imports. If CI runs `serverless deploy` on this service between the
deletion of the stack (step 2) and the first draft-deploy deploy (step 4), it creates a junk stack that blocks the
onboarding and the import. A merge freeze is not an option, so leave the service out of that stage with the repo
variable `DEPLOY_SKIP_SERVICES` of the repository that deploys it (comma-separated `service:stage` pairs; backend-ci
`setup_deploy` leaves each pair out of the matrix of that stage and logs `Skipping <service> ... DEPLOY_SKIP_SERVICES`):

```bash
# READ the current value first, then add the pair; do not overwrite other pairs.
gh variable get DEPLOY_SKIP_SERVICES --repo Drafteame/api
gh variable set DEPLOY_SKIP_SERVICES --repo Drafteame/api --body "platform-test:dev"   # MUTATES, before step 2
gh variable set DEPLOY_SKIP_SERVICES --repo Drafteame/api --body ""                    # MUTATES, after step 4 and the `deploy.yml` change are merged
```

It needs no merge and works until the `deploy.yml` change (`type` is one value for every stage) is merged. A manual
`force_deploy` does not override it. A malformed entry fails the setup instead of deploying. Without the variable
nothing changes.

## 1. Last Serverless deploy with `Retain` (MUTATES)

Goal: every resource of the stack carries `DeletionPolicy: Retain`, so deleting the stack in step 2 deletes nothing
in AWS. For the pilot this is PILOT-1 (`chore(platform-test): retain resources before stack removal`, api #12465):
it adds `DeletionPolicy: Retain` to every resource in `serverless.yml`, including the ones Serverless and its plugins
generate (Lambda functions, versions and aliases, IAM role, HTTP API, queue, mapping, deployment bucket and its policy;
the PR uses a plugin for this so the generated ones are covered too).

0. **Without a branch, a plugin or a Serverless deploy (DEV-966): the "Migrate service" workflow.** Run it from the
   `api` repository (Actions, "Migrate service", `.github/workflows/migrate_service.yml`) with `step=retain`; the
   retain and check-retain commands themselves live in `scripts/bash/migrate-to-draft-deploy.sh` of `backend-ci`, which
   the workflow runs with the credentials of the stage, so nobody needs them locally. The step does this directly on
   the deployed stack: it gets the deployed template, adds `DeletionPolicy: Retain` and `UpdateReplacePolicy: Retain`
   to every resource, runs `update-stack` with that template, the same capabilities and every parameter on
   `UsePreviousValue` (no resource is modified, so CloudFormation does not touch code or configuration), and then
   verifies the physical ids, the policies and that nothing else changed in the template. It refuses a stack that is
   not `CREATE/UPDATE_COMPLETE` (or `UPDATE_ROLLBACK_COMPLETE`) and sends a template over 51200 bytes through S3. The
   role needs `cloudformation:UpdateStack`. `step=check` repeats only the read check (`check-retain`, which must print
   0 `FAIL`); run it right before `step=delete-stack`, which deletes the stack only when every resource is `Retain`.
   If you use it, skip to step 2 of this section (the verification), which `check-retain` already does.

1. Merge and deploy that change with the normal Serverless pipeline, one last time. **MUTATES**: this is a normal
   Serverless deploy, run by CI or by you, not by an agent.

2. Verify (READ). Every resource of the deployed template must say `Retain`. The `Original` template may come back as
   a JSON string or as an object depending on the CLI version, hence the `fromjson` guard; a YAML template (not
   produced by Serverless) would need `yq` instead:

   ```bash
   aws cloudformation get-template --region "$REGION" --stack-name "$STACK" --template-stage Original --output json \
     --query TemplateBody > "template-original-$STACK.after-retain.json"
   jq 'if type=="string" then fromjson else . end' "template-original-$STACK.after-retain.json" \
     | jq -r '.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain") | "\(.key) \(.value.Type)"'
   ```

   Expected: NO output. Any line printed is a resource that would be deleted with the stack: go back, fix
   `serverless.yml`, deploy again, and repeat this check.

   Also confirm the deploy finished:

   ```bash
   aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text
   ```

   Expected: `UPDATE_COMPLETE`.

   **If this step 1.2 is not green, do NOT go to step 2.** Step 2 repeats this check immediately before deleting,
   because someone can redeploy without `Retain` between the two.

Failure handling:

- Deploy failed and the stack is `UPDATE_ROLLBACK_COMPLETE`: the template is still the old one (no Retain). Fix the
  cause and deploy again; do not delete the stack.
- Stack is `UPDATE_ROLLBACK_FAILED`: run (**MUTATES**, with the account guard) and then read the failure reason
  (READ) with `aws cloudformation describe-stack-events --region "$REGION" --stack-name "$STACK_ID" --max-items 20`:

  ```bash
  export REGION ACCOUNT_ID STACK STACK_ID
  bash -euo pipefail <<'EOF'
  : "${REGION:?}" "${ACCOUNT_ID:?}"
  [ "$(aws sts get-caller-identity --region "$REGION" --query Account --output text)" = "$ACCOUNT_ID" ] || { echo "ABORT: wrong account"; exit 1; }
  aws cloudformation continue-update-rollback --region "$REGION" --stack-name "$STACK_ID"
  EOF
  ```
- Undo: nothing to undo. `Retain` only matters when something is deleted.

## POINT OF NO RETURN: checklist before step 2

Do not run step 2 until every line is true, with its output in the ticket:

- [ ] Step 1.2 is green: `Retain` verified in the `Original` template ALREADY DEPLOYED (not just in the PR).
- [ ] You understand that the guarded block of step 2.2 repeats the status and `Retain` checks and runs the delete
      inside it: it either ends without `ABORT` (and has requested the delete) or stops before deleting.
- [ ] `inventory-$STACK.json` and the evidence from 0.2 are saved.
- [ ] Termination protection is off (2.1).
- [ ] Region and account were confirmed in 0.1 (`$REGION`, `$ACCOUNT_ID` match the service).
- [ ] The decision in 0.6 (role `ref` copied from Lambda, queue, mapping) is taken and written in `service.pkl`, and
      `draft-deploy plan` shows zero role changes.
- [ ] The service is frozen (0.3).

## 2. Delete the CloudFormation stack (MUTATES, no way back for the stack)

Everything here uses `--stack-name "$STACK_ID"` (the ARN) with `--region "$REGION"`, never the bare name: the ARN pins
region and account and the call fails if they do not match.

1. Termination protection (READ). If it prints `True`, turn it off first with
   `aws cloudformation update-termination-protection --region "$REGION" --no-enable-termination-protection --stack-name "$STACK_ID"`
   (**MUTATES**; run it inside the same kind of guarded `bash -euo pipefail` block, with the account check):

   ```bash
   aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK_ID" --query 'Stacks[0].EnableTerminationProtection' --output text
   ```

2. Guards, fresh `Retain` check and delete, in ONE block (**MUTATES**). It runs in its own `bash -euo pipefail`, so
   any failing command, an unset variable, or a failure inside a pipe stops it BEFORE the delete; the delete is the
   last command of the block and cannot run if anything above failed. An empty or failed answer from AWS is not "all
   Retain": the template must parse and contain resources, or the block aborts.

   ```bash
   export REGION ACCOUNT_ID STACK STACK_ID
   bash -euo pipefail <<'EOF'
   : "${REGION:?}" "${STACK_ID:?}" "${ACCOUNT_ID:?}" "${STACK:?}"
   [ "$(aws sts get-caller-identity --region "$REGION" --query Account --output text)" = "$ACCOUNT_ID" ] \
     || { echo "ABORT: wrong account"; exit 1; }
   case "$STACK_ID" in
     "arn:aws:cloudformation:$REGION:$ACCOUNT_ID:stack/$STACK/"*) ;;
     *) echo "ABORT: STACK_ID does not match region/account/stack"; exit 1;;
   esac
   [ "$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK_ID" --query 'Stacks[0].StackStatus' --output text)" = "UPDATE_COMPLETE" ] \
     || { echo "ABORT: stack is not UPDATE_COMPLETE"; exit 1; }
   [ "$(aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK_ID" --query 'Stacks[0].EnableTerminationProtection' --output text)" = "False" ] \
     || { echo "ABORT: termination protection is on"; exit 1; }
   tpl=$(aws cloudformation get-template --region "$REGION" --stack-name "$STACK_ID" --template-stage Original --output json --query TemplateBody)
   tpl=$(printf '%s' "$tpl" | jq 'if type=="string" then fromjson else . end')
   printf '%s' "$tpl" | jq -e '(.Resources | type == "object") and ((.Resources | length) > 0)' >/dev/null \
     || { echo "ABORT: template empty or unreadable"; exit 1; }
   bad=$(printf '%s' "$tpl" | jq -r '.Resources | to_entries[] | select(.value.DeletionPolicy != "Retain") | "\(.key) \(.value.Type)"')
   [ -z "$bad" ] || { echo "ABORT, no Retain:"; echo "$bad"; exit 1; }
   read -r -p "type $STACK to delete it: " answer </dev/tty
   [ "$answer" = "$STACK" ] || { echo "ABORT: not confirmed"; exit 1; }
   aws cloudformation delete-stack --region "$REGION" --stack-name "$STACK_ID"
   echo "delete-stack requested"
   EOF
   ```

   Expected: it asks for the typed confirmation and ends with `delete-stack requested`. Any `ABORT` or any error
   means nothing was deleted: fix the cause and run the block again from the top. Do not run `delete-stack` by hand.

3. Wait and verify (outside the block; READ):

   ```bash
   aws cloudformation wait stack-delete-complete --region "$REGION" --stack-name "$STACK_ID"
   ```

   Expected: returns 0 after a few minutes (no output until it finishes). The deletion events should say
   `DELETE_SKIPPED` for every resource (that is what `Retain` does). After deletion the NAME no longer works for
   `describe-stack-events`: use `$STACK_ID`:

   ```bash
   aws cloudformation describe-stack-events --region "$REGION" --stack-name "$STACK_ID" \
     --query 'StackEvents[?ResourceStatus==`DELETE_SKIPPED`].[LogicalResourceId,ResourceStatus]' --output text
   ```

Failure handling:

- `wait` times out or the stack ends `DELETE_FAILED`: read the reason
  (`aws cloudformation describe-stack-events --region "$REGION" --stack-name "$STACK_ID" --max-items 20`). Typical
  cause: a resource without `Retain` that could not be deleted (go back to step 1). Only when the stack is in
  `DELETE_FAILED`, `aws cloudformation delete-stack --region "$REGION" --stack-name "$STACK_ID" --retain-resources <LogicalId> ...`
  can be retried for the failed logical ids (**MUTATES**); `--retain-resources` is not valid on a healthy stack.
- Undo: the stack cannot be brought back, but nothing in AWS was deleted. The service keeps running as it is. If you
  need Serverless to manage it again, that is a new CloudFormation import; ask before doing it.

## 3. Verify nothing was left behind (READ)

Three questions: the stack is gone, every retained resource still exists, and nothing will break the first deploy.

1. The stack no longer exists, in the right region. This is exactly what `run.CheckNoStack` checks:

   ```bash
   aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK"
   ```

   Expected (non-zero exit): `An error occurred (ValidationError) when calling the DescribeStacks operation: Stack
   with id platform-test-dev does not exist`. If it prints a stack, in any state, the onboarding will refuse to run.
   Any other error (AccessDenied, throttling, timeout) is NOT proof the stack is gone: fix it and ask again; the
   code also refuses in that case. The `ValidationError` is only meaningful with the correct `$REGION` (0.1).

2. The stack does not appear in the region any more, not even half-deleted:

   ```bash
   aws cloudformation list-stacks --region "$REGION" \
     --query "StackSummaries[?StackName=='$STACK' && StackStatus!='DELETE_COMPLETE'].[StackName,StackStatus]" --output text
   ```

   Expected: no output (a `DELETE_COMPLETE` entry is fine, it is history).

3. Every Lambda still exists, with its versions and its aliases. In platform-test `serverless-plugin-lambda-deployments`
   already created `AWS::Lambda::Alias` `live` in the stack and it was retained, so the aliases are NOT empty:

   ```bash
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::Function") | .PhysicalResourceId' \
     "inventory-$STACK.json" | while read -r fn; do
     echo "== $fn"
     aws lambda get-function --region "$REGION" --function-name "$fn" --query 'Configuration.[FunctionName,State,LastUpdateStatus,Version]' --output text
     aws lambda list-versions-by-function --region "$REGION" --function-name "$fn" --query 'Versions[].Version' --output text
     aws lambda list-aliases --region "$REGION" --function-name "$fn" --query 'Aliases[].[Name,FunctionVersion]' --output text
     aws lambda list-tags --region "$REGION" --resource "$(aws lambda get-function --region "$REGION" --function-name "$fn" --query 'Configuration.FunctionArn' --output text)"
   done
   ```

   Expected per function: `Active  Successful  $LATEST`, then versions (`$LATEST 1 2 ...`), then
   `live  <version>`. NOTE: this changes what S6 observes in the onboarding: the photo of AWS already has a `live`
   alias on a published version, so S6 adopts it instead of creating one. The tags list still shows
   `aws:cloudformation:stack-name` (CloudFormation tags stay on retained resources). After a correct migration that
   orphan tag is NORMAL: it names a stack that no longer exists, and the code does not refuse because of it.

   `ResourceNotFoundException` means the function was deleted: STOP, this is an incident, do not onboard (step 1 did
   not hold).

4. The other retained resources exist (one line per resource of the inventory; a missing one is an incident):

   ```bash
   # IAM role
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::IAM::Role") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws iam get-role --role-name {} --query 'Role.[RoleName,Arn]' --output text
   # HTTP API (and its stage)
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::ApiGatewayV2::Api") | .PhysicalResourceId' "inventory-$STACK.json" \
     | while read -r api; do
       aws apigatewayv2 get-api --region "$REGION" --api-id "$api" --query '[ApiId,Name]' --output text
       aws apigatewayv2 get-stages --region "$REGION" --api-id "$api" --query 'Items[].StageName' --output text
     done
   # SQS: the PhysicalResourceId of AWS::SQS::Queue is the queue URL
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::SQS::Queue") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws sqs get-queue-attributes --region "$REGION" --queue-url {} --attribute-names QueueArn
   # Event source mappings: the PhysicalResourceId is the UUID (their FunctionArn was already read in 0.6)
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::EventSourceMapping") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws lambda get-event-source-mapping --region "$REGION" --uuid {} --query '[UUID,State,EventSourceArn,FunctionArn]' --output text
   # Layers (the PhysicalResourceId is the layer version ARN)
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::LayerVersion") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws lambda get-layer-version-by-arn --region "$REGION" --arn {} --query '[LayerVersionArn,Version]' --output text
   # S3 buckets in the stack, e.g. ServerlessDeploymentBucket (it IS in the stack, with its BucketPolicy, and is retained, PILOT-1 api #12465)
   jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::S3::Bucket") | .PhysicalResourceId' "inventory-$STACK.json" \
     | xargs -I{} aws s3api head-bucket --region "$REGION" --bucket {}
   ```

   Expected: each prints its identifiers. Log groups are NOT in this list on purpose: the platform-test stack has
   `disableLogs: true`, so the inventory has no `AWS::Logs::LogGroup` and an empty loop for them is normal, not an alarm.

5. The first deploy will not collide with what is left. `deploy --dry-run` does not mutate AWS (it returns before
   deploying), but it does call `sts:GetCallerIdentity` and evaluates the PKL. What it prints: function name, role
   (it can come out empty, because the effective role is resolved later), timeout and memory. It does NOT print log
   group names, so it is not enough for a full name cross-check. The better tool is `draft-deploy plan`, which is
   read-only and compares the PKL with AWS (`--service-name`, `--stage`, `--profile`, `--json`); run it and read what
   it says it would create or change. I did not run either, so how much of the role, queue and mapping `plan` covers
   has to be confirmed from its output:

   ```bash
   draft-deploy plan --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE"
   draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --dry-run --profile "$AWS_PROFILE"
   ```

   A retained resource with the same name is NOT always fine. For the IAM role it is not: see the decision in 0.6
   (`role ... exists but is not managed by ...`). If `plan` shows draft-deploy creating a role, queue, mapping or
   function that already exists in the inventory, or a role name different from `PlatformTestLambdaRole-dev` with no
   `ref:`, stop and settle it before the first deploy. The first deploy runs AFTER the stack is gone, so a mistake here
   cannot be undone by going back to CloudFormation.

   Rule of the second code check: the tag `aws:cloudformation:stack-name` of a Lambda only counts as "managed by a
   stack" if the stack it names still exists. Retained Lambdas keep the tag after the stack is deleted, so an orphan
   tag after step 2 is expected and does not block the onboarding; a tag naming a live stack does, and a tag whose
   stack cannot be checked does too (fail closed).

7. Conditional: the retained event source mapping targets the unqualified function (case found in 0.6). Only now,
   with the stack gone and just before step 4, delete it so the first deploy creates the one on `live`
   (**MUTATES**; consumption of the queue pauses until the first deploy recreates it). It must come AFTER the `Retain`
   was confirmed (1.2) and the stack was deleted (2). Set `FN` to the name of the function whose mapping you are
   deleting. The UUID comes from the inventory; the block prints each `FunctionArn`, skips mappings of other
   functions, and asks for confirmation before deleting:

   ```bash
   export REGION ACCOUNT_ID STACK FN
   bash -euo pipefail <<'EOF'
   : "${REGION:?}" "${ACCOUNT_ID:?}" "${STACK:?}" "${FN:?}"
   [ "$(aws sts get-caller-identity --region "$REGION" --query Account --output text)" = "$ACCOUNT_ID" ] || { echo "ABORT: wrong account"; exit 1; }
   uuids=$(jq -r '.StackResourceSummaries[] | select(.ResourceType=="AWS::Lambda::EventSourceMapping") | .PhysicalResourceId' "inventory-$STACK.json")
   [ -n "$uuids" ] || { echo "ABORT: no mapping in the inventory"; exit 1; }
   for uuid in $uuids; do
     fa=$(aws lambda get-event-source-mapping --region "$REGION" --uuid "$uuid" --query 'FunctionArn' --output text)
     echo "mapping $uuid -> $fa"
     case "$fa" in *":function:$FN") ;; *) echo "skip: not the unqualified mapping of $FN"; continue;; esac
     read -r -p "delete mapping $uuid ($fa)? type yes: " ans </dev/tty
     [ "$ans" = "yes" ] || { echo "ABORT: not confirmed"; exit 1; }
     aws lambda delete-event-source-mapping --region "$REGION" --uuid "$uuid"
   done
   EOF
   ```

Undo: nothing to undo in this step. If a check fails after step 2 there is no stack to go back to; fix forward. Record
the outputs in the ticket.

## 4. First deploy with draft-deploy (the onboarding) (MUTATES)

What happens (SPEC, step 0, case B): the onboarding first runs the stack checks (refuses if the stack exists or cannot
be checked), then creates the `STATE` row already reserved, then takes the photo of what is in AWS as
`observed-op-0.json`, makes sure every function has a published version and the `live` alias pointing at it (creating
them over the code that already runs if missing; for platform-test they exist, see 3.3), and closes with
`generation 1`, baseline 1 (a content-addressed object, `baselines/<service>/<stage>/1-<sha256>.json`, whose exact key and hash are the
`baselineRef` and `baselineSha256` that `STATE` holds) and an `OP#op-0` of kind `ONBOARD`, status `ADOPTED`. Then the normal deploy continues.

Permissions: the identity running the onboarding needs `cloudformation:DescribeStacks`, `lambda:GetFunction` and
`lambda:ListTags`. Without `lambda:ListTags` the second check cannot see the function tags and refuses (fail closed)
instead of passing.

Prerequisites: steps 1 to 3 done (including 3.7 if 0.6 found a mapping on the unqualified function), with the decision of 0.6 applied in `service.pkl`; `deploy.yml` of the service says
`type: draft-deploy` and `recovery: { dev: true }` (PILOT-2); the service is frozen.

Before: confirm there is no state yet (READ). The partition key is the full form from `docs/recovery/CONTRACTS.md`,
`SERVICE#<acct>#<region>#<service>#<stage>`:

```bash
aws dynamodb query --region "$REGION" --table-name "$STATE_TABLE" \
  --key-condition-expression 'PK = :pk' \
  --expression-attribute-values "{\":pk\":{\"S\":\"SERVICE#$ACCOUNT_ID#$REGION#$SERVICE#$STAGE\"}}" \
  --select COUNT
```

Expected: `Count: 0`. A non-zero count means the service was already onboarded or an onboarding was interrupted: do not
run the first deploy; use `draft-deploy status` and the recover commands (see the emergency runbook).

Run (**MUTATES**, from the CI job `deploy.yml` of backend-ci with the draft-deploy preset). The recoverable mode runs in CI: it refuses before
reserving anything (nothing is written) unless `GITHUB_RUN_ID`, `GITHUB_RUN_ATTEMPT` and `GITHUB_SHA` are set; `GITHUB_SHA` must be a commit SHA of 40
lowercase hex characters (64 for a SHA-256 repository). That SHA is recorded as `releaseSha` in the `OP#op-0` and in every later operation of the service. This is the command `scripts/bash/draft_deploy.sh` runs, with the recovery flags
(persistent root flags, or `DRAFT_DEPLOY_STATE_TABLE` and `DRAFT_DEPLOY_PACKAGE_BUCKET`; both or none):

```bash
draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --source CI \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
```

Run it from a laptop (dev only) when the migration is done by hand. The recoverable mode only needs these variables to
exist, so set the same ones as for any local dev deploy (`runbook-pilot-laptop.md`, section 0): `GITHUB_SHA` is the head commit
of the checkout that holds the service config (`git rev-parse HEAD`), `GITHUB_RUN_ID` is the id of a real completed run of the
repository (`gh run list --repo "$GITHUB_REPOSITORY" --status completed --limit 40`), `GITHUB_RUN_ATTEMPT=1`,
`GITHUB_REPOSITORY` is the repository of the service config, and `GITHUB_ACTOR` and `GITHUB_TOKEN` come from `gh`. Use `--source CI`
as above. Do not invent values: a made-up run id cannot be told from a real one when somebody reads the ledger later.

#### The service already has a ledger and it is EXITED: `--reonboard`

A service that was in draft-deploy and left it (`draft-deploy exit`, see `runbook-exit.md`) keeps its `STATE` row, with
`exited: true`. `status` prints `Availability: EXITED`, and a plain `deploy` is refused. Migrating it again is a re-onboarding:

```bash
draft-deploy deploy --reonboard --service-name "$SERVICE" --stage "$STAGE" --source CI \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
```

Before it, read the row (READ): `exited` is true, there is no reservation and the last operation is the `EXIT` one. The Serverless
stack must be gone (step 2), exactly as for a first onboarding: the same checks run. The photo of what AWS holds now becomes
the new baseline, at generation `exitedGeneration + 1`, one `ONBOARD` operation is written (linked to the `EXIT` one) and
`exited` is cleared. Because the row already exists, the "expected `Count: 0`" check above does not apply to this case. The
history stays. If the process dies in the middle, the service stays `BUSY` and exited, and after the reservation (5 minutes) the same
command takes it again and finishes.

Verify (READ). Run `draft-deploy status --help` and use the flags it prints, and verify in AWS:

```bash
aws lambda get-alias --region "$REGION" --function-name <function> --name live --query '[Name,FunctionVersion]' --output text
```

Expected: `live  <version>`, a version that exists in `list-versions-by-function`. And in DynamoDB, the `STATE` item of
the PK above exists, with `generation` at least `1`, a `baselineRef` (the exact key `baselines/<service>/<stage>/1-<sha256>.json`; take the key from
there, never build it from the generation) and a `baselineSha256` equal to the `<sha256>` in that key, and an `OP#op-0` of kind `ONBOARD`, status
`ADOPTED`.

Failure handling:

- Error `serverless cloudformation stack still exists ...`: the stack is still there; go back to step 2. Nothing was
  written (the check runs before the STATE row).
- Error `cannot verify that the serverless cloudformation stack is gone`: the check could not ask CloudFormation (read
  the wrapped cause: AccessDenied means the role needs `cloudformation:DescribeStacks`; throttling or timeout: retry).
  Nothing was written. Do not bypass it.
- `role ... exists but is not managed by ...`, or any collision with a retained resource: you skipped or got wrong the
  decision of 0.6. Fix `service.pkl` (or the resource) and run again; the stack is gone, so there is no going back.
- The deploy fails after the onboarding wrote state: do not delete rows by hand. Use `status`, then the recover
  commands (`resume`, `rollback`) as the emergency runbook says. `resume` only runs from the commit (`GITHUB_SHA`) that created the operation; `status`
  shows it as `Release SHA`. A failed first deploy is rolled back
  to baseline 1, the photo of what Serverless left (the baseline that `STATE.baselineRef` names, not a fixed file name).
- Undo: rollback (step 5) returns to baseline 1. The stack is not coming back; that is expected.

## 5. Test rollback (MUTATES)

`rollback` and `status` have their own flags: use `draft-deploy rollback --help` and `draft-deploy status --help`, do not invent flags. A rollback
goes back to the baseline that `STATE` references (`baselineRef` + `baselineSha256`). After the aliases are back it invokes each restored function with its
healthcheck: if one fails the operation still ends `ROLLED_BACK` but the exit code is **6** (`--skip-healthcheck` turns the check off). The other exit
codes are in the emergency runbook, section 12.

Goal: prove, on the migrated service, that a rollback goes back to a known good state, before anyone depends on it.
Do it in dev, once, with the service still frozen.

1. Make a small, harmless second deploy so there is something to roll back from (for example a changed env var
   value or a log level). Deploy it as in step 4 (**MUTATES**), and note the version of each function before and
   after:

   ```bash
   aws lambda get-alias --region "$REGION" --function-name <function> --name live --query FunctionVersion --output text
   ```

2. Roll back (**MUTATES**): `draft-deploy rollback <flags from --help>`.

3. Verify (READ): `draft-deploy status <flags from --help>` and the same `get-alias` as above.

   Expected: the last operation `ROLLED_BACK`, availability `AVAILABLE`, and each `live` alias back on the version it
   had before step 1's second deploy; the configuration (env vars, memory, timeout) equal to that version's. If
   `status` and AWS disagree, that is a bug: stop and report it with both outputs.

Failure handling: if the rollback ends `BLOCKED`, `status` prints the reason and the suggested command; do not edit the
state table by hand. Undo: a new normal deploy puts the service forward again.

## Done: the migration is finished when

All of these hold (and are written in the ticket with the command outputs):

1. `describe-stacks --stack-name "$STACK"` fails with `ValidationError ... does not exist` in the right region.
2. Every Lambda, role, queue, mapping and API from the inventory still exists (step 3).
3. The `STATE` item exists with `generation >= 1`, a baseline, and `OP#op-0` `ONBOARD` (and `draft-deploy status` says
   `AVAILABLE`).
4. Every function has the `live` alias on an existing version, and triggers point at the alias.
5. The test rollback in dev ended `ROLLED_BACK` and AWS matches `status`.
6. Nobody deploys the service with Serverless or the console from now on (CH-09.4); the Serverless pipeline for it is
   removed or skipped.
7. The region and the account id (`$REGION`, `$ACCOUNT_ID`) are recorded in the ticket.

## Names that draft-deploy and Serverless give differently

A resource that both tools manage under different names would be created a second time by the first deploy and the old
one would keep working next to it. For a rule that means every event is delivered twice. This section lists each one,
what happens on the migration and what happens on the way back (`runbook-exit.md`, level 3). Check it with `plan`
(read only) before the first deploy: it prints every rule, target and permission as `CREATE`, `DELETE` or `UNCHANGED`.

| Resource | Serverless | draft-deploy | On the migration | On the way back |
| --- | --- | --- | --- | --- |
| EventBridge rule | The name the service config gives it. `usertracking` in dev: `usertracking-dev-track-event-rule-1` on the custom bus `user-tracking-dev`. | `<function>-eb-<name>`, or the event's `ruleName` when set. | With `ruleName` equal to the live name the rule is updated in place (pattern, bus, state). Without it `plan` shows `CREATE <function>-eb-<name>` and a warning `event-rule-unmanaged` for the Serverless rule, which keeps firing. | The IMPORT change set takes the rule by its name. A rule that draft-deploy built (`-eb-`) is not in the Serverless template and stays live: delete it in the cleanup step. |
| Schedule rule | A name CloudFormation generates: `<stack>-<Function>EventsRuleSche...-<random>`. `players-v2` in dev: `players-v2-dev-TriggersyncteamplayersEventsRuleSche-YBgZwsOWJRE4`. | `<function>-schedule-<name>`, or the event's `ruleName` when set. | The random name cannot be built from the service config: copy it from the live rule (`aws events list-rules --name-prefix <stack>-`) into `ruleName`. Without it `plan` shows a second schedule `CREATE` and the job would run twice. | As the EventBridge rule: a built `-schedule-` rule stays live after the way back. |
| Rule target id | Its own id: `usertracking-dev-track-event-rule-1-target` (`usertracking`), `<function>Schedule` (`players-v2`). | `<rule>-target`, only when the rule has no target that points at the function alias. | A target that already points at `<function>:<alias>` keeps its id and is updated (its input for a schedule). Another target of the same function (the unqualified function, a second alias target) is removed after the alias target is in place. A target that points elsewhere is not touched. The rule never has two targets for the same function. | The IMPORT change set takes the target with the rule. |
| Rule permission (Lambda policy) | A statement with a generated Sid (`...LambdaPermissionEventsRule...-<random>`, for `usertracking`: `usertracking-dev-TrackDasheventEventBridgeLambdaPermission1-XhiDeV4M5LEy`). It is on the alias `live` in the live accounts, with the rule ARN as source. | `eb-<rule>` on the alias. | When a statement already lets `events.amazonaws.com` invoke the alias from that rule ARN (any Sid, `ArnLike` or `ArnEquals`), nothing is added. Otherwise `eb-<rule>` is added. | An `eb-<rule>` statement that draft-deploy added stays in the policy: remove it in the cleanup step. |
| HTTP API integration | One per function, shared by its routes. | One per route (the OpenAPI import creates it). | Seen on `platform-test`: after the first deploy the API has more integrations than Serverless had. Not verified again in DEV-954. | The extra integrations stay live and unmanaged; `exit-to-serverless.sh` resolves the integration of each function and `cleanup` removes the rest. |
| HTTP API permission | `<function>-...LambdaPermissionHttpApi-<random>`. | `draft-deploy-httpapi-<apiId>`. | `plan` compares the meaning of the statement (principal, source, alias), not the Sid, and shows `UNCHANGED HTTP permission` when one already allows the API. When none does, draft-deploy adds its own. | Two statements per function stay; `cleanup` removes the draft-deploy one. |
| SQS event source mapping | No name: matched by function and queue. | No name: matched by function and queue. | Updated in place (batch size, window, `functionResponseTypes`, concurrency). D9 of DEV-910 checks it in prod before the first deploy. | Updated in place; the IMPORT change set takes it. |

The "way back" column says what each tool leaves behind; the rule, target and permission cases were not rehearsed on the way
back (the rehearsal of DEV-905 covers `platform-test`). The HTTP rows come from the `platform-test` pilot and the code (`internal/httpapi`); they were not run again for this
change. The rule, target and permission rows were read from `usertracking` and `players-v2` in dev (read only) and are
covered by unit tests of the deployer, the plan and the recoverable `SYNC_TRIGGERS` step.

### `ruleName`: adopt the rule Serverless created

An `eventBridge` or `schedule` event takes an optional `ruleName` next to `name`. It is the FULL rule name and replaces
the built one. The converter writes the name of the live Serverless rule; a schedule needs the name read from the live
rule because Serverless did not choose it.

```bash
# The rules that send events to a function (read only). Bus: omit --event-bus-name for the default bus.
aws events list-rules --name-prefix "<stack>-" --query 'Rules[].[Name,ScheduleExpression,State]' --output text
aws events list-rules --event-bus-name "<bus>" --name-prefix "<service>-<stage>-<function>-" --query 'Rules[].Name' --output text
aws events list-targets-by-rule --rule "<rule>" [--event-bus-name "<bus>"] --query 'Targets[].[Id,Arn]' --output text
aws lambda get-policy --function-name "<function>" --qualifier live --query Policy --output text
```

What the first deploy does with an adopted rule, in this order: `PutRule` updates the rule in place; the target that
already points at the alias is kept with its id; a second target of the same function is removed; the permission is
added only when no statement already allows the rule. Changing `ruleName` changes the `eventsDigest` of the
`SYNC_TRIGGERS` step and the package hash, so a rename is a different release.

Which rules draft-deploy removes (no new flag; `--allow-iam-removal` is only about IAM):

- A rule that is declared is never stale, whether its name is built or explicit.
- A rule is deleted only when it has the `eb-<rule>` statement draft-deploy adds AND its name has the shape draft-deploy
  builds (`<function>-eb-...` or `<function>-schedule-...`).
- A rule that was adopted (a Serverless name, an explicit `ruleName`) is never deleted by draft-deploy, even when the
  config stops declaring it. `plan` reports it as `event-rule-unmanaged` and leaves it. To stop it, delete it by hand
  (`aws events remove-targets` then `aws events delete-rule`) after the config no longer lists it.
- Renaming a rule in the config (adopted to built, or the reverse) leaves the old rule running next to the new one: the
  same rule must be deleted by hand in the same release.

### The guard against a second schedule

`plan` and `deploy` refuse a service when a function still has a live schedule rule that Serverless created and no
`schedule` event of that function declares it with its `ruleName`. Without it the job would run twice: the rule
draft-deploy builds (`<function>-schedule-<name>`) next to the Serverless one.

- **Which rules.** Every rule on the default bus whose name starts with `<service>-<stage>-<Function>EventsRuleSchedule`
  (the function key with its first letter in upper case, `-` as `Dash` and `_` as `Underscore`, cut at 51 characters
  like CloudFormation cuts the name) AND that has a target pointing at the function or one of its aliases. A rule with
  the prefix that targets another function, or the same prefix in another service, is ignored.
- **What is required.** Each of those rules must be the `ruleName` of some `schedule` event of that function. Two
  schedules of one function can share the same cut prefix: declaring one of them does not cover the other.
- **What happens.** `plan` reports a read error (exit 1); `deploy` fails before any write (before the HTTP API
  preflight, the IAM role ensure and any function deploy), in the classic and in the recoverable mode. The message
  lists ALL the undeclared rules and says to declare each with `ruleName`.
- **A read that fails fails the check**: nothing is assumed about a rule that could not be listed.
- **Reads it needs**: `events:ListRules` and `events:ListTargetsByRule` on the default bus, one `ListRules` per service
  (prefix `<service>-<stage>-`) and one `ListTargetsByRule` per candidate rule.
- The deletion rules above still apply: a rule declared with `ruleName` is never deleted, and an adopted one is never
  deleted even when the config stops declaring it.

### Check on `usertracking` in dev (read only, DEV-954)

`plan` of `usertracking` in dev with `ruleName = "usertracking-dev-track-event-rule-1"` on the `eventBridge` event, run
with the read-only role of the `dev954-readonly` session:

```text
UNCHANGED EventBridge rule usertracking-dev-track-event-rule-1
UNCHANGED EventBridge target usertracking-dev-track-event-rule-1 -> usertracking-dev-track-event:live
UNCHANGED Lambda permission (EventBridge) usertracking-dev-track-event:live <- usertracking-dev-track-event-rule-1
```

No `CREATE` or `DELETE` of a rule, a target or a permission, and no change to the SQS mapping. The remaining
differences were the Lambda `environment` entries (the read-only role cannot read the values, so they print as absent).
Without `ruleName` the same plan prints `CREATE` for the rule, target and permission of `usertracking-dev-track-event-eb-1`
and the warning `event-rule-unmanaged` for the Serverless rule.

### Layers that Serverless built: read the version and pin it

Serverless builds some layers itself, for example the collector config layer `<service>-<stage>-otel-collector-config`, from the
service's `config/otel-layer` directory. draft-deploy does not build or publish it: the `service.pkl` names it by ARN, with a
version number. The number is per account, so it is different in dev and in prod, and it has to be fixed by hand before the
first deploy. A stage with no number fails to evaluate.

What to read (read only), once per stage and right before the migration, because a later Serverless deploy publishes a new
version:

```bash
# The latest published version of the layer: the first row. It must be the one the live functions use.
aws lambda list-layer-versions --region "$REGION" --layer-name "$SERVICE-$STAGE-otel-collector-config" \
  --max-items 3 --query 'LayerVersions[].[Version,CreatedDate]' --output text
aws lambda get-function-configuration --region "$REGION" --function-name "<function>:live" --query 'Layers[].Arn' --output text
```

What to fix: put that number in the stage entry of `otelConfigLayerVersions` in `service.pkl`, with a comment that says where
it came from. Then run `plan`: the `Lambda layers` check must not report a difference. If the live functions use an older
version than the latest one, pin the one they use and decide on purpose whether to move to the new one in a later release.

## Notes and assumptions

- The agent that wrote this runbook did not run any command in it. Commands and expected outputs come from the SPEC,
  the plan, the AWS CLI documentation and the current draft-deploy flags (`--service-name`, `--stage`, `--source`,
  `--state-table`, `--package-bucket`, `--dry-run`, `--profile`; `plan` has `--json`).
- `AWS_PROFILE=draftea-dev` is an assumed name: confirm it.
- The state row key format is in `docs/recovery/CONTRACTS.md`.
- prod: repeat the whole runbook with `AWS_PROFILE`, the prod region, `STAGE=prod` and `PKG_BUCKET` of prod, with
  approval; do not start prod before dev ended with the criterion above.
