# HTTP controller operational output

The controller result separates an imported definition from a promoted stage. A successful import changes the API definition, while promotion changes the routes served by `$default`.

## Successful reconciliation

```text
HTTP API: api-123
Stage: $default
Definition: reimported
Deployment: dep-old -> dep-new
Promotion: complete
Lambda aliases: complete
```

The previous deployment ID is retained so an operator can explicitly restore it if a later validation step requires it. Restoring a deployment restores its route snapshot; it does not move Lambda aliases back to earlier versions.

## Partial failure

```text
HTTP API: api-123
Stage: $default
Definition: reimported
Deployment: dep-old -> dep-new
Promotion: failed (stage still serves dep-old)
Lambda aliases: complete
Result: partial failure
```

The error must preserve the original promotion failure and include any error encountered while rereading the stage for diagnosis. If Lambda completion succeeded before the API failed, the result must say so explicitly because the Lambda aliases may already reference the new versions.

## Pilot commands

Use the normal deploy command with an explicit source and the service and stage selected by the pilot. Keep the captured previous deployment ID available for a deliberate restore command. Do not run the pilot concurrently with another deploy.

The pilot prerequisites are permissions to read and update API Gateway v2 stages, APIs, routes, integrations, and deployments, plus permission to read and update Lambda alias resource policies. A service that declares `secrets` also needs the permissions in [secrets](secrets.md#permissions). Route health, latency, custom domains, and new API creation are not part of this output yet.
