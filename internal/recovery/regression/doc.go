// Package regression holds REG-1: the guard that a deploy WITHOUT the
// recoverable-deploy flags (--state-table, --package-bucket, --request-id) does
// exactly what origin/main does.
//
// How it works. The harness (harness_test.go) builds a deployer.Deployer through
// the only seam main offers, deployer.New(aws.Config), with an aws.Config whose
// HTTPClient is an in-process AWS endpoint. That endpoint records every AWS call
// (service, operation, normalized parameters) in order and serves Lambda from the
// B1 fake (internal/recovery/testkit/fakes). Event source mappings, function
// policies and EventBridge rules are small stateful stand-ins in the harness.
// CloudWatch is answered by an SDK middleware that records the typed
// GetMetricStatistics input (Namespace, MetricName, Period, Statistics,
// Dimensions, window length) and serves scripted Errors/Invocations sums.
// The scenarios (scenarios_test.go, scenarios_more_test.go) run Deployer.Deploy
// and compare the recorded sequence plus the DeployResult and error with the
// golden files in testdata/golden, captured by running the SAME harness on
// origin/main (testdata/golden/MAIN_SHA).
//
// Regenerating the golden from a main SHA:
//
//	internal/recovery/regression/regen-golden.sh <main-sha>
//
// The script checks the SHA out in a separate worktree, copies in only the
// harness and the Lambda fake (lambda.go, invoke.go, doc.go: no repo imports,
// the script refuses otherwise) as untracked files, and runs with MAIN'S OWN
// go.mod/go.sum, so the golden is "main's code with main's AWS SDK". A wire change
// caused by an SDK bump in a branch therefore shows up as a diff instead of being
// baked into the golden. Never commit in that worktree.
//
// Naming: TestNoFlagsDeployMatchesMain covers deployer.Deploy. The flags layer
// (actions/deploy.Exec) is covered by EXEC-SEAM (DEV-893), which BLOCKS the final
// PR feat/recoverable-deploys -> main together with this one.
//
// What this test does and does not prove.
//   - It proves that, for these scenarios, deployer.Deployer makes the same AWS
//     calls and returns the same results as main. Some scenarios use
//     DefaultRolloutConfig() (shortened only in Interval and Bake) with datapoints
//     at the exact 0.75% error-rate threshold and at MinInvocations (49/50), so the
//     shipped defaults are pinned.
//   - Import graph (recovery_off_test.go, with and without -tags faultinject): only
//     internal/actions/... and cmd/... may import internal/recovery/...
//     (TestRecoveryImportersAreAllowlisted), and the default deploy path does not
//     depend on it at all (TestDefaultDeployPathDoesNotDependOnRecovery). Those
//     importers must use it only behind recovery.Resolve(...).Enabled(); a graph
//     test cannot check that part, so it stays a review item until EXEC-SEAM.
//   - It does NOT test the flags layer. actions/deploy.Exec cannot be run here: it
//     loads real AWS credentials, calls STS, shells out to pkl and builds Go
//     binaries, and main has no injection point for any of it. Until a seam in Exec
//     exists (task EXEC-SEAM, a separate PR), nothing here exercises "Exec with
//     empty flags", so a pass against rd/integration-preview does NOT validate G1
//     (the wiring of --state-table/--package-bucket/--request-id into Exec). What
//     the flag layer gets today: TestResolveWithoutRecoveryConfigIsDisabled (an
//     unset or empty configuration resolves to "off", no error) and the import
//     graph test.
//
// The 79.1% statement coverage of internal/deployer (go test -coverpkg) is a
// number about the deployer only; it says nothing about Exec.
//
// Not covered (no way to exercise it without touching production code, or not
// modelled by the harness):
//   - actions/deploy.Exec as a whole: HTTP API reconcile, IAM role ensure, SSM
//     resolution, PKL evaluation, build, parallel deploys, summary, DryRun.
//   - Log lines (Logf) are not compared.
//   - deployer.waitForActive on a function that stays Pending (the fake creates
//     functions Active) and the non-ready polling of provisionedPollSleep.
//   - deployer.ensureAlias (unused in main), GoArch, and the real-time defaults of
//     DefaultRolloutConfig (minutes between steps): scenarios pass a fast policy.
//   - CloudWatch is answered by middleware, so its CBOR wire encoding is not
//     compared; the typed input is.
//   - Concurrent multi-function ordering (Deploy is per function).
//   - Kinesis sync (events.go) only partly: the create and update paths run, the
//     rest of its option handling does not.
//   - alias_retry.go: aliasOutputMatches and aliasStateFromOutput are only
//     exercised for the plain "applied then throttled" case, not for split-weight
//     or mismatching observations.
//   - ObserveRole (about 65%): the missing-function, missing-alias and
//     split-alias cases run; errors reading the function or alias do not.
//   - Log retention failure paths (loggroup.go): only the success path runs; a
//     missing log group and a failing PutRetentionPolicy do not.
//   - syncTags: set and unchanged tags run; tag removal and the failures of
//     ListTags/TagResource/UntagResource only partly.
//   - Error-rate boundary: only the values listed above; no case exercises
//     a mix of Errors and Invocations datapoints from several periods.
package regression
