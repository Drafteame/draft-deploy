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

## Finding the API

With `httpApi.apiId` set, the API is that id and no ownership check applies. Without it the API is found by name (`<stage>-<service>`, or the name of `resources.httpApi`), and `plan` and `deploy` use the same rule (`httpapi.ResolveByName`):

| APIs with the name | `plan` | `deploy` |
|---|---|---|
| none | `CREATE HTTP API` | creates it, tagged `managedBy=draft-deploy` |
| one tagged `managedBy=draft-deploy` | reads it | reuses it |
| one without the tag | read error `HTTP API "<name>" exists but is not managed by draft-deploy` (exit 1) | same error |
| several | read error `ambiguous HTTP API "<name>": candidates=[...]` (exit 1) | same error |

An existing API that Serverless created has no tag, so it is never reused by name: name it with `httpApi.apiId`. Adopting an untagged API by name is deliberately not done.

## Reimport guard for an adopted API

An API named by `httpApi.apiId` (or a resource ref) was not created by draft-deploy, so what it serves today is not only what the PKL declares. The reimport overwrites the API with the PKL definition: live routes the PKL does not declare disappear, and the generated definition carries no authorizers. Before any function is deployed, `deploy` reads the API and refuses to continue when it has:

- authorizers;
- a route whose `authorizationType` is not `NONE`, or that names an authorizer;
- live routes the PKL does not declare.

The error lists every offender at once and nothing has been written when it is returned:

```text
refusing to reimport HTTP API v4jvarg8xg: authorizers: jwt (JWT); routes with authorization: GET /me (JWT); live routes not declared in service.pkl: GET /old
```

`plan` applies the same check through the same function and prints the same message as a read error (exit 1). It also prints the route diff instead of a warning: `UNCHANGED HTTP route <key>` for the live routes the PKL declares, `CREATE HTTP route <key>` for the new ones and `DELETE HTTP route <key>` for the ones the reimport would drop. If a read fails (authorizers, routes, integrations) the check fails: it never assumes there are none. An API draft-deploy created itself is not guarded, because it only carries what the PKL declares.

To proceed, declare the missing routes in the PKL, or remove the authorizers and the route authorization first.

The guard needs `apigateway:GET` on `/apis/{id}`, `/apis/{id}/routes`, `/apis/{id}/authorizers` and `/apis/{id}/integrations/*`.

## Pilot commands

Use the normal deploy command with an explicit source and the service and stage selected by the pilot. Keep the captured previous deployment ID available for a deliberate restore command. Do not run the pilot concurrently with another deploy.

The pilot prerequisites are permissions to read and update API Gateway v2 stages, APIs, routes, integrations, and deployments, plus permission to read and update Lambda alias resource policies. A service that declares `secrets` also needs the permissions in [secrets](secrets.md#permissions). Route health, latency, custom domains, and new API creation are not part of this output yet.
