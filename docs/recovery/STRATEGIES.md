# Rollout strategies (recoverable mode)

Recoverable mode only. The classic path (no `--state-table` / `--package-bucket`) is unchanged: it refuses the
rollout FLAGS below (pattern F15) but IGNORES the `rollout` block of `service.pkl` with one warning line, so turning the
recoverable mode off keeps working for a service that declares its strategy.

## Strategies

| Strategy | What runs | Default |
|---|---|---|
| `direct` | preflight, alias 100%, final pings (3, 3 s apart), no metrics window. Optional `watch`. | dev, feature |
| `canary` | preflight, ONE step (`[10]`), ONE metrics window for the whole service, 100%. Hold = metrics delay + window = 120 s, bake 0. | prod and every other stage |
| `gradual` | preflight, steps (`[10, 50]`), a window per step, 100%, bake. Prod defaults: step 180 s, bake 180 s, window 120 s, delay 60 s. | explicit only |

An unknown strategy (flag or pkl) is an ERROR (it used to run `gradual` silently).

## Configuration and precedence

`flag > service.pkl rollout block > default of the stage`.

| `service.pkl` `rollout.` | Flag | Notes |
|---|---|---|
| `strategy` | `--rollout direct\|canary\|gradual` | |
| `steps` | `--rollout-steps` | canary: exactly one; a trailing 100 is implicit |
| `stepSeconds` | `--rollout-step-seconds` | hold of each step (canary: the shared hold) |
| `bakeSeconds` | `--rollout-bake-seconds` | gradual only |
| `watchSeconds` | `--rollout-watch-seconds` | direct only (`direct + watch`) |
| `evaluationSeconds`, `metricsDelaySeconds` | `--rollout-evaluation-seconds`, `--rollout-metrics-delay-seconds` | |
| `pingIntervalSeconds`, `pingSpacingSeconds` | | hold/watch pings (30 s); direct final pings (3 s) |
| `errorThreshold`, `minInvocations` | `--rollout-error-threshold`, `--rollout-min-invocations` | |
| `concurrency` | `--concurrency` | 1..25, default 10 |
| `parallelDeploys` | `--parallel-deploys` | rate limiter, see RATE-LIMIT.md |

A setting that does not apply to the strategy (steps with `direct`, bake with `canary`) is an error. A pkl value meant for another strategy is ignored when `--rollout` overrides the pkl strategy.

## Minimums per stage

- prod (and any stage that is not `dev` or `feature`), strict: evaluation window >= 60 s, metrics delay >= 60 s, hold >= delay + window, bake and watch zero or >= delay + window.
- dev and feature, relaxed: window >= 1 s, same hold rule, but no single wait above 60 s and at most 120 s of checks in total (steps x hold + bake + watch). `canary` IS allowed there (hold <= 60 s) so its path can be tested. Dev defaults: canary delay 30 s + window 30 s (hold 60 s); gradual step 45 s.

## Healthcheck

`direct` needs none in dev and feature. `canary` and `gradual` need one at any stage. In prod (and any other strict stage) EVERY function needs one, `direct` included. A function without one is an input error raised before `prepare` and before any AWS call. `allowUnsafeDeploy: true` on the function is the exception in all cases.

## Low traffic

A function is LOW when its baseline has no datapoints or fewer invocations than `minInvocations`
(`strategy.ClassifyTraffic`, the rule `alias.Controller.Baseline` persists in `FunctionRow.TrafficClass`).
A function with no recorded class (new alias) counts as low. `strategy.Build(rollout, traffic)` returns the `Plan`:

- canary/gradual and EVERY function low (or none): the plan is `direct`, no window (`Degraded`, with a reason).
- at least one function with traffic: stages hold once for the service with a window; low functions are judged by the healthcheck only.
- direct with watch: the window exists only if some function has traffic.

The executor consumes `strategy.Resolver` (`Default{}`) with `Input{Config, Traffic}`.
