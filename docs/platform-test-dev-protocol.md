# HTTP API validation protocol on `platform-test dev`

Run this protocol only after explicit authorization to mutate AWS. Real validation is serial on the agreed service; controller tests use fakes.

## Preparation

Confirm the account, region, service, and absence of another deploy. Save an initial inventory of:

- API, `$default` stage, `autoDeploy`, and active deployment.
- Routes, integrations, and Lambda aliases.
- Resource policies for the HTTP aliases.
- The current `/trace` response.

Add a test route whose handler returns an identifiable body, such as `{"source":"lambda","route":"/http-api-test"}`. An API Gateway 404 occurs when the route is absent from the stage; a Lambda 404 preserves the handler's error format and headers. Verify both states before interpreting the result.

Prepare repeated synthetic traffic against the stage URL and retain timestamps, status codes, and latency. Do not run AWS tests in parallel during the pilot.

## Flow

1. Adopt `$default` and verify that the existing route continues to respond.
2. Add the test route to PKL and deploy. Confirm that it does not respond before promotion and responds after promotion.
3. Remove the test route from PKL, deploy, and confirm that it disappears after promotion.
4. Return to the previous deployment and verify that the route snapshot is restored. Lambda aliases are not reverted by this change.
5. Repeat the deploy and verify that no duplicate APIs, stages, or permissions are created.
6. Restore the agreed state and save the final inventory together with logs and observed responses.

## Abort and restore

Abort when the account, region, API, or stage is unexpected; the existing route is lost; permissions are incompatible; the controller reports an error; responses differ from expectations; or another deploy is running. The restore command must explicitly select the previous deployment captured at the start, then verify the stage, routes, integrations, aliases, and policies again.

This protocol does not yet validate domains, creating a new API, route health, or the latency gate. Route health and latency remain pending in the HTTP controller and require follow-up validation.
