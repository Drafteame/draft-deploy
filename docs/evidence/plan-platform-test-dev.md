# `platform-test` dev plan evidence

- Date: 2026-12-14
- draft-deploy: branch `rd/httpapi-reimport-guard`, commit `40f6edf` (the same code as the binary that produced the output, before the rebase onto `origin/main`)
- Service config: `services/platform-test/service.pkl` of Drafteame/api at `origin/main` (`ca54c81be4`)
- Command: `draft-deploy plan --service-dir services/platform-test --stage dev --profile draftea-dev`
- Profile: `draftea-dev`
- AWS account: `776658659836`
- Region: `us-east-2`
- Exit code: `2` (differences detected)
- Writes: none (read-only)

Observed output (the `limiter-summary` log lines are left out):

```text
Service: platform-test
Stage: dev
Account: 776658659836
Region: us-east-2

UPDATE Lambda platform-test-dev-eventtracktest
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UPDATE Lambda platform-test-dev-traceconsumer
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UPDATE Lambda platform-test-dev-tracehttp
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UPDATE Lambda $LATEST platform-test-dev-eventtracktest
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UPDATE Lambda $LATEST platform-test-dev-traceconsumer
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UPDATE Lambda $LATEST platform-test-dev-tracehttp
  environment: {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"} → {"APP_VERSION":"\u003cmodified\u003e","DD_GIT_COMMIT_SHA":"\u003cmodified\u003e"}

UNCHANGED HTTP permission platform-test-dev-tracehttp:$default GET /trace
UNCHANGED HTTP route GET /trace
UNCHANGED HTTP route GET /trace/error/{code}

Warnings:
  lambda-delete-unverified: Lambda deletion is not proposed because no ownership inventory is available
  external-reference: resource is managed by infrastructure
  terraform-owned: SQS queue and DLQ are managed by Terraform; draft-deploy only consumes their ARN

Verified checks:
  HTTP stage metrics
  Lambda architecture
  Lambda destinations
  Lambda environment
  Lambda events
  Lambda layers
  Lambda memorySize
  Lambda provisionedConcurrency
  Lambda reservedConcurrency
  Lambda role
  Lambda runtime
  Lambda tags
  Lambda timeout
  Lambda vpc
  Lambda architecture
  Lambda destinations
  Lambda environment
  Lambda events
  Lambda layers
  Lambda memorySize
  Lambda provisionedConcurrency
  Lambda reservedConcurrency
  Lambda role
  Lambda runtime
  Lambda tags
  Lambda timeout
  Lambda vpc
  Lambda architecture
  Lambda destinations
  Lambda environment
  Lambda events
  Lambda layers
  Lambda memorySize
  Lambda provisionedConcurrency
  Lambda reservedConcurrency
  Lambda role
  Lambda runtime
  Lambda tags
  Lambda timeout
  Lambda vpc
[ERROR] differences detected
```

What the output shows:

- `HTTP API`: the API is named by `httpApi.apiId` (`esjwqzhx47`), so it is adopted and the reimport guard ran. It found no authorizers, no route with an `authorizationType` other than `NONE` and no live route the PKL does not declare, so `plan` does not block.
- `UNCHANGED HTTP route GET /trace` and `UNCHANGED HTTP route GET /trace/error/{code}` are the live routes the PKL declares. They replace the `active-deployment-unverified` warning that earlier versions printed, which said the route definition of the active deployment could not be verified.
- The exit code is `2` because of the Lambda differences (`APP_VERSION` and `DD_GIT_COMMIT_SHA` are rewritten by each build). There is no HTTP route, integration or stage difference.

The previous version of this file (2026-09-08, exit code `0`) recorded the output of an older binary, which printed `active-deployment-unverified` and no route lines.
