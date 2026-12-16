# Runbook: exit plan for recoverable deploys (three levels)

Audience: the person who has to back out of draft-deploy, or out of its recoverable mode, for ANY service. Every command is
typed by a human. Nothing here is run by an agent or by CI on its own.

Legend: **READ** = reads only. **MUTATES** = changes AWS, DynamoDB or the service.

Sources: `internal/actions/deploy/deploy.go` (the opt-in), `internal/recovery/regression/doc.go`,
`internal/recovery/planner/drift.go` (what drift is), `docs/recovery/runbook-serverless-onboarding.md` (the migration this
undoes), `docs/recovery/exit-to-serverless.sh` (the level 3 script) and the AWS CloudFormation import documentation (links in
level 3). Level 3 was written from the code and the AWS documentation and **rehearsed against AWS in dev on 2026-12-02**, with
`usertracking` instead of `platform-test` because it also covers an EventBridge rule (DEV-905). The rehearsal found three bugs of the
script that only showed against real AWS, fixed in draft-deploy #85; its results are in sections 4.4 and 4.7.

## 1. Which level to use

| Symptom | Level | Cost | Reversible |
|---|---|---|---|
| A bug in the draft-deploy CLI itself (a release regressed something) | 1: pin the previous CLI version (a `revert` command is planned in DEV-943) | none for the service | yes, bump the pin back |
| The recoverable mode misbehaves for one service (ledger stuck, baseline unreadable, DynamoDB or S3 problems, a lease nobody can take), but the plain deploy works | 2: turn recovery off for that service (`deploy.disable_recovery: true`) | the service loses resume, rollback, adopt and the ledger until it is turned on again | yes (re-enable, then `adopt` the drift, see 3.2) |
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
- **CI:** add `disable_recovery: true` to the service's `deploy.yml` (backend-ci #91) and merge it:

  ```yaml
  deploy:
    type: draft-deploy
    disable_recovery: true
  ```

  When to use it: the recoverable mode is what is broken for this one service (ledger stuck, baseline unreadable, DynamoDB or S3
  problems, a lease nobody can take) and the plain deploy works. Not for a BLOCKED service (use `status`, `resume`, `rollback`,
  `adopt` first). It is per service and applies to every stage of it; the other services keep recovery. It must be a real YAML
  boolean (anything else is an error). Remove it as soon as the cause is fixed.

  What the deploy script does with it: it passes none of `--request-id`, `--state-table`, `--package-bucket` and
  `--parallel-deploys`, and it unsets `DRAFT_DEPLOY_STATE_TABLE`, `DRAFT_DEPLOY_PACKAGE_BUCKET`, `DRAFT_DEPLOY_REQUEST_ID` and
  `DRAFT_DEPLOY_PARALLEL_DEPLOYS` when the caller set them (the CLI fails hard when only some of them are present).

  How to check it took effect (READ), on the first deploy after the merge:

  1. The job log of the deploy step has `deploying <service> to <stage>` and NO line `recovery enabled: request id ...`, and the
     CLI command line carries none of the four flags above.
  2. The ledger did not move: `draft-deploy status` (command in 3.2 step 1) shows the same generation, reservation and operation
     as before the deploy, and the deploy produced no recovery notice in Slack.
  3. The alias check in "Verify" below passes.

  How to turn it back on: delete the key (or set it to `false`), merge, and let the next deploy run. It will BLOCK with reason
  `DRIFT` (exit 2) because AWS moved while recovery was off; take what AWS holds as the new starting point with `adopt` (see "Turning
  it on again" below), then deploy normally.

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

#### Limitation: the role and the queue have no owner while the service is on draft-deploy

The Serverless config of a migrated service is generated from its PKL in the api repo (`mage sls:generate <service>`, DEV-946),
except for the resources the PKL only references. The IAM role (`PlatformTestLambdaRole-<stage>`) and the SQS queue
(`platform-test-trace-consumer-<stage>`) stay defined by hand in `services/<service>/config/sls/resources.yml`, which the
generated `serverless.generated.yml` includes as is.

While the service is deployed by draft-deploy those two resources have no owner: the Serverless stack is gone (they are retained,
with no stack) and draft-deploy only references them by ARN. A change to the role policy or to the queue (retention, redrive,
a new queue) therefore needs a manual step, and the Serverless way back only recreates what `resources.yml` says. Before going
back, compare `resources.yml` with the live role and queue and fix whichever is stale. For MVP 2, Terraform owns both.

### 4.4 Recommendation

- **Production service with traffic: way A, import**, with `exit-to-serverless.sh`. Recreate (way B) deletes the functions and the
  API id and drops queued messages, which is not acceptable with traffic.
- **dev and test services (`platform-test`): either**. Import is what gets rehearsed, because it is the only way out that
  keeps a production service alive. Recreate (4.9) is the fallback when an import stops on one of the stop conditions (4.8).
- Rehearsal (`usertracking`, dev, 2026-12-02): way A worked end to end, back and forth in one session. Measured freeze window 718 s, of which
  about 4 minutes went into three bugs of the script (fixed, see H7 in 4.7). No traffic interruption: 271 test events, 0 lost (H6). The
  recommendation stays: way A for a service with traffic.

### 4.5 Way A with the script: `docs/recovery/exit-to-serverless.sh`

It is insurance for ONE service run by ONE person, not a product: no reusable workflow, no generic template cutting. It needs
`aws`, `jq` and bash (3.2 is enough). It never runs by itself. Defaults: profile and region from `AWS_PROFILE` and `AWS_REGION`,
stage `dev`. Any other stage needs `--allow-stage <stage>`; a prod stage ALSO needs `EXIT_ALLOW_PROD=1`, and the prod account is
refused the same way. Every mutating command prints what it will do and refuses (exit 2) without `--yes`.
Everything goes in a work directory (`--dir`, default `./exit-<service>-<stage>`): inventory, raw answers, templates, change set,
timings. Keep the report and the timings as evidence. **The work dir holds resolved values** (see "Secrets" below): run `scrub`
when the rehearsal is over.

```bash
export AWS_PROFILE=draftea-dev AWS_REGION=us-east-2 SERVICE=platform-test STAGE=dev
X=docs/recovery/exit-to-serverless.sh

$X freeze-start --service $SERVICE                    # the service is frozen NOW (CI frozen, nobody deploys it)
$X inventory --service $SERVICE                       # READ: inventory.json + raw answers
#   by hand, in the api repo at the deployed commit:  sls package --stage dev   (needs SSM; see 4.7, step H1)
$X template  --service $SERVICE --sls-template services/$SERVICE/.serverless/cloudformation-template-update-stack.json
#   read template-report.txt completely (4.7, step H2) before going on: 'Resolved by rule', 'Left live and unmanaged', 'NOT imported'
$X changeset --service $SERVICE --yes                 # creates the IMPORT change set and FAILS unless every change is Import
$X execute   --service $SERVICE --yes                 # the import; waits for IMPORT_COMPLETE
$X drift     --service $SERVICE                       # what the first sls deploy will change
$X verify    --service $SERVICE --url "$SERVICE_URL"  # stack, resources, aliases, one healthy request
#   by hand: first sls deploy (4.7, step H4), then verify again
$X freeze-end --service $SERVICE                      # first healthy request after import AND first sls deploy: prints the freeze window
$X cleanup   --service $SERVICE                       # READ + prints the plan; refuses without the two confirmations below
$X cleanup   --service $SERVICE --yes --confirm cleanup-$SERVICE-$STAGE   # deletes the unused draft-deploy leftovers
$X close-ledger --service $SERVICE --state-table $STATE_TABLE --package-bucket $PACKAGE_BUCKET --yes   # marks the service as exited in the ledger (draft-deploy exit)
$X scrub     --service $SERVICE --yes                 # deletes every file of the work dir that can hold resolved values
```

What each command does:

| Command | Touches AWS | What it does |
|---|---|---|
| `inventory` | read only | Lists the functions (`<service>-<stage>-*`), their `live` aliases and versions, permissions (function and alias policies), event source mappings, invoke configs, the EventBridge rules that target a function or an alias (see "EventBridge rules" below), layers, roles, queues, the HTTP API with stages, integrations and routes, log groups, and the retained Serverless deployment bucket. Writes `inventory.json`. Needs `events:ListEventBuses`, `events:ListRuleNamesByTarget`, `events:DescribeRule` and `events:ListTargetsByRule` next to the Lambda, SQS, API Gateway, Logs and S3 reads. |
| `template` | no | Takes the `sls package` template for the SAME commit and stage and keeps only the resources that are importable AND exist in the inventory. Adds `DeletionPolicy: Retain`, replaces the Alias `FunctionVersion` reference by the live literal version, drops `AWS::Lambda::Version`, drops `DependsOn` and Outputs that point at dropped resources. Resolves by rule the two ambiguities draft-deploy creates (integrations and permissions, see "What draft-deploy leaves behind"). Matches each `AWS::Events::Rule` to a live rule (see "EventBridge rules"). Writes `import-template.json`, `resources-to-import.json` (identifiers from the inventory), `imported-rules.json` (the rules `verify` reads) and `template-report.txt` (sections: To import, Resolved by rule, NOT imported, Dropped, Left live and unmanaged, Live resources with NO template resource, Dangling references). Never prints the template. Fails on a dangling reference; `--strict` also fails on an importable resource it could not match (an ambiguous one among them). |
| `changeset` | creates a stack in `REVIEW_IN_PROGRESS` and an IMPORT change set | First checks (READ) that the identifier keys in `resources-to-import.json` are the ones `get-template-summary` expects (for `AWS::Events::Rule` the keys are first cut down to the ones the summary returns, see "EventBridge rules"). Refuses if the stack already exists. After creating the change set it describes it and FAILS if any change is not `Import`, if there are none, or if their number differs from `resources-to-import.json`. Templates over 51200 bytes go through `--template-bucket`. |
| `execute` | the import itself | Describes the change set again, refuses if it is not all `Import`, executes it and waits for `IMPORT_COMPLETE`. |
| `drift` | starts a drift detection (no resource change) | Prints every resource that is not `IN_SYNC`. Event source mappings have no drift detection: compare them by hand. |
| `verify` | read only | Stack status, every imported logical id present, `live` aliases exist (prints the version then and now), each imported EventBridge rule (state `ENABLED`, exactly one target, the function alias it had, exactly one permission statement for that rule on the alias; it prints the counts), optional `--url` answers 2xx. Exit 1 on any failure. |
| `cleanup` | DELETES (after the first sls deploy) | Needs the stack in `UPDATE_COMPLETE`. Reads the API, routes, integrations and function policies again from AWS (not from the old inventory) and prints exactly what it will delete and what it keeps, with the reason. Deletes only: an integration that no route references and whose function has another integration that a route does reference (`aws apigatewayv2 delete-integration`); a statement whose sid starts with `draft-deploy-` when a Serverless statement covers the same function, alias, principal and API (`aws lambda remove-permission --qualifier`); a statement `eb-<rule>` of the `events.amazonaws.com` principal when a Serverless statement covers the same function, alias and rule ARN. It never deletes a rule or a target. A service without an HTTP API (usertracking) works: the integration part is empty. Reads the routes once more right before deleting and stops if a planned integration is referenced now; it also reads the policy of each function alias again and stops if an `eb-` statement or its Serverless twin is not there for the same rule. Needs `--yes` AND `--confirm cleanup-<service>-<stage>` (a typo or a copied command deletes nothing). Dev only: other stages need `--allow-stage`, prod also `EXIT_ALLOW_PROD=1`, and the prod account is refused like in the other commands. Every deletion is a phase in the timings. |
| `close-ledger` | writes the draft-deploy ledger | Runs `draft-deploy exit` for the service (binary from `DRAFT_DEPLOY_BIN` or `PATH`; table and bucket from `--state-table`/`--package-bucket` or `DRAFT_DEPLOY_STATE_TABLE`/`DRAFT_DEPLOY_PACKAGE_BUCKET`). Needs `--yes`, a dev stage, the stack in `UPDATE_COMPLETE` or `IMPORT_COMPLETE`, and the account guard. Run it last, after `cleanup` and before `scrub`. From then on draft-deploy refuses the service until `deploy --reonboard` (4.10). |
| `scrub` | no (local files) | Needs `--yes`. Deletes from the work dir `import-template*.json`, `*.from-script.json`, `cloudformation-template*.json` (any depth), `serverless-state.json` and `template-result.json`, and rewrites `raw/functions.json` with every environment value replaced by `<redacted>`. If the import template was uploaded with `--template-bucket`, it prints the S3 object to delete by hand. |
| `freeze-start`, `freeze-end`, `timings` | no | Markers and the table of phase durations. The freeze window is `freeze-start` to `freeze-end` (`cut-start` and `cut-end` are the old names, still accepted). Every command also prints the table at its end. |

#### What draft-deploy leaves behind (and the rule)

draft-deploy creates ONE API Gateway integration PER ROUTE and its own Lambda permission statements
(`draft-deploy-httpapi-<api id>`, source `<api>/*/*`). Serverless creates ONE integration per function, shared by its routes, and
a statement `<service>-<stage>-<Function>LambdaPermissionHttpApi-<random>` (source `<api>/*`). So the same function has several live
integrations and two statements, and a plain match is ambiguous. `template` resolves exactly these two cases by rule and reports
every choice under "Resolved by rule":

- **Integration.** When several live integrations point at the same function and alias, the one imported is the integration
  targeted by the route that sorts first by `RouteKey` (plain string order), ties broken by the lowest integration id. An
  integration no route uses sorts last. The choice does not depend on the order of the inventory. The template's Integration gets
  that id; the template's routes keep their `Target` reference to it, so the first `sls deploy` points every route of the function
  at the imported integration.
- **Permission.** Statements whose sid starts with `draft-deploy-` are never imported. If exactly one other statement matches the
  function, alias and principal, that one is imported (identifier `FunctionName: <function>:<alias>`, `Id: <sid>`). Two or more
  stay ambiguous: they are reported and not imported, like every other ambiguous resource.

Nothing else is resolved: any other ambiguity (two roles with the same name, two functions with the same name, ...) is reported as
"ambiguous" and, when something points at it, `template` stops with the dangling reference error.

What is not imported stays live and unmanaged: the draft-deploy integrations that lost, the `draft-deploy-` statements, and
functions that have no resource in the template (see "Left live and unmanaged" in the report). Until `cleanup` runs, the
draft-deploy statements keep working next to the Serverless ones and the unused integrations are harmless. `cleanup` is the last
step, after the first `sls deploy` and a `verify`; it removes only what is provably unused (see the table).

#### EventBridge rules (`AWS::Events::Rule`)

A Serverless `eventBridge` or `schedule` event creates an `AWS::Events::Rule` (its targets are inline: nothing separate to import) and
an `AWS::Lambda::Permission` for the principal `events.amazonaws.com`. draft-deploy may have added its own rule (name with `-eb-` or
`-schedule-`) and its own statement `eb-<rule>`. The script treats them like this:

- **Inventory.** It lists every event bus (`list-event-buses`: default, custom, partner) and in each one asks
  `list-rule-names-by-target` for every function ARN and every alias ARN of the service, then `describe-rule` and
  `list-targets-by-rule` for each rule found. Chosen over reading the bus names from the Serverless template because `inventory` runs
  before `sls package`, it needs no template, and a bus the template does not name is found too. The cost is
  buses x (functions + aliases) read calls, a handful. A target's `Input` is kept in `inventory.json`: it is not a secret by itself,
  but read it before sharing the file. Rules are in `eventRules` (name, bus, ARN, state, pattern, schedule, targets).
- **Rule with a `Name`** (Serverless: `<function>-rule-<N>`): matched by `Name`, and by event bus when the template says which one
  (a literal name or ARN, or an `Fn::Sub` ending in the name; the default bus when `EventBusName` is absent; a `Ref` or an import
  does not filter by bus). The same name on two buses with an unknown bus is ambiguous.
- **Rule without a `Name`** (Serverless schedule rules; CloudFormation generates the name): matched by bus + `ScheduleExpression` +
  `EventPattern` (compared as JSON) + every `function:alias` its targets point to. More than one candidate is ambiguous.
  Ambiguous means not imported and reported; if something imported points at the rule (the permission with `Fn::GetAtt`), `template`
  stops with the dangling reference error, like for every other type.
- **Imported as** `DeletionPolicy: Retain`, properties and inline targets as `sls package` produced them. Identifier `{Arn, RuleName}`.
- **Permission of a rule.** Matched by function, qualifier (the alias `live`) and principal, like the HTTP API ones. With several
  `events.amazonaws.com` statements on one function and alias (one per rule) the rule in the SourceArn picks the statement (a rule
  name in the template, or the live rule a name-less rule matched). Statements `eb-*` and `draft-deploy-*` are never imported when
  another one exists (the Serverless sid is imported, the `eb-` one is left live and unmanaged and reported). If exactly one statement
  exists, it is imported whatever its sid (an `eb-` one too). Several non-draft statements for the same rule stay ambiguous.
- **Report.** An unmatched live rule named like a draft-deploy rule (`-eb-`, `-schedule-`) that targets the same function and alias as
  an imported rule is listed under "Left live and unmanaged". `cleanup` never deletes a rule: remove it by hand once the Serverless
  one is verified.

**Verified in the rehearsal (2026-12-02):** the identifier of `AWS::Events::Rule` takes `Arn` OR `RuleName`, not both, and the import
accepted a rule on a custom event bus and the events permission with `FunctionName: <function>:<alias>`, `Id: <sid>` as written (H7 in 4.7).
`changeset` asks `get-template-summary` which keys it expects and cuts `{Arn, RuleName}` down to them (`Arn`, `RuleName`, `Name`,
`EventBusName`, filled from the rule ARN); a key it cannot fill (for example `Id`) is reported as an identifier mismatch and nothing is created.

Not imported, and not part of the stack: custom event buses, and the destination queue of an `AWS::Lambda::EventInvokeConfig`
(usertracking: `UserTrackingDead-dev`; the invoke config itself is imported). They keep existing; the template refers to them by ARN.
A rule on a bus the template builds as its own `AWS::Events::EventBus` resource is not covered: that type is not imported.

#### Secrets

The work dir can hold resolved values. `inventory` redacts every function environment variable value (`<redacted>`) in
`raw/functions.json` as it writes it, so the inventory and the raw answers never hold one. `template` cannot: the import template
keeps the properties as `sls package` produced them, including `Environment.Variables` with their resolved values (for example
a Datadog key), because the resource description is what CloudFormation compares. The script does not print it and does not trim it
(trimming properties would change what the import validates; not done). `template` and `execute` end with a reminder; `scrub`
deletes every such file. Do not copy a template or a package into a repository or a ticket. If you want fixtures from a real
run, replace every `Environment.Variables` value with `<redacted>` first.

Its tests (no AWS, a fake `aws` on PATH): `bash docs/recovery/tests/exit-to-serverless_test.sh`, fixtures in `docs/recovery/tests/fixtures`.

### 4.6 Which resources are imported

Per the AWS "resource type support" page all of these types are importable. "In the script" is what `template` does with them.

| Type | In the script | Identifier used | Note |
|---|---|---|---|
| `AWS::Lambda::Function` | imported | `FunctionName` | |
| `AWS::Lambda::Alias` | imported, `FunctionVersion` set to the live literal version | `AliasArn` | `serverless-plugin-lambda-deployments` points it at the new stack version on the first deploy |
| `AWS::Lambda::Version` | NOT imported, dropped | | its logical id carries the Serverless hash; the first `sls deploy` creates a new one |
| `AWS::Lambda::Permission` | imported (matched by function, qualifier and principal, also `events.amazonaws.com`; `draft-deploy-` and `eb-` statements excluded when another exists) | `FunctionName` (`<function>:<alias>`), `Id` (the statement id) | one Serverless statement is chosen by rule; two or more are reported as ambiguous and not imported |
| `AWS::Lambda::EventSourceMapping` | imported (matched by function, qualifier and queue) | `Id` (the UUID) | no drift detection. A mapping that targets the unqualified function is not matched: see 4.7, step H3 |
| `AWS::Lambda::EventInvokeConfig` | imported when the template has one | `FunctionName`, `Qualifier` | the destination queue (SQS) and the event bus are not in the stack and are not imported |
| `AWS::Events::Rule` | imported (matched by `Name` and bus, or by bus + schedule/pattern + target alias when it has no `Name`) | `Arn`, `RuleName` (cut down to what `get-template-summary` returns) | format verified in the rehearsal (`Arn` or `RuleName`, not both); targets are inline. The custom event bus itself is not imported |
| `AWS::Lambda::LayerVersion` | imported (the version the functions use) | `LayerVersionArn` | |
| `AWS::ApiGatewayV2::Api`, `Stage`, `Integration`, `Route` | imported (matched by name, stage name, target function and route key) | `ApiId`; plus `StageName`, `IntegrationId`, `RouteId` | several integrations for one function: one is chosen by rule (see "What draft-deploy leaves behind") |
| `AWS::IAM::Role` | imported | `RoleName` | |
| `AWS::SQS::Queue` | imported | `QueueUrl` | |
| `AWS::Logs::LogGroup` | imported when the template has one and it exists | `LogGroupName` | `platform-test` has none (`disableLogs`) |
| `AWS::S3::Bucket` | imported: the retained Serverless deployment bucket | `BucketName` | without it `sls deploy` cannot find its deployment bucket |
| `AWS::S3::BucketPolicy` and everything else | dropped | | importable but not drift-detectable; the first `sls deploy` adds it |

The identifier KEYS are in `jq_template` (`cands`) and are checked against `get-template-summary` by `changeset` before anything is
created. The VALUE format of the composite identifiers (Permission, EventInvokeConfig) and the identifier of `AWS::Events::Rule` were confirmed in the rehearsal (H7 in 4.7).

What the first Serverless deploy after the import will change, because it is not in the template (read the `drift` output and the
deploy change set): tags (draft-deploy sets them exactly), reserved and provisioned concurrency, async invoke config, the API
stage `autoDeploy` (draft-deploy makes it manual), the API definition, resources that were not imported (version, bucket policy,
log groups, anything reported as "NOT imported"), and versions published by draft-deploy that `serverless-prune-plugin` will clean
by its own rules.

### 4.7 What had to be done by hand

Automated, so no longer by hand: the choice of the integration and of the permission statement when draft-deploy left several
(rule in 4.5), the list of what stays live and unmanaged, the removal of the unused leftovers (`cleanup`, after the first deploy,
with its confirmation) and the deletion of the files that hold resolved values (`scrub`).

What remains manual: producing the Serverless template (H1); reading the report and deciding on every line under "NOT imported",
"Dropped" and "Live resources with NO template resource" (H2); the event source mapping that targets the unqualified function
(H3); the first `sls deploy` and reading its change set (H4); freezing and unfreezing the service (H5); judging the measured freeze window
and any traffic interruption (H6); recording what did not work (H7). Also by hand: deleting the S3 object of an uploaded template,
and running `scrub`. For a service with EventBridge rules: the custom event bus and the destination queue of the invoke config are not in
the stack, so they must exist and be left alone; a draft-deploy rule (`-eb-`, `-schedule-`) listed under "Left live and unmanaged" is
deleted by hand, after `verify` shows the Serverless rule ENABLED with its one target (`cleanup` never deletes a rule or a target).

These are the steps the script cannot do. Each one is written as a plan, with what happened in the rehearsal of 2026-12-02 (DEV-905).

- **H1. Produce the Serverless template.** In a clean checkout of the api commit that is deployed (the SAME commit and stage), with
  the service's `deploy.yml` hooks done (render the PKL app config and spread it into the `embed` folders), run
  `mage sls:generate <service>` (generates the Serverless config from the PKL, with `STAGE=<stage>`) and then
  `sls package --config serverless.generated.yml --stage <stage> --param=pklConfigUpload=disabled` (the param stops
  serverless-plugin-pkl from writing the app config to S3 while packaging). It needs SSM and the AWS credentials of the stage, so
  it is a decision for the owner, and it does not deploy. The output is `.serverless/cloudformation-template-update-stack.json`.
  Rehearsal (usertracking, dev, 2026-12-02): `mage sls:package usertracking generated` with a read-only role, 7 s of packaging plus the Go build (about a minute
  in all); 14 CloudFormation resources. No problems.
- **H2. Read the template report.** Check "Resolved by rule" (each choice is the one you expect) and, for every line under "NOT
  imported", "Dropped", and "Live resources with NO template resource", decide by hand and write the decision down. Anything that stays outside the stack must be something the first
  `sls deploy` can safely create or that you accept to leave alone. Rehearsal: 11 resources to import, none resolved by rule, Left live: the two shared layers (Datadog
  extension and the collector from another account) and the two log groups, all left as they are. Reading the report took a minute.
- **H3. Event source mappings.** If the retained mapping targets the unqualified function (no `:live`), the script does not match
  it, and the first deploy will create a second mapping on the alias: two consumers on one queue. Delete the old one by hand
  right before the first deploy (`aws lambda delete-event-source-mapping --uuid ...`), as the onboarding runbook does in
  reverse. Rehearsal: the mapping targeted `:live`, nothing to do.
- **H4. The first `sls deploy`.** By hand, with `--config serverless.generated.yml` and WITHOUT `pklConfigUpload=disabled` (a real deploy must upload the app config), on a branch with no code change, reading its change set before it executes. Expect the
  items listed in 4.6; stop on any replacement of a Lambda or of the API. Rehearsal: `mage sls:deploy usertracking deploy-usertracking-dev` (it checks that the app config it
  uploads is the live one, then deploys), 123 s. It published a new collector layer version and new function versions, and left the rule, its single target and
  its single permission as they were. Traffic was not interrupted (H6).
- **H5. Freeze and unfreeze.** Freeze the service in CI and in draft-deploy before `freeze-start`, and put `type: serverless-go`
  back in the service's `deploy.yml` (and remove the draft-deploy-only plugin or freeze) before the first deploy. Who did it and
  how long. Rehearsal: dev could not be frozen in CI; a merge to main started a Serverless deploy of the service right after the stack was deleted: it
  failed before touching any resource and left a stray stack that had to be emptied and deleted before the next step. Freeze for real.
- **H6. Measured freeze window.** `DEPLOY FREEZE WINDOW` from the timings table (`freeze-start` to `freeze-end`) is the time in which no deploy of the
  service was possible. It is NOT a traffic downtime: traffic keeps running through the import. Rehearsal: 718 s, of which about 4 minutes went into three bugs
  of this script (H7). Whether traffic was interrupted is measured apart, with a probe that sends one test event every 10 s and compares it with the invocations
  of the alias per minute: 271 events sent over 45 minutes spanning the stack deletion, the onboarding and this whole exit, 0 put-events failures, 0 failed
  invocations of the rule, the alias received at least as many invocations as events sent at every minute of the run (cumulative), no 3-minute window with fewer
  invocations than events, and nothing reached the dead queue or was dropped.
- **H7. Anything that did not work as written** in the script or in this section (identifier formats, matching, size limits,
  permissions needed). Rehearsal: (1) `get-template-summary` returns a composite identifier as one comma-joined string; (2) `AWS::Events::Rule` takes `Arn` OR
  `RuleName`, not both; (3) an IMPORT change set cannot carry Outputs; (4) `scrub` missed a file with a resolved key (it now searches by content); (5) `inventory` is
  throttled when other deploys use the Lambda control plane quota (retries with backoff are now the default). The rule on a custom bus and the permission with the
  events principal imported as written.

### 4.8 Stop conditions

Stop, do not go on, and either fix by hand with the owner or use way B (4.9) if the service allows it:

- `template` reports a dangling reference, or an importable resource that matters (a function, the alias, the role, the queue,
  the API) is "NOT imported".
- `changeset` says the identifier keys differ from `get-template-summary`, the stack already exists, or the change set has ANY
  change that is not `Import` (`Add`, `Modify`, `Remove`) or a different number of changes than `resources-to-import.json`.
  Delete the `REVIEW_IN_PROGRESS` stack (it owns nothing) before trying again.
- An `AWS::Events::Rule` is "ambiguous" or "NOT imported" in the report (the first `sls deploy` would try to create a rule that already exists), or `verify` shows a rule that is not `ENABLED`, has no single target, or has no single permission statement once `cleanup` ran.
- A resource the change set says it cannot import, or a resource that already belongs to another stack.
- `execute` does not end in `IMPORT_COMPLETE`.
- `drift` shows a difference you cannot explain, or `verify` fails.
- The first `sls deploy` change set replaces or deletes a Lambda function or the HTTP API.
- The account is the production one and the production switches (`--allow-stage` and `EXIT_ALLOW_PROD=1`) were not a decision of
  the owner. The script refuses; do not work around it.

### 4.9 Way B, recreate: steps (dev)

Fallback when an import stops on a stop condition, for a service whose downtime and new API id are acceptable.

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

### 4.10 Coming back to draft-deploy: `deploy --reonboard`

After `close-ledger` the ledger says the service exited and every draft-deploy command that reads `STATE` refuses it; `status` shows `Availability: EXITED`.
To bring the service back, prepare a package and run `deploy --reonboard`:

- It is a re-onboarding: the same stack checks as the first onboarding (the Serverless stack must be gone first, see 4.9 or the onboarding runbook).
- The photo of what AWS holds now becomes the new baseline, at generation `exitedGeneration + 1`.
- One `ONBOARD` operation is written, linked to the `EXIT` one; `exited` is cleared. The history stays, and what Serverless changed is not drift.
- `deploy` without `--reonboard` stays refused while the service is exited.
- If the process dies in the middle the service stays `BUSY` and exited; after the reservation (5 minutes) the same command takes it again and finishes.

## 5. Checklist

- [ ] Level chosen from the table in section 1, and why.
- [ ] Service frozen in CI; nobody deploys it meanwhile.
- [ ] `status` AVAILABLE (levels 2 and 3), generation and live versions written down.
- [ ] Verification of the level done and recorded.
- [ ] For level 3: after the first healthy Serverless deploy, `close-ledger` ran and `status` shows EXITED. To come back, `deploy --reonboard` (4.10).
- [ ] For level 3: it was rehearsed in dev before this service was migrated (production gate).
