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
| `Result` | Header, sorted changes, warnings, read errors, verifications, and `skippedFunctions` (omitted when empty). |

Functions the PKL disables for the stage (`enabled`, see `function-enabled.md`)
are not read or compared: they appear only in `skippedFunctions`.

`Result.Sort` orders resources by type/name and fields by field name. Outputters
must call it before rendering. A matching field is represented by a supported
`Verification`; it is not represented as an empty difference.

## Current deploy inventory

| Resource | PKL fields consumed | AWS source | Normalization | Deploy action |
| --- | --- | --- | --- | --- |
| Lambda function | memory, timeout, runtime, architecture, role, environment, layers, VPC | Lambda function configuration | sort set-like VPC IDs and layers only when deploy treats them as sets; preserve environment keys | create/update function |
| Lambda alias | `alias` | Lambda alias and routing config | distinguish one version from weighted routing | publish version/update alias |
| Lambda concurrency | `concurrency`, `provisionedConcurrency` | Lambda reserved/provisioned concurrency | absent is distinct from zero | put/delete concurrency |
| Lambda tags | service `tags` | Lambda list tags | exclude AWS-reserved keys | add/update/delete managed tags |
| Async destinations | function `destinations` | Lambda async event config | compare success/failure independently | put/delete destination config |
| Event source mapping | function `events` (`sqs`, `kinesis`) | Lambda event source mappings | stable identity is source ARN + function alias | create/update/delete owned mapping |
| EventBridge rule/target | function `events` (`eventBridge`, `schedule`) | EventBridge rule and targets | normalize JSON/input and schedule fields; ownership requires target ARN to match the function alias | create/update/delete owned rule/target |
| HTTP API | service `httpApi`, HTTP events | API Gateway HTTP API | semantic route key method + path | create/adopt API definition |
| HTTP route/integration | HTTP event method/path and function alias | API Gateway routes/integrations | ignore generated route/integration IDs | reimport definition |
| HTTP stage | HTTP API stage settings | API Gateway stage | compare `autoDeploy` and supported metrics/CORS fields | ensure manual stage / promote deployment |
| HTTP permission | HTTP route target | Lambda resource policy | compare statement meaning, not only Sid | add equivalent permission |

Route health and Lambda version/deployment pruning are outside this contract.
The plan must not delete Lambda functions merely because their names share a
prefix, nor delete historical versions or deployments.
