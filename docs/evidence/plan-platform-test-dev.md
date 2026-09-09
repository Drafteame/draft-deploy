# `platform-test dev` plan evidence

- Date: 2026-09-08
- Command: `draft-deploy plan --service-dir /Users/nicolasgarcia/go/src/github.com/Drafteame/api/services/platform-test --stage dev --profile draftea-dev`
- Profile: `draftea-dev`
- AWS account: `776658659836`
- Region: `us-east-2`
- Exit code: `0`
- Writes: none

Observed output:

```text
Service: platform-test
Stage: dev
Account: 776658659836
Region: us-east-2

Warnings:
  lambda-delete-unverified: Lambda deletion is not proposed because no ownership inventory is available
  active-deployment-unverified: the active deployment ID is observed, but its functional route definition cannot be verified by the current adapter
```

The plan reported no CREATE, UPDATE, or DELETE differences. All declared
Lambda configuration fields, destinations, and HTTP stage metrics were
verified. The active deployment warning is intentional: API Gateway exposed
the deployment ID, but this reader cannot prove that its route snapshot is
functionally equivalent to the working definition.

