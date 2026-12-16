# `plan` contract

The plan command compares the evaluated PKL service with the state observed in
AWS. It is read-only: it does not build code, publish Lambda versions, update
aliases, or mutate any AWS resource.

The JSON contract is versioned as `v1` (`schemaVersion`). Human output must use
the same model.

## Model

| Type | Meaning |
| --- | --- |
| `ResourceIdentity` | Stable resource type and semantic name; generated AWS IDs are not identity unless AWS requires them. |
| `Action` | `CREATE`, `UPDATE`, or `DELETE`. |
| `Difference` | One field with observed and desired values. Secret values must be redacted before entering this model. |
| `Warning` | A resource or field that could not be safely verified or owned. |
| `ReadError` | A failed AWS read, kept separate from configuration differences. |
| `Verification` | Whether a specific field was checked; unsupported fields remain visible even with no changes. |
| `Result` | Header, sorted changes, warnings, read errors, verifications, unchanged resources and `skippedFunctions` (omitted when empty). |
| `unchanged` | Additive list of resources the plan read and found as the config asks (event rules, their targets and invoke permissions, HTTP permissions). Human output prints them as `UNCHANGED <type> <name>`. They are not changes: `unchanged` alone gives exit code 0. |

Functions the PKL disables for the stage (`enabled`, see `function-enabled.md`)
are not read or compared: they appear only in `skippedFunctions`.

`Result.Sort` orders resources by type/name and fields by field name. Outputters
must call it before rendering. A matching field is represented by a supported
`Verification`; it is not represented as an empty difference.

## Current deploy inventory

| Resource | PKL fields consumed | AWS source | Normalization | Deploy action |
| --- | --- | --- | --- | --- |
| Lambda function | memory, timeout, runtime, architecture, role, environment, layers, VPC | Lambda function configuration | sort set-like VPC IDs and layers only when deploy treats them as sets; preserve environment keys | create/update function |
| IAM role | `resources.role`: `resource.roleName` (exact physical name; empty keeps `<service>-<stage>-<name>`), `trustServices`, `policyNames`, `resource.managedPolicyArns` | IAM role (looked up by its exact name), its tags, trust policy, inline policies, attached managed policies | trust and managed ARNs compare as sets; a role tagged `managedBy=draft-deploy` is adopted, one without the tag is a conflict | create role / update trust, inline and managed policies (add-only). An attached managed ARN the spec does not list is a warning (`undeclared-managed-policy`); it is detached only with `--allow-iam-removal --reason` |
| Lambda alias | `alias` | Lambda alias and routing config | distinguish one version from weighted routing | publish version/update alias |
| Lambda concurrency | `concurrency`, `provisionedConcurrency` | Lambda reserved/provisioned concurrency | absent is distinct from zero | put/delete concurrency |
| Lambda tags | service `tags` | Lambda list tags | exclude AWS-reserved keys | add/update/delete managed tags |
| Async destinations | function `destinations` | Lambda async event config | compare success/failure independently | put/delete destination config |
| Event source mapping | function `events` (`sqs`, `kinesis`) | Lambda event source mappings | stable identity is source ARN + function alias | create/update/delete owned mapping |
| EventBridge rule/target/permission | function `events` (`eventBridge`, `schedule`); optional `ruleName` is the full rule name | EventBridge rule and targets; Lambda alias policy | normalize JSON/input, schedule fields and the bus (name or ARN); a target that points at the alias keeps its id; a statement that allows the rule on the alias counts whatever its Sid | create/update the rule in place; add the alias target and remove a second target of the same function; add the permission only if none allows the rule; delete only rules draft-deploy built (`-eb-`/`-schedule-` with an `eb-` statement). Types: `EventBridge rule`, `EventBridge target`, `Lambda permission (EventBridge)`. A rule that is not declared and was not built by draft-deploy is the warning `event-rule-unmanaged`. |
| Serverless schedule rules not declared | live rules named `<service>-<stage>-<Function>EventsRuleSchedule…` (default bus) that target the function | the function's `schedule` events (`ruleName`) | every such rule must be the `ruleName` of a schedule event of that function | none: `plan` returns a read error (exit 1), `deploy` fails before any write, both listing every undeclared rule. Needs `events:ListRules` and `events:ListTargetsByRule`. |
| HTTP API | service `httpApi`, HTTP events | API Gateway HTTP API | semantic route key method + path; without `apiId` the API is found by name with the same rule as `deploy` (none: create; one tagged `managedBy=draft-deploy`: reuse; one untagged or several: read error) | create/adopt API definition |
| HTTP route/integration | HTTP event method/path and function alias | API Gateway routes/integrations | ignore generated route/integration IDs; live routes the PKL declares are `unchanged`, new ones are `CREATE`, the ones the reimport would drop are `DELETE` | reimport definition. For an adopted API (`httpApi.apiId`) both `plan` and `deploy` refuse, listing everything at once, when the API has authorizers, a route with `authorizationType` other than `NONE`, or live routes the PKL does not declare (`plan` reports it as a read error, exit 1). `deploy --allow-route-removal --reason` lifts only the last of the three; authorizers and authorized routes always block. See `docs/http-controller-operations.md`. |
| HTTP stage | HTTP API stage settings | API Gateway stage | compare `autoDeploy` and supported metrics/CORS fields | ensure manual stage / promote deployment |
| HTTP permission | HTTP route target | Lambda resource policy | compare statement meaning, not only Sid | add equivalent permission |
| Secrets Manager secret | service `secrets` | the EJSON file, decrypted in memory, against the secret | key NAMES only: added, modified and deleted (`keys.added`, `keys.modified`, `keys.deleted`); values are never read into the plan; keys starting with `_` are ignored | create or update the keys before the functions, delete removed keys once the deploy completes; see [secrets](secrets.md). Type `Secret`; `plan` never writes. A file that cannot be decrypted, a secret that cannot be read, or an empty file against a secret that has keys is a read error. Deleted keys add the warning `secret-keys-deleted-after-deploy` |

A route declared with `method: ANY` is the catch-all route `ANY <path>`. The imported OpenAPI document declares it with the `x-amazon-apigateway-any-method` extension (never an `any` operation), and plan compares it by the same semantic key `ANY <path>` that API Gateway reports for the live route. Next to a specific method on the same path, the specific route keeps catching its method and `ANY` catches the rest.

Route health and Lambda version/deployment pruning are outside this contract.
The plan must not delete Lambda functions merely because their names share a
prefix, nor delete historical versions or deployments.
