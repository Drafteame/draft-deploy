# Plan

`draft-deploy plan` evaluates `service.pkl` for the selected stage, resolves
its SSM references, and reads AWS state. It never builds code, publishes a
Lambda version, changes an alias, reimports an API, creates a deployment, or
updates any resource.

```bash
draft-deploy plan --service-name platform-test --stage dev --profile draftea-dev
draft-deploy plan --service-dir ./services/platform-test --stage dev --json
```

Exit codes:

- `0`: no detected differences and no read errors.
- `2`: one or more CREATE/UPDATE/DELETE differences.
- `1`: PKL evaluation, validation, SSM resolution, or AWS read error.

JSON uses `schemaVersion: "v1"`. Secrets are never included: environment
variable differences contain names and `<redacted>` values only. The EJSON
secrets a service declares under `secrets` are outside `plan`: only `deploy`
reads and syncs them (see [secrets](secrets.md)). Warnings and
unsupported verifications remain visible even when there are no differences.

The current MVP covers Lambda configuration, SQS/Kinesis event source mappings,
EventBridge resources, semantic HTTP routes/stage auto-deploy, HTTP Lambda
permissions by semantic equivalence (not statement ID), and read/plan support
for mappings on existing API Gateway custom domains.
Async destinations,
stage metrics, CORS reads, generated OTel layer equivalence, and functional
equivalence of an active API Gateway deployment are explicitly reported as
unsupported or unverified. Route health, code changes, Lambda version pruning,
historical deployments, custom-domain/certificate/DNS management, and
ownership-based deletion are outside scope.
