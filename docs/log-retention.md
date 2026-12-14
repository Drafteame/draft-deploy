# Log retention

`draft-deploy deploy` sets how many days CloudWatch Logs keeps each function's
logs. It is the counterpart of the retention step backend-ci runs after a
Serverless deploy.

```pkl
// service.pkl
logRetentionDays = 7

// lambda-config.pkl
func = new Mapping {
  ["orderconsumer"] = new fn.FunctionConfig {
    logRetentionDays = 30
    events {}
  }
}
```

| Where | When not set |
| --- | --- |
| `service.pkl` | 1 day |
| the function's `lambda-config.pkl` | the service value |

The default and the valid values come from the `jumpship` schema: only the
values CloudWatch Logs accepts are valid, and any other value fails at
`pkl eval`. draft-deploy applies whatever the rendered config says.

## What a deploy does

At the end of each function's deploy, after the rollout and its healthchecks,
the retention of `/aws/lambda/<function>` is set with `PutRetentionPolicy`. It
runs on every deploy and for every function, so a changed value also reaches
functions that already existed. Single function deploys (`--function`) set it
too.

draft-deploy does not create the log group. Lambda creates it on the first
invocation, which for a function with a healthcheck is the deploy's own
preflight.

Other rules:

- **A missing log group is skipped.** The log shows
  `No log group /aws/lambda/<function>; log retention skipped`. That happens
  when the function was not invoked yet, and a later deploy sets it, or when
  its logs do not go to CloudWatch Logs, for example when they go straight to
  Datadog.
- **A config without `logRetentionDays` leaves the retention untouched.** That
  is a service rendered by a `jumpshiptemplates` version without the field.
- **A failure only warns.** If AWS rejects the call, for example for a missing
  permission, the log shows a warning and the deploy continues: the function is
  already deployed.

## Recoverable deploys

A recoverable deploy (`--state-table`) applies the retention the same way, with
the same rules above: one `PutRetentionPolicy` per function with
`logRetentionDays` greater than 0, a missing log group skipped and a failure only
a warning (it appears in the report warnings and the deploy still ends
`SUCCEEDED`, with the same exit code). It runs after the last step of the plan and
before the operation closes, and it is not a recorded step: there is nothing to
retry or roll back. A deploy that does not succeed (failed, blocked or rolled
back) does not apply it; `resume` applies it when it finishes the deploy forward.
The retention is never reported as drift and never blocks a deploy.

## Dry run

`--dry-run` shows the resolved retention of each function that has one.

## Permissions

The deploy identity needs `logs:PutRetentionPolicy` on the functions' log
groups.
