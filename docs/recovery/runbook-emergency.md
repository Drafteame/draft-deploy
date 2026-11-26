# Runbook: emergency, move the alias by hand and then `adopt`

Audience: the on-call person who has to bring a service back **now** and cannot wait for `rollback`. Nothing here is run
by an agent or by CI on its own: every command is typed by a human, in order, and each step has a check before the next.

Source of truth: SPEC "Deploy urgente con drift" (last row: "only going back is needed and the system does not answer:
move the alias by hand and run `adopt` afterwards"), SPEC "Adoptar" and "Tomar el control" (takeover), and the code
(`cmd/commands/adopt`, `internal/recovery/recover/adopt*.go`, `internal/recovery/run/result.go`).

> **Scope of this version.** It documents what works in the tree it was written against: `status`, `takeover`, `adopt` and
> `deploy --adopt-drift --reason`. `rollback` (R4, PR #76) and `resume` (R3, PR #77) exist in `cmd/commands/` only as
> **stubs that return `ErrNotImplemented`**: until those PRs land they cannot be used, and when they do **see their
> runbooks**, because they are the preferred way out (section 1). Every `draft-deploy` command below
> is checked against the real command tree by `internal/recovery/docs/runbook_emergency_test.go`, so a renamed or removed
> flag breaks a test instead of this page.

Legend:

- **READ** = reads only, safe to repeat.
- **MUTATES** = changes AWS or the state table. One at a time, only after the checks above it passed.

## 1. When NOT to use this runbook

Prefer, in this order:

1. `draft-deploy rollback` (R4, a stub today) when the service is BLOCKED by a deploy and the baseline is still good: it
   goes back with the ledger, the lease and the telemetry. See its runbook when it is available.
2. `draft-deploy resume` (R3, a stub today, not merged: PR #77) when the block says the deploy can continue (`AWS_ERROR`,
   `AWS_RESULT_UNKNOWN`...). With contract-14 (PR #80, `Op.ReleaseSHA`, decision H2) `resume` will **refuse without writing anything** if
   `GITHUB_SHA` differs from the operation's `ReleaseSHA`, and its message says from which SHA to run it. If that SHA cannot be
   reproduced, the way out is `rollback` (R4) or `adopt` (R5, this runbook). This arrives with #77/#80; it is not in this tree.
3. `draft-deploy deploy --adopt-drift --reason "..."` when the service is free, AWS has drift and what AWS holds is what you
   want to keep. It is the same adoption plus a deploy in one run (section 8).

Use this runbook only when going back to a known good version is urgent and the tool cannot do it (the state table is
unreachable, `rollback` is not available yet, the run that holds the service is gone, or the system is down and every minute
counts).

MVP decision (Nico): a plan whose `DELETE` was cut at a re-executable step and whose close is FAILED (`PREFLIGHT`,
`VALIDATE_*`, `ENSURE_IAM`, `RECONCILE_HTTP_API`, `SYNC_TRIGGERS`) leaves the service **BLOCKED**, not FAILED. The way out is
`rollback` (R4) or `adopt` (this runbook, R5): there is no automatic close. This comes with contract-14 (PR #80, 9b15eaf),
which is **not merged yet**. Moving an alias by hand is a change outside the ledger: `adopt` is what makes draft-deploy aware of it afterwards.

## 2. Hard rules

- **Never move an alias while a deploy holds a live reservation of the service.** The deploy keeps writing to the same
  alias and the two writers corrupt each other (a rollout step can move the alias back to the bad version after you
  moved it). "Live" means `status` shows `Reservation:` with `expires at` in the future. Wait until it says `expired at`
  (at most 5 minutes after the last renewal, `store.LeaseDuration`), or cancel the run in GitHub and wait the same.
  An expired lease is not proof that the run ended: also check in GitHub Actions (repository, workflow runs for the
  service) that the run named in `Reservation:` is completed, and re-read `status` right before the alias move.
- Do not print the environment of a function. The commands below use `--query` so no environment value reaches your
  terminal or your ticket.
- One function at a time. A service with several functions needs sections 4 to 6 for each of them.
- Write down what you did (ticket or channel): the previous alias target, the new one and the time. `adopt` records the
  reason and the actor, not the previous target.

## 3. Variables and checks (all READ)

```bash
export AWS_PAGER=""                        # no pager
export AWS_PROFILE=<profile-of-the-account>
export REGION=<region>                     # the region of the service, not the shell default
export AWS_REGION="$REGION"                # status, adopt and deploy resolve the region from here (or the profile)
export SERVICE=<service-name>
export STAGE=<stage>
export FUNCTION=<lambda-function-name>     # as shown in the console or service.pkl
export ALIAS=live                          # the default; adopt --alias must match if the service uses another
export STATE_TABLE=<state-table>           # DRAFT_DEPLOY_STATE_TABLE of the pipeline
export PKG_BUCKET=<package-bucket>         # DRAFT_DEPLOY_PACKAGE_BUCKET of the pipeline
```

Every `aws` command carries `--region "$REGION"`: a wrong region answers "not found" for something that is alive elsewhere.
`draft-deploy` does not read `$REGION`: `status`, `adopt` and `deploy` take the region of the AWS config (`AWS_REGION` or the
profile). That is why `AWS_REGION` is exported above and why `status` and `adopt` carry `--region "$REGION"` too (`deploy` has no
`--region` flag: it relies on `AWS_REGION`). In `adopt`, `--region`
only changes which state row (partition key) is read: the Lambda, DynamoDB and S3 clients still use the region of the AWS config.

Permissions the operator needs (a role that lacks one fails with `AccessDenied`; read the error, do not retry blindly):

- Lambda: `GetAlias`, `ListVersionsByFunction`, `GetFunctionConfiguration`, `UpdateAlias` (the last one only to move the
  alias). For `adopt` (it observes): `GetFunction`, `GetFunctionConcurrency`, `GetProvisionedConcurrencyConfig`,
  `GetFunctionEventInvokeConfig`, `ListTags`, plus the Lambda reads above.
- DynamoDB on the state table: reads, writes and transactions (`GetItem`, `Query`, `PutItem`, `UpdateItem`, `TransactWriteItems`).
- S3 on the package bucket: `GetObject` and `PutObject` on `baselines/*`, `GetObject` on `packages/*`, and `s3:ListBucket` on the
  bucket (without it a missing object answers `AccessDenied` instead of `NotFound` and adopt degrades to "the baseline cannot be
  read"); for section 11 also `ListBucketVersions`, `DeleteObject` and `DeleteObjectVersion`.
- KMS (`Decrypt`, `GenerateDataKey`) on the key, if the state table or the bucket uses a customer managed key.
- STS `GetCallerIdentity` (needs no policy).
- GitHub token (BLOCKED service only): `actions: write`, because adopt may **cancel** the blocked run (section 7).

1. Who you are and where (stop if the account is not the intended one):

   ```bash
   aws sts get-caller-identity --region "$REGION" --query '[Account,Arn]' --output text
   ```

   Expected: `<12-digit-account-id>	arn:aws:sts::<account>:assumed-role/<role>/<session>`.

2. What draft-deploy thinks (READ; it reads the state table only, never Lambda):

   ```bash
   draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
   ```

   Expected, a service blocked by drift (fields vary):

   ```text
   Service:      <service> (stage <stage>, account <account>, <region>)
   Availability: BLOCKED
   Generation:   3
   Reservation:  owner <run>/<attempt>/<exec-id>, run <run>/<attempt>, epoch 5, expired at 2026-01-01T12:00:00Z
   Operation:    op-<id> DEPLOY, BLOCKED, direction FORWARD, phase OBSERVING
   Blocked:      AWS no longer matches what was recorded (drift): someone changed the functions outside draft-deploy
   Next:         draft-deploy adopt --service-name <service> --stage <stage> --reason "<why>"
   ```

   (`phase RECONCILING` appears only after a takeover.) Read it like this, and decide before touching AWS:

   | `Availability` | `Reservation` | What it means for this runbook |
   |---|---|---|
   | `AVAILABLE` | none | Nobody holds the service. You may move the alias, then adopt (an emergency change by hand). |
   | `BLOCKED` | `expired at ...` | Safe to move the alias. `adopt` will take the reservation over (needs `GITHUB_TOKEN`, section 7). |
   | `BLOCKED` | `expires at ...` (future) | **Wait.** The run that blocked it may still be alive. Re-run `status` until it says `expired`. |
   | `BUSY` | `expires at ...` (future) | A deploy is running. `adopt` refuses a BUSY service. Do **not** move the alias: wait for it. |
   | `BUSY` | `expired at ...` | The deploy probably died holding the service. In this tree **nothing closes it**: `adopt` only starts from BLOCKED or AVAILABLE and refuses BUSY (exit 3) however old the lease is. The way out is `takeover` and then `resume` or `rollback` (R3/R4, stubs today). Until they exist: escalate. If the damage is live, you may move the alias (section 5) only after verifying in GitHub that the run named in `Reservation:` is completed; the service then **stays BUSY** and is closed later by `resume`/`rollback`. |
   | `not registered` | none | The service was never deployed in recoverable mode: there is nothing to adopt. |

   `status` does not check AWS. For the real alias, use section 4.

   **`not registered` can also mean the wrong region**: `status` resolves the state row from the AWS region. Check
   `echo "$AWS_REGION"` and the account of step 1 before concluding that there is nothing to adopt.

   **If `status` fails** (the state table is down or unreachable: the SPEC "DynamoDB down" case) you cannot read the
   reservation, so verify it from the outside before touching anything:

   1. In GitHub Actions, check that no deploy of this service is running. If one is, cancel it and wait 5 minutes (a
      cancelled run stops renewing its lease), then confirm it shows as completed.
   2. Move the alias by hand (section 5) and check stability (section 6).
   3. When the table is back, run `status`; then `adopt` (section 7). An **AVAILABLE** service needs no GitHub at all. A
      **BLOCKED** one does: with GitHub down `adopt` cannot take it over, and this tree has no manual confirmation. Wait
      for GitHub or escalate.

## 4. Find the good version and the bad one (all READ)

1. Where the alias points today, and its revision (you need `RevisionId` in step 5.2):

   ```bash
   aws lambda get-alias --region "$REGION" --function-name "$FUNCTION" --name "$ALIAS" \
     --query '{Version:FunctionVersion,Routing:RoutingConfig,RevisionId:RevisionId}' --output json
   ```

   Expected, one version with all the traffic:

   ```json
   { "Version": "8", "Routing": null, "RevisionId": "<uuid>" }
   ```

   If `Routing` has `AdditionalVersionWeights` (for example `{"9": 0.1}`) a gradual rollout is in progress: the primary
   `Version` gets `1 - sum(weights)` of the traffic. `adopt` refuses that split (section 6), so step 5 must also clear it.

2. The published versions, newest last (no environment, no code):

   ```bash
   aws lambda list-versions-by-function --region "$REGION" --function-name "$FUNCTION" \
     --query 'Versions[?Version!=`"$LATEST"`].{Version:Version,LastModified:LastModified,CodeSha256:CodeSha256,Description:Description}' \
     --output table
   ```

   (`"$LATEST"` is a JMESPath JSON literal; the CLI v2 paginates by itself.) Expected: one row per published version. The last good version is the one that served traffic before the bad deploy:
   check `LastModified` against the incident time, the `Description`, and the previous generation's deploy in CI. Do not
   guess: if two versions fit, ask who deployed. Version `N` below is the good one and `M` the bad one.

3. Is the good version healthy? It must exist and be `Active` (READ, no environment):

   ```bash
   aws lambda get-function-configuration --region "$REGION" --function-name "$FUNCTION" --qualifier "$GOOD_VERSION" \
     --query '{Version:Version,State:State,LastUpdateStatus:LastUpdateStatus,CodeSha256:CodeSha256}' --output json
   ```

   Expected: `{"Version":"<N>","State":"Active","LastUpdateStatus":"Successful","CodeSha256":"<sha>"}`.
   Export the version **before** running the command above, and the revision of 4.1 before section 5:

   ```bash
   export GOOD_VERSION=<N>                    # numeric, e.g. 7: never $LATEST, never the bad version
   export ALIAS_REVISION_ID=<RevisionId of 4.1>
   ```

   Versions are **per function**: every function has its own `GOOD_VERSION` and `ALIAS_REVISION_ID`. Re-export both for each.

## 5. Move the alias by hand (MUTATES, one function at a time)

Preconditions: section 3 says it is safe (no live reservation) and section 4 gave you `GOOD_VERSION`.

1. Save the "before" in your notes: the output of 4.1 (`Version`, `Routing`, `RevisionId`). Check the target: `GOOD_VERSION`
   must be a **number**, different from the bad version `M`, and **never `$LATEST`** (a fake or a careless call accepts it,
   and the alias would then follow every future update of `$LATEST`). Re-read `status` now (section 3) and confirm in GitHub
   that the run of the reservation ended.

2. Point the alias at the good version with **one version and weight 1** (an empty `AdditionalVersionWeights` removes any
   split). `--revision-id` makes the call fail with `PreconditionFailedException` if someone moved the alias since you
   read it (that is the signal to stop and look again):

   ```bash
   aws lambda update-alias --region "$REGION" --function-name "$FUNCTION" --name "$ALIAS" \
     --function-version "$GOOD_VERSION" \
     --routing-config '{"AdditionalVersionWeights":{}}' \
     --revision-id "$ALIAS_REVISION_ID"
   ```

   Expected: a JSON with `"FunctionVersion": "<N>"`, a new `RevisionId`
   and no `RoutingConfig` weights.

3. Check it (READ):

   ```bash
   aws lambda get-alias --region "$REGION" --function-name "$FUNCTION" --name "$ALIAS" \
     --query '{Version:FunctionVersion,Routing:RoutingConfig}' --output json
   ```

   Expected: `{"Version":"<N>","Routing":{"AdditionalVersionWeights":{}}}` or `"Routing":null`: both mean weight 1 on `N`.
   Anything else: do not run `adopt`; repeat step 2 or stop and ask.

   If the alias has **provisioned concurrency**, the update can take longer than usual or fail while Lambda moves it: read
   the error, do not retry blindly, and check 5.3 before the next attempt.

4. Repeat 4.1 to 5.3 for every other function of the service, with its own `GOOD_VERSION` and `ALIAS_REVISION_ID`. Triggers (HTTP API, SQS, schedules) bind to the alias, so
   moving the alias is enough; nothing else is touched.

## 6. Verify that AWS is stable (READ)

`adopt` reads AWS (it never changes Lambda) and refuses a service that is moving: every function must be `Active` or
`Inactive` with no update in progress and **two consecutive observations must agree**. It retries 5 times, 10 seconds
apart, and then fails with `AWS is not stable enough to adopt`.

```bash
aws lambda get-function-configuration --region "$REGION" --function-name "$FUNCTION" \
  --query '{State:State,LastUpdateStatus:LastUpdateStatus}' --output json
```

Expected: `{"State":"Active","LastUpdateStatus":"Successful"}` for every function. Decide with this table:

| Answer | What to do |
|---|---|
| `Active` + `Successful` | Go on. |
| `Pending` or `InProgress` | Wait a minute and read again. `adopt` waits a little by itself. |
| `Inactive` | Accepted by `adopt` (an idle function in a VPC). |
| `Failed` (either field) | `adopt` refuses at once: `function ... is ... (last update Failed): fix it before adopting`. This is `$LATEST` (a failed code or configuration update): get it out of `Failed` with a successful update of `$LATEST` (it does not change the alias or the traffic), then read again. Outside this runbook. |

`adopt` also refuses (`the observation cannot be a baseline`) a function with no alias, with an alias that serves no
version, or with an alias that still **splits traffic**: that is why step 5.2 clears the weights. It does not look at
anything it was not told about: only the functions of the current baseline (and of the blocked deploy's package) are
observed. A function somebody created by hand outside the service is not recorded.

## 7. Run `adopt`

Requirements, checked **before** any AWS call (a missing one fails immediately and nothing is written):

| Need | Where it comes from | If missing |
|---|---|---|
| `--reason "..."` | You: why and what you did, one line (at most 512 bytes, at least one visible character) | `invalid adopt request: --reason is required` |
| the actor | `GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR`: a GitHub login (letters, digits, `-`, `_`, optional `[bot]`) | `adopt needs who adopts: GITHUB_ACTOR is not set` |
| the process identity | `GITHUB_RUN_ID` and `GITHUB_RUN_ATTEMPT` (positive integers), or `--run-id` / `--run-attempt` | `adopt needs --run-id and --run-attempt` |
| the recoverable mode | `--state-table` and `--package-bucket` (or `DRAFT_DEPLOY_STATE_TABLE`, `DRAFT_DEPLOY_PACKAGE_BUCKET`) | `recoverable mode is not active: set --state-table and --package-bucket ...` |
| `GITHUB_TOKEN` (or `GH_TOKEN`) | Only for a **BLOCKED** service: adopt asks GitHub whether the blocked run ended, and **cancels it if it is still running** (it then waits up to 2 minutes; if the run does not end: exit 3, `still running`). That mutates GitHub: the token needs `actions: write`. Also `GITHUB_REPOSITORY` (or `--repo owner/name`) | `a BLOCKED service is taken over only after GitHub confirms its run ended: a GitHub token is required` |
| an expired reservation | Only for BLOCKED: `status` shows `expired at` (at most 5 minutes after the run stopped) | exit 3, `lease has not expired yet` |
| a service that is not BUSY | `status` | exit 3, `the service is held by operation ...` |

**Who signs.** The actor comes from the environment. In the CI workflow it is the person who triggered the run (a re-run
by someone else is theirs). **From a laptop nothing verifies it**: anyone with AWS credentials can export any login, so the
signature is trustworthy only in CI. If you must run it from a laptop, export **your own** login, say so in `--reason`
("from laptop"), and record it in the ticket. Do not export somebody else's.

From a laptop there is no CI run, but the run id is **not** free text. For a BLOCKED service `adopt` takes the reservation
(takeover) **before** it observes or validates anything, and the reservation is written in the name of `GITHUB_RUN_ID`. So:

- Use a **real, COMPLETED** run id of the **same** `GITHUB_REPOSITORY`, different from the blocked run (for example a finished
  `workflow_dispatch` run). An invented id fails with `cannot confirm that the previous run ended: run attempt not found`; the
  blocked run's own id fails with `the lease belongs to this same run attempt`.
- **A failure after the takeover costs time.** If anything fails later (a canary not cleared, a function `Failed`, unstable AWS,
  an orphan baseline) the service stays BLOCKED and the reservation stays in the name of **your** run id for 5 minutes. An
  immediate retry exits 3 with `lease has not expired yet`; after 5 minutes the same run id exits 3 with `the lease belongs to
  this same run attempt` **forever**. Every retry needs **another** real, completed run id.
- Therefore complete sections 5 and 6 **in full** before running `adopt`.

For an AVAILABLE service no takeover happens and the run id only needs to be a positive integer.

```bash
export GITHUB_ACTOR=<your-github-login>
export GITHUB_RUN_ID=<run-id>          # a REAL, COMPLETED run id of GITHUB_REPOSITORY, not the blocked one; see above
export GITHUB_RUN_ATTEMPT=1
export GITHUB_REPOSITORY=<owner>/<repo>
# GITHUB_TOKEN must already be in your environment for a BLOCKED service. Do not echo it, do not paste it in the ticket.

draft-deploy adopt --service-name "$SERVICE" --stage "$STAGE" --alias "$ALIAS" --region "$REGION" \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET" \
  --reason "alias moved by hand to v$GOOD_VERSION after <incident>, see <ticket>"
```

The error of a failed `adopt` may be printed twice on stderr (cosmetic). Useful flags: `--alias` (default `live`), `--operation` (adopt this operation instead of the active one; a final one is
refused), `--account`, `--region`, `--profile`.

Expected on success (stdout), for a BLOCKED service:

```text
Adopted operation op-<id> of <service>/<stage>: what AWS holds is now generation 4 (s3://<bucket>/baselines/<service>/<stage>/4.json), 1 function(s). The service is free.
```

For an AVAILABLE service the first words are `Adopted ADOPT operation op-<id>`. Warnings go to stderr as `warning: ...`
(for example "the baseline of generation 3 cannot be read"); they never contain values. Exit code 0.

Check it (READ):

```bash
draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET"
```

Expected: `Availability: AVAILABLE`, `Generation:` the previous one plus 1, `Reservation:  none`, `Operation:    none`.
Then re-run 5.3 and 6: the alias must still point at `GOOD_VERSION` (adopt does not touch Lambda).

## 8. The same thing, with a deploy: `deploy --adopt-drift --reason`

Run it from the checkout of the service repository: `--service-name` is resolved by searching the git root for the `service.pkl`
that declares it. When the alias is already where you want it, the service is **free**, and the next thing is a deploy (a fix), one run does
both: it observes AWS, and **only if AWS differs from the baseline** adopts it (an ADOPT operation of its own) and deploys on
top.

```bash
draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET" \
  --request-id "<new-request-id>" --adopt-drift --reason "alias moved by hand to v$GOOD_VERSION after <incident>"
```

It needs the same actor and `GITHUB_RUN_ID` / `GITHUB_RUN_ATTEMPT` and the region of the AWS config (`AWS_REGION`). The SPEC
adds that in **prod** `--adopt-drift` asks for approval and announces itself in Slack (that part lives in CI, not in this
command). Costs, from the SPEC and the code:

- If that deploy fails, the rollback returns to the **adopted** state (drift included), not to the last good state before.
- The adoption happens **before** the package is built: if the build or `prepare` fail afterwards, the drift stays adopted with
  no deploy.
- With no drift it adopts nothing (it logs `AWS matches the baseline: no drift to adopt`) and leaves one CANCELLED ADOPT row.
- A request id that already has an operation is a re-run: nothing is adopted.
- A BLOCKED service is not adopted by this flag: it exits 2 (`blocked`); close that operation first (section 7).
- A BUSY service exits 5.

## 9. What `adopt` does and does not do

Does:

- Observes AWS read-only until two photos agree, and writes the result as the **new baseline** of generation `N+1`
  (`baselines/<service>/<stage>/<N+1>.json`, write-once).
- In one transaction: `STATE` becomes AVAILABLE at generation `N+1` with the new baseline and no reservation; the operation
  becomes `ADOPTED` with the actor and the reason; an `ADOPT` step is recorded. All rows or none.
- A later `rollback` goes back to **this** adopted state.

Does NOT:

- Change Lambda: it never moves an alias, never touches `$LATEST`, code, configuration, concurrency or tags. If `$LATEST` holds
  the bad code, it still does; the next deploy overwrites it before publishing.
- Delete functions. A function that no longer exists in AWS is dropped from the baseline (it is only a record); a function
  in AWS that is not in the old baseline or the blocked package is not recorded.
- Store environment values. The baseline holds the environment **names** and the published `RevisionId` only.
- Cancel or touch a running deploy: a BUSY service is refused.
- Undo a FAILED operation: FAILED is final and changed no traffic; there is nothing to adopt and a new deploy is a new
  operation.

## 10. The request id of the original deploy

`adopt` closes the blocked operation as `ADOPTED`. A **re-run of the original deploy with the same request id** now ends
`ADOPTED`, exit code **3** ("this package is not the one in AWS"): it will not deploy again, on purpose. To deploy after an
adoption use a **new request id** (a new `DRAFT_DEPLOY_REQUEST_ID` or `--request-id`) and **prepare/build the package again**: a
package prepared before the adoption carries the old generation and is stale (`reauthorize` is a stub in this tree). Do not "Re-run failed jobs" in CI with the old id and expect a deploy.

## 11. If `adopt` says the baseline of the next generation already exists

> **WARNING: THIS SECTION IS REPLACED** when R5 is adapted to contract-13 (PR #78). Today (R5 at a98731c, `ErrAdoptBaselineExists`)
> the orphan blocks adoption and is deleted by hand as below. After contract-13 it is **FORBIDDEN** to delete a baseline that
> `STATE` references, and the orphan no longer blocks.

```text
recover: the baseline of the next generation already exists with other content (generation 4): s3://<bucket>/baselines/<service>/<stage>/4.json holds other content and is NOT referenced by STATE ...
```

An earlier `adopt` (or a close) wrote that object and died before closing. The object is **not** referenced by `STATE`, and
the baseline is write-once, so every new adoption with other content fails. Manual procedure (MUTATES S3, only after both checks):

1. Confirm that `status` shows the **previous** generation (`3` in the example) and no running operation: the object is
   `N+1`, so `STATE.Generation` must be `N`. If `STATE` already says `N+1`, it is not an orphan: stop.
2. List and, if versioning is on, take every version of it (READ):

   ```bash
   aws s3api list-object-versions --region "$REGION" --bucket "$PKG_BUCKET" --prefix "baselines/$SERVICE/$STAGE/<N+1>.json" \
     --query '{Versions:Versions[].VersionId,Markers:DeleteMarkers[].VersionId}' --output json
   ```

3. (If the earlier failure was a BLOCKED takeover, the run id rules of section 7 apply to the retry: another real,
   completed run id.) Delete that exact key (add `--version-id <id>` for each version of a versioned bucket), then run `adopt` again:

   ```bash
   aws s3api delete-object --region "$REGION" --bucket "$PKG_BUCKET" --key "baselines/$SERVICE/$STAGE/<N+1>.json"
   ```

   Expected: `{}` (or a `DeleteMarker` JSON on a versioned bucket). Never delete the object of generation `N` or lower: that one
   is the live baseline.

> **See contract-13 (DEV-896, PR #78).** It changes how baselines are keyed (by content). When it lands: this section is
> replaced (an orphan is no longer deleted by hand and stops blocking), the `.../<N+1>.json` URIs shown in sections 7, 9 and
> 11 change, and deleting a baseline that `STATE` references is **forbidden**. contract-13 has no reader for the old `<generation>.json`
> key, so services already onboarded in dev are **re-onboarded**. Until then the procedure above is the only way.

## 12. Errors and exit codes

`adopt` exits **0** (adopted), **3** (nothing taken: another process or run not confirmed; retry later) or **1** (anything
else). `deploy` (and `deploy --adopt-drift`) uses the exit codes of the recoverable deploy:

| Exit | Meaning | What to do |
|---|---|---|
| 0 | Done (adopt: adopted; deploy: SUCCEEDED). | Section 7 check. |
| 1 | Failed or invalid input: missing `--reason` / actor / run id / token, unstable AWS, an alias that splits traffic, a FAILED or final operation, a lost reservation. Nothing was written, except after a BLOCKED takeover (section 7): then the TAKEOVER step and the reservation in the name of your run id stay written. | Read the message and use sections 6 and 7. `adopt` with a lost reservation (`the reservation is not ours`): run `status` and start again. |
| 2 | BLOCKED. For `deploy --adopt-drift`: the service is blocked by a previous deploy. | `status`, then `adopt` (this runbook) or `rollback`. |
| 3 | `adopt`: another process holds the service, its lease has not expired, the blocked run is still running after the cancel, GitHub does not confirm its run ended (`run attempt not found`: wrong run id or repository), or the lease belongs to your own run id (use another completed run). `deploy`: the request ended without making this package live (ROLLED_BACK, ADOPTED, CANCELLED). | `adopt`: wait for `expired` and retry. `deploy`: use a new request id (section 10). |
| 4 | `deploy` only: an operation is still open and nobody runs it. | `status`, then `takeover` and `resume` (R3, a stub today). When `resume` ships (#77/#80) it refuses without writing if `GITHUB_SHA` is not the operation's `ReleaseSHA`: run it from the SHA its message names, or use `rollback` (R4) / `adopt` (R5) if that SHA cannot be reproduced. |
| 5 | `deploy` only: BUSY, another run holds the service. | Wait. Never move the alias meanwhile (section 2). |

## 13. Checklist for the person who follows this

1. `status`: not BUSY, reservation expired or none (section 3).
2. `get-alias` and `list-versions-by-function`: `GOOD_VERSION` chosen, "before" saved (section 4).
3. `update-alias` with weight 1 and `--revision-id`, then `get-alias` shows it (section 5).
4. `get-function-configuration`: `Active` and `Successful` for every function (section 6).
5. `adopt --reason`: output says `generation N+1` and exit 0 (section 7).
6. `status`: AVAILABLE, generation `N+1`, no reservation. The alias still points at `GOOD_VERSION`.
7. Next deploy: a new request id (section 10).
