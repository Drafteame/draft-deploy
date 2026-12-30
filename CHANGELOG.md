## v0.24.0 (2026-12-30)

### Features

- **ratelimit**: report rate and calls per phase, and time finalize sub-steps [DEV-1503] (#165)
- **outcome**: [DEV-1408] name function, field and values of a drift block, and say drift in the later blocked runs (#161)

## v0.23.1 (2026-12-30)

### Bug Fixes

- **recovery**: fail at once on an interrupted operation that has no lease (#164)

## v0.23.0 (2026-12-23)

### Features

- **config**: per-function VPC override with an explicit no-VPC [DEV-1329] (#158)

## v0.22.7 (2026-12-21)

### Bug Fixes

- **httpapi**: [DEV-1396] retry throttled API Gateway reads in recoverable mode (#160)

## v0.22.6 (2026-12-21)

### Bug Fixes

- **outcome**: [DEV-1394] say how many functions stand still when nothing changed (#159)

## v0.22.5 (2026-12-21)

### Bug Fixes

- **triggers**: [DEV-1390] disable an Enabled mapping left on the unqualified function (#157)

## v0.22.4 (2026-12-21)

### Bug Fixes

- **plan**: [DEV-1366] ignore release metadata differences in plan (#156)

## v0.22.3 (2026-12-18)

### Bug Fixes

- **rollback**: [DEV-1356] leave a moved mapping on the alias when the deploy changed $LATEST (#155)

## v0.22.2 (2026-12-18)

### Bug Fixes

- **deploy**: log the AWS error message of a failed deploy [DEV-1189] (#152)
- **run**: [DEV-1358] retry the final observation on AWS throttling instead of blocking (#153)

## v0.22.1 (2026-12-18)

### Bug Fixes

- **eventrule**: keep EventBridge target ids within 64 chars [DEV-1189] (#151)

## v0.22.0 (2026-12-18)

### Features

- **triggers**: apply the enabled state an event sets to its trigger on every deploy [DEV-975] (#150)

## v0.21.0 (2026-12-17)

### Features

- **check-owner**: exit 3 when the owner refuses the deploy [DEV-1237] (#149)

## v0.20.3 (2026-12-17)

### Bug Fixes

- **plan**: treat a missing live alias as a create and move its mappings (#148)

## v0.20.2 (2026-12-16)

### Bug Fixes

- **deploy**: read the remove_stale counts of the summary (#147)

## v0.20.1 (2026-12-16)

### Bug Fixes

- **release**: move the version tag onto the flake update commit (#146)

## v0.20.0 (2026-12-16)

### Features

- **deploy**: write a read-only summary of the operation from the ledger (#144)

### Bug Fixes

- **plan**: treat absent CORS fields as their zero value (#145)

## v0.19.0 (2026-12-16)

### Features

- **deploy**: allow an execution role change, checked against IAM [DEV-1155] (#142)

### Bug Fixes

- **rollback**: undo the triggers a failed sync created (#143)

## v0.18.2 (2026-12-16)

### Bug Fixes

- **recovery**: say the rollback by a person in the title, the impact and the action (#139)

## v0.18.1 (2026-12-16)

### Bug Fixes

- **triggers**: enable again the mappings a rollback disabled and keep the ones a failed apply created (#135)

## v0.18.0 (2026-12-16)

### Features

- **rollback**: undo the event source mappings a deploy created or changed (#134)

## v0.17.2 (2026-12-16)

### Bug Fixes

- **status**: suggest rollback when resume would refuse the ledger (#133)

## v0.17.1 (2026-12-16)

### Bug Fixes

- **httpapi**: pin the active deployment when adopting an auto-deploy stage (#132)

## v0.17.0 (2026-12-14)

### Features

- integration batch 1 (#125, #124, #126, #127, #129, #128) (#131)

## v0.16.1 (2026-12-14)

### Bug Fixes

- **recovery**: rename the test outcome type that collides with the outcome package under faultinject (#130)

## v0.16.0 (2026-12-14)

### Features

- sync EJSON secrets to Secrets Manager before deploying (#20)
- **config**: resolve a function's source from sourceDir when set [DEV-950] (#122)

## v0.15.0 (2026-12-14)

### Features

- **status**: record who deploys and expose the running release in live (#121)
- **rollout**: release dev and feature without a watch, with opt-in safe deploy and a deploy log [DEV-1064] (#120)

## v0.14.7 (2026-12-14)

### Bug Fixes

- strict stages never degrade a progressive deploy to direct [DEV-1143] (#117)

## v0.14.6 (2026-12-12)

### Bug Fixes

- retry a throttled VALIDATE_SERVICE ping in place instead of repeating the step [DEV-1062] (#114)

## v0.14.5 (2026-12-12)

## v0.14.4 (2026-12-11)

## v0.14.3 (2026-12-11)

### Bug Fixes

- close the gaps found by the independent review of cancel, IAM removal and log retention [DEV-1059] (#112)

## v0.14.2 (2026-12-10)

## v0.14.1 (2026-12-10)

### Bug Fixes

- cut package reads that stop making progress (#109)

## v0.14.0 (2026-12-09)

### Features

- record the deploy version in the ledger for the rollback outcome [DEV-779] (#108)

## v0.13.2 (2026-12-09)

### Bug Fixes

- **recovery**: say what to run after an interrupted deploy, and open the right trace [DEV-1049] (#106)

## v0.13.1 (2026-12-08)

### Bug Fixes

- report every rollout configuration problem at once, span tree goldens and blocked deploy outcome [DEV-888] [DEV-1020] (#105)

## v0.13.0 (2026-12-08)

### Features

- error catalog, outcome.json, --wait-busy and strict data grace (#104)

## v0.12.2 (2026-12-08)

### Bug Fixes

- **release**: perf commits bump the patch version (#103)

## v0.12.1 (2026-12-04)

### Bug Fixes

- **otel,rollout**: trace shape, deploy metadata, a patient bake and redeploys [DEV-1005] [DEV-1009] [DEV-1010] (#101)

## v0.12.0 (2026-12-03)

### Features

- **otel**: show the previous version on deploy.function and pin the failed publish span [DEV-1005] (#100)

## v0.11.0 (2026-12-03)

### Features

- **otel**: export a deploy as phases and count AWS calls instead of spanning them [DEV-1005] (#99)

## v0.10.0 (2026-12-03)

### Features

- **recovery**: production gates and opt-in OpenTelemetry tracing [DEV-898, DEV-904, DEV-953, DEV-783] (#98)

## v0.9.1 (2026-12-03)

### Bug Fixes

- **planner**: rewrite the code of $LATEST when it is published with other code [DEV-995] (#97)

## v0.9.0 (2026-12-03)

### Features

- **recovery**: add check-owner to fail a deploy made with the wrong tool [DEV-972] (#93)

## v0.8.1 (2026-12-03)

### Bug Fixes

- **triggers**: keep the state of an existing trigger instead of enabling it [DEV-957] (#91)

## v0.8.0 (2026-12-03)

### Features

- **recovery**: migration step that sets Retain on every resource of the stack [DEV-966] (#89)

## v0.7.0 (2026-12-02)

### Features

- **recovery**: exit command, exited service guard and re-onboarding [DEV-964] (#88)
- **events**: adopt Serverless EventBridge rules through ruleName [DEV-954] (#86)
- **config**: skip the functions a service disables for the stage [DEV-948] (#84)

### Bug Fixes

- **recovery**: redeploying the live package ends NOOP without a new generation [DEV-963] (#87)

## v0.6.0 (2026-12-02)

### Features

- **recovery**: revert to a previous generation or release SHA [DEV-943] (#82)

## v0.5.0 (2026-12-02)

### Features

- **recovery**: recoverable deploys for Lambda (integration of the reviewed layers) (#81)

## v0.4.0 (2026-10-23)

### Features

- set the log retention of each function's log group on deploy (#22)

## v0.3.0 (2026-10-16)

### Features

- flag healthcheck invocations through the lambda ClientContext (#19)

## v0.2.3 (2026-10-13)

### Bug Fixes

- pick the healthcheck payload by handler framework (#18)

## v0.2.2 (2026-10-09)

### Bug Fixes

- redeploy functions with a missing alias or provisioned concurrency (#16)

## v0.2.1 (2026-10-05)

### Bug Fixes

- resolve function-level SSM refs on deploy (#15)

## v0.2.0 (2026-09-15)

### Features

- consolidate draft-deploy service deployment flow (#13)

## v0.1.1 (2026-09-14)

## v0.1.0 (2026-09-11)

### Features

- add read-only plan command to draft-deploy [DEV-659] (#5)
- log HTTP controller reconciliation phases
- connect HTTP controller to service deploy
- add AWS adapter for HTTP controller
- orchestrate HTTP API reconciliation
- create and promote HTTP API deployments
- classify HTTP API reimport warnings
- adopt manual HTTP API stage
- ensure HTTP API Lambda permissions
- observe existing HTTP API state
- complete HTTP API PKL contract
- define HTTP controller contract
- parameterize rollout policy and source
- allow forced blue-green rollouts
- add blue-green Lambda deployments

### Bug Fixes

- allow actual API Gateway tag warning
- use valid API Gateway permission source ARN
- log function rollout failures immediately
- log HTTP deploy entry points
- validate HTTP Lambda preflight responses
- deduplicate HTTP API permissions
- validate HTTP rollout before promotion
- validate HTTP API routes deterministically
- require positive rollout timing windows
- validate rollout overrides
- harden rollout strategy and health gates
- preflight blue-green deployments
- handle low-traffic blue-green rollouts
- harden canary metrics and Lambda waiters
- generate importable HTTP API OpenAPI
- sync events once after blue-green rollout
- skip HTTP functions during deploy
- keep HTTP deployments direct
- run health checks for HTTP API events
- preserve AWS-managed Lambda tags
- detect stale EventBridge rules on custom event buses
