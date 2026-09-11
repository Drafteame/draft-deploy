# Creating services with `draft-deploy`

The supported workflow is:

```text
service.pkl → CI → draft-deploy plan → draft-deploy deploy
```

The service declares its own resources in PKL and references shared or
externally managed resources by ID or ARN.

## Declaration

- Lambdas, aliases, service-owned IAM policies, and an HTTP API can be owned by
  the service.
- An SQS queue and its DLQ are declared and managed through the existing
  Terraform workflow. `draft-deploy` only consumes the ARN and configures the
  event source mapping and declared permissions.
- Domains, certificates, and DNS remain shared infrastructure.
- An external role is referenced explicitly; it is not adopted or changed
  because its name happens to match.
- Service-owned resources are identified by their declared identity and
  `draft-deploy` ownership marker. A matching name alone is not enough to adopt
  a resource.

Only `$default` HTTP stages are supported. For an owned API, omit `apiId`—not
the API declaration itself—and `draft-deploy` creates the API and stage, then
resolves the generated ID for routes, integrations, permissions, and mappings
in the same deploy.

Minimal HTTP service example:

```pkl
amends "@idptemplates/service.pkl"

import* "cmd/**/lambda-config.pkl" as funcs

name = "orders"
role = ""

httpApi = new HttpApi {
  domainName = "api-origin.dev.example.com"
  mappingKey = "orders"
  stage = "$default"
}

resources = new Resources {
  httpApi = new ResourceSpec {
    managedBy = "draft-deploy"
    name = "http"
  }
  role = new Role {
    resource = new ResourceSpec {
      managedBy = "draft-deploy"
      name = "execution"
    }
    trustServices { "lambda.amazonaws.com" }
    policyNames { "runtime" }
  }
  policies = new Mapping {
    ["runtime"] = new Policy {
      document = new {
        ["Version"] = "2012-10-17"
        ["Statement"] = new Listing {
          new {
            ["Effect"] = "Allow"
            ["Action"] = new Listing {
              "logs:CreateLogGroup"
              "logs:CreateLogStream"
              "logs:PutLogEvents"
            }
            ["Resource"] = new Listing { "*" }
          }
        }
      }
    }
  }
}

functions = new Mapping {
  for (_, m in funcs) { ...m.func }
}
```

Production services use the shared templates from
[`pkl-projects`](https://github.com/Drafteame/pkl-projects/). The example shows
that the API is declared as service-owned while its `apiId` is absent.

## Plan and deploy

`plan` only reads and compares. Its exit codes are:

- `0`: no differences or read errors.
- `2`: applicable differences; CI may continue with `deploy`.
- `1`: invalid configuration, conflict, unreadable resource, or unsupported
  operation; CI must stop before writing.

Run the commands from the service repository:

```bash
draft-deploy plan --service-dir ./services/orders --stage dev
draft-deploy deploy --service-dir ./services/orders --stage dev --rollout gradual
```

Before writing, `deploy` validates the full configuration, resolves references,
and checks known conflicts. Creation follows dependencies: IAM and required
resources, Lambdas, events, and HTTP API. A later failure reports what already
changed. Repeating the command preserves identifiers; after a partial failure,
inspect the state and follow the supported recovery procedure before retrying.
Resources containing data are not deleted to undo a failure.

Gradual rollout keeps the previous alias target and validates the new version
before promotion. A change to the execution role of an existing Lambda blocks
the deploy before any write: AWS requires both versions of a weighted alias to
use the same role. Throttling recovery is limited and conditional; it does not
force promotion or automatically switch to direct rollout.

## Validation

Both supported paths were validated in `dev` through the monorepo's real CI:

1. Existing service: gradual rollout, internal healthchecks, HTTP response, SQS
   consumption, and repeat deploy preserving the API, mapping, queue, and
   aliases. See the [existing-service CI workflow](https://github.com/Drafteame/api/actions/runs/34611118598).
2. New service: HTTP Lambda, service-owned role, API, and mapping created from
   PKL; a second gradual rollout succeeded while preserving API `br89a0tyk8`
   and mapping `w7m8q7`. The endpoint returned `200` and the alias ended at
   100% on the new version. See the [new-service CI workflow](https://github.com/Drafteame/api/actions/runs/34621291901).

The validation does not prove that existing resources no longer belong to a
CloudFormation stack. Tags are only an indication; current ownership must be
confirmed through the stack resource inventory.

## Out of scope

Exiting CloudFormation is separate work. It requires a read-only inventory,
dependency checks, a preservation plan, and explicit authorization. This guide
does not delete stacks, transfer resources, or change the normal
`PKL → CI → draft-deploy` workflow.
