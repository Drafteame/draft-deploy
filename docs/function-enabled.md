# Functions disabled for a stage

A function can be switched on or off per stage in `lambda-config.pkl`:

```pkl
["valkeyload"] = new fn.FunctionConfig {
  enabled { ["dev"] = true; ["prod"] = false }
  events {}
}
```

`enabled` is `Mapping<String, Boolean>?`, keyed by stage. It is additive and
nullable.

| `enabled` | Stage deployed | Result |
| --- | --- | --- |
| unset | any | enabled |
| set, stage key missing | that stage | enabled (default `true`) |
| `[stage] = true` | that stage | enabled |
| `[stage] = false` | that stage | disabled |
| keys of other stages | any | ignored |

## What a deploy does with a disabled function

The config decoder moves it out of the service's function set (it is validated
first), so every command sees the service as if the function were not declared:

- `prepare` does not build or upload it; the manifest lists it in `skipped`
  (part of the package hash only when not empty).
- `deploy` does not create, update, publish, move an alias for, or sync
  triggers and permissions of it, and it is not in the strategy, healthcheck
  or lock-step lanes. A stage needs no healthcheck for it, strict stages
  included.
- The HTTP API definition does not contain its routes (see below).
- `plan` does not read or compare it.
- `--function <key>` of a disabled function is refused before anything is
  built, read or written: `function "<key>" is disabled for stage "<stage>"`.
- The deploy output, the plan (human and JSON, `skippedFunctions`) and the
  result file (`skippedFunctions`, omitted when empty) list the skipped
  functions as `skipped (disabled for stage <stage>)`.

## What it does not do

- It never deletes the function, its versions, alias, triggers or permissions.
  If it exists in AWS it stays as it is; removing it is a manual decision.
- It does not adopt it: a disabled function that exists in AWS is not read.

## Baseline and drift

Disabled functions are outside the desired set and outside the drift
comparison of that stage, the same way functions outside a `--function` scope
are (CONTRACTS.md, "`--function` scope"):

- The run does not observe them, so it cannot classify them as `DELETE`, and
  drift on them (a manual change, a new version, a missing function) never
  blocks a deploy.
- Their entries in the previous baseline are carried to the new baseline
  untouched, like the rest of a `--function` run. A deploy that skips a function
  is therefore not read as drift, nor as a deleted function, by the next deploy.
- A service with no baseline (first deploy) writes none for them.
- When a stage enables the function again, it is compared against the carried
  entry. If AWS changed meanwhile, the first deploy reports drift on it, to be
  resolved with `--adopt-drift` like any drift.

## HTTP routes and triggers

- Routes and triggers are only created for enabled functions: a disabled
  function gets no route, no permission, no event source mapping and no
  EventBridge rule from the deploy.
- The HTTP API definition is reimported whole from the enabled functions. A
  route a previous deploy created for the function, before it was disabled, is
  therefore dropped from the API definition by this deploy. The function, its
  alias and its resource policy stay in AWS. Triggers (event source mappings,
  EventBridge rules) of the function are not touched and keep invoking it.

## State of a trigger

The `enabled` above switches a whole function. The state of one trigger is the
`enabled` of its event (`sqs`, `kinesis`, `eventBridge`, `schedule`), a
`Boolean?` in the jumpship `lambda-config.pkl`:

```pkl
schedule {
  new {
    name = "nightly"
    rate = "rate(1 day)"
    enabled = module.stage == "prod"
  }
}
```

The same rules hold in the recoverable and in the classic mode:

| Event `enabled` | New trigger | Existing trigger |
| --- | --- | --- |
| unset | created enabled | keeps the state it has in AWS |
| `true` | created enabled | enabled, if it was disabled |
| `false` | created disabled | disabled, if it was enabled |

- Without an explicit state, an update keeps the state: `PutRule` sends the
  state the rule has (`DescribeRule` first), and `UpdateEventSourceMapping`
  does not send `Enabled`. A trigger that is `DISABLED` in AWS stays disabled,
  and the deploy logs a warning with its name. The recoverable verification
  accepts any state. One exception, in the recoverable mode only: a mapping
  draft-deploy owns that a rollback disabled is enabled again.
- With an explicit state, every deploy applies it, whoever created the trigger
  and whatever state it has, and logs no warning: `PutRule` and
  `UpdateEventSourceMapping` send it. The recoverable verification requires it.
- A rollback of the recoverable mode puts back the state of a mapping the
  deploy enabled or disabled. EventBridge rules are not rolled back (see
  `Undoer`), their state included.
- `plan` compares the state only when the event sets it: field `enabled` of a
  mapping, field `state` (`ENABLED`, `DISABLED`) of a rule.

## Version skew

A manifest with `skipped` has a different hash than the same one without it. An
executor from before this field recomputes the hash and refuses the package,
instead of reading the skipped function as one to delete.
