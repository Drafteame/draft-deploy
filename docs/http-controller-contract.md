# HTTP controller contract

Task 0 defines the SDK independent contract in `internal/httpapi/controller.go`.
The existing `Desired` and `Route` models remain the compiler output; the
controller consumes them together with `Observed` and returns `ReconcileResult`.

The controller must execute this order:

1. Validate desired state and identify exactly one API.
2. Observe the API, routes, integrations, and `$default` stage.
3. Complete the required Lambda deployments and aliases.
4. Ensure the stage is manual and the Lambda alias permissions exist.
5. Reimport the OpenAPI document and classify warnings.
6. Create a deployment with revision and OpenAPI hash context.
7. Promote `$default` only after the deployment is ready.

`ReconcileResult` reports the API ID, previous and new deployment IDs, whether
the definition was reimported, whether the stage was promoted, and whether the
operation ended partially. A Lambda success followed by API failure therefore
remains visible to the caller and is never reported as a successful promotion.

API identity is resolved by exact configured ID when supplied, otherwise by
the configured name and stage convention. Zero candidates is an explicit
not-found error. More than one candidate is an ambiguity error that includes
the candidate IDs and names; the controller must not choose one implicitly.

`APIGatewayV2` keeps pagination in the interface through page tokens and
contains only the API, route, integration, stage, reimport, deployment, and
promotion operations needed by the following tasks. `LambdaPermissions` is
limited to reading an alias policy and adding the controller's deterministic
API Gateway permission. Implementations use fakes in unit tests.

Route health, latency, domains, API creation, and deployment rollback are
outside this MVP contract and remain future work.
