# Runbook: emergency, move the alias by hand and then `adopt`

Audience: the on-call person who has to bring a service back **now** and cannot wait for `rollback`. Nothing here is run
by an agent or by CI on its own: every command is typed by a human, in order, and each step has a check before the next.

Source of truth: SPEC "Deploy urgente con drift" (last row: "only going back is needed and the system does not answer:
move the alias by hand and run `adopt` afterwards"), SPEC "Adoptar" and "Tomar el control" (takeover), and the code
(`cmd/commands/adopt`, `internal/recovery/recover/adopt*.go`, `internal/recovery/run/result.go`).

> **Scope of this version.** It documents `status`, `takeover`, `adopt`, `rollback`, `revert`, `resume` and
> `deploy --adopt-drift --reason` as they behave in this tree. `rollback` and `resume` are real commands and are the preferred way out
> (section 1); section 14 lists what they do that matters during an emergency. `reauthorize` is still one of the **stubs**
> (it returns `ErrNotImplemented`). Every `draft-deploy` command below
> is checked against the real command tree by `internal/recovery/docs/runbook_emergency_test.go`, so a renamed or removed
> flag breaks a test instead of this page.

Legend:

- **READ** = reads only, safe to repeat.
- **MUTATES** = changes AWS or the state table. One at a time, only after the checks above it passed.

## 1. When NOT to use this runbook

Prefer, in this order:

0. `draft-deploy revert` when the release **finished** (the deploy ended `SUCCEEDED`, every check passed) and turns out to be broken:
   `rollback` has nothing to go back from in that case, `revert` goes back to the versions of an earlier generation in one
   command, no console, no build (section 16, which also says what it does NOT revert).
1. `draft-deploy rollback` when the service is BLOCKED by a deploy and the baseline is still good: it
   goes back with the ledger, the lease and the telemetry (section 14).
2. `draft-deploy resume` when the block says the deploy can continue (`AWS_ERROR`,
   `AWS_RESULT_UNKNOWN`...). `resume` **refuses without writing anything** (no lease, no row, no AWS call) if `GITHUB_SHA` is not
   the operation's `releaseSha`, and its message says from which SHA to run it (section 14). If that SHA cannot be
   reproduced, the way out is `rollback` or `adopt` (this runbook).
3. `draft-deploy deploy --adopt-drift --reason "..."` when the service is free, AWS has drift and what AWS holds is what you
   want to keep. It is the same adoption plus a deploy in one run (section 8).

Use this runbook only when going back to a known good version is urgent and the tool cannot do it (the state table is
unreachable, `rollback` cannot run, the run that holds the service is gone, or the system is down and every minute
counts).

Design rule for a plan that deletes functions: if its `DELETE` step was cut at ANY re-executable step before validation (`PREFLIGHT`,
`VALIDATE_*`, `ENSURE_IAM`, `RECONCILE_HTTP_API`, `SYNC_TRIGGERS`; not only near the `DELETE`) and the close is FAILED, the service
stays **BLOCKED**, not FAILED. A deleted function cannot be brought back by the tool, so no automatic close is allowed. The ways out
are `rollback --accept-irreversible` (it refuses without that flag when the deploy deleted functions) or `adopt` (this runbook); there
is no automatic close (contract-14). Moving an alias by hand is a change outside the ledger: `adopt` is what makes draft-deploy aware
of it afterwards.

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
   | `BLOCKED` | any, the reason `MANUAL_INTERVENTION`, every step `CONFIRMED` (none `INTENT` or `UNKNOWN`) | The deploy was stopped from outside and no step is half done: nothing drifted, so **do not adopt**. `status` prints `Next:` with `resume` and `rollback`; either takes the reservation once it has expired (or at once after a takeover). Adopt is for `DRIFT`. |
   | `BLOCKED` | `expired at ...` | Safe to move the alias. `adopt` will take the reservation over (needs `GITHUB_TOKEN`, section 7). |
   | `BLOCKED` | `expires at ...` (future) | **Wait.** The run that blocked it may still be alive. Re-run `status` until it says `expired`. |
   | `BUSY` | `expires at ...` (future) | A deploy is running. `adopt` refuses a BUSY service. Do **not** move the alias: wait for it. |
   | `BUSY` | `Reservation:  none`, the operation `RUNNING` | The deploy was **interrupted at a clean cut** (a cancel or a stop signal that reached `draft-deploy` between steps) and released the reservation itself. `status` prints a `Next:` line with `resume` and `rollback`. Nothing is running. `resume` or `rollback` take it at once: no 5 minute wait and no `takeover` first. Check the aliases (section 5) before you decide which one. |
| `BUSY` | `expired at ...` | The deploy probably died holding the service. In this tree **nothing closes it**: `adopt` only starts from BLOCKED or AVAILABLE and refuses BUSY (exit 3) however old the lease is. The way out is `takeover` and then `resume` or `rollback` (section 14); `rollback` and `resume` take the turn themselves. If the damage is live, you may move the alias (section 5) only after verifying in GitHub that the run named in `Reservation:` is completed; the service then **stays BUSY** and is closed later by `resume`/`rollback`. |
   | `not registered` | none | The service was never deployed in recoverable mode: there is nothing to adopt. |

   A change to the configuration of `$LATEST` made in the console (memory, timeout, environment, ...) is not drift and does not block
   the service. The next deploy that publishes a version of that function overwrites it with the manifest, and the report warns
   `the $LATEST configuration of <function> differs from the manifest in: <fields>` (field names only, never values). If you need the
   console value to stay, put it in the service configuration before the next deploy.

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

   Measured against AWS: a `put-provisioned-concurrency-config` right after the alias moved (the PC is `IN_PROGRESS`) is
   rejected with HTTP 400 `InvalidParameterValueException`, with a changed and with the same value, and nothing changes. The
   recovery steps wait for `READY` before they change it and, if they still get that 400 while the PC is `IN_PROGRESS`, wait
   and retry; by hand, do the same (`aws lambda get-provisioned-concurrency-config ... --query Status`) instead of sending it
   right away. What AWS answers to a `delete-provisioned-concurrency-config` during `IN_PROGRESS` was not measured (see
   `provisioned_concurrency_put_during_in_progress` in `parity-runbook.md`).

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
| `--reason "..."` | You: why and what you did, one plain line (rules right below the table) | `recover: invalid adopt request: adopt needs a reason (--reason): ...` (or the message of the rule that failed) |
| the actor | `GITHUB_TRIGGERING_ACTOR`, else `GITHUB_ACTOR`: a GitHub login (letters, digits, `-`, `_`, optional `[bot]`) | `adopt needs who adopts: GITHUB_ACTOR is not set` |
| the process identity | `GITHUB_RUN_ID` and `GITHUB_RUN_ATTEMPT` (positive integers), or `--run-id` / `--run-attempt` | `adopt needs --run-id and --run-attempt` |
| the recoverable mode | `--state-table` and `--package-bucket` (or `DRAFT_DEPLOY_STATE_TABLE`, `DRAFT_DEPLOY_PACKAGE_BUCKET`) | `recoverable mode is not active: set --state-table and --package-bucket ...` |
| `GITHUB_TOKEN` (or `GH_TOKEN`) | Only for a **BLOCKED** service: adopt asks GitHub whether the blocked run ended, and **cancels it if it is still running** (it then waits up to 2 minutes; if the run does not end: exit 3, `still running`). That mutates GitHub: the token needs `actions: write`. Also `GITHUB_REPOSITORY` (or `--repo owner/name`) | `a BLOCKED service is taken over only after GitHub confirms its run ended: a GitHub token is required` |
| an expired reservation | Only for BLOCKED: `status` shows `expired at` (at most 5 minutes after the run stopped) | exit 3, `lease has not expired yet` |
| a service that is not BUSY | `status` | exit 3, `the service is held by operation ...` |

**Rules of `--reason`** (`recover.ValidateAdoptReason`, the same function for `adopt` and for `deploy --adopt-drift --reason`; it runs on the
raw value, before any AWS call, and a rejection writes nothing). The reason is rejected when it:

- is not valid UTF-8 (checked first);
- is empty or only whitespace;
- has any line break (`\n`, `\r`, U+2028, U+2029, U+0085), anywhere, including the ends: it must be one line;
- has any other control character (Unicode category Cc), anywhere;
- has any invisible formatting character (category Cf: bidi overrides and isolates, zero-width characters, BOM...), anywhere;
- is longer than 512 bytes (measured after trimming the surrounding spaces);
- has no visible character (no letter, number, punctuation or symbol).

Accents, emoji, CJK and normal spaces are accepted. Because the check is on the raw value, a trailing newline pasted from a file is rejected: pass the text
inline as in the examples.

**Who signs.** The actor comes from the environment. In the CI workflow it is the person who triggered the run (a re-run
by someone else is theirs). **From a laptop nothing verifies it**: anyone with AWS credentials can export any login, so the
signature is trustworthy only in CI. If you must run it from a laptop, export **your own** login, say so in `--reason`
("from laptop"), and record it in the ticket. Do not export somebody else's.

From a laptop there is no CI run, but the run id is **not** free text. For a BLOCKED service `adopt` takes the reservation
(takeover) **before** it observes or validates anything, and the reservation is written in the name of `GITHUB_RUN_ID`. So:

- Use a **real, COMPLETED** run id of the **same** `GITHUB_REPOSITORY`, different from the blocked run (for example a finished
  `workflow_dispatch` run). An invented id fails with `cannot confirm that the previous run ended: run attempt not found`; the
  blocked run's own id fails with `the lease belongs to this same run attempt`.
- **A failure after the takeover costs time.** If anything fails later (a stage not cleared, a function `Failed`, unstable AWS,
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
Adopted operation op-<id> of <service>/<stage>: what AWS holds is now generation 4 (s3://<bucket>/baselines/<service>/<stage>/4-<sha256>.json), 1 function(s). The service is free.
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

## 8b. Removing IAM permissions: `deploy --allow-iam-removal --reason`

A normal deploy only **adds** IAM permissions: if the plan removes one, it is refused before anything is written (exit 2,
`UNSUPPORTED_CHANGE`), because a rollback returns to old code that shares the role. To remove, first deploy the code that no
longer uses the permission, then run a **separate** deploy that only removes:

```bash
draft-deploy deploy --service-name "$SERVICE" --stage "$STAGE" --profile "$AWS_PROFILE" \
  --state-table "$STATE_TABLE" --package-bucket "$PKG_BUCKET" \
  --request-id "<new-request-id>" --allow-iam-removal --reason "s3:PutObject unused since v12"
```

- Only in the recoverable mode (it needs `--state-table` and `--package-bucket`, like every flag of this family); outside it the
  command refuses before any AWS call.
- `--reason` is required (one plain line, at most 512 bytes). It is written to the CI log with the actor; the ledger does not
  store it. It cannot be combined with `--adopt-drift`.
- The deploy may not change code or configuration, nor add permissions: it is refused (exit 2) if it does. The service needs a
  managed role.
- If it goes wrong, fix it with a normal deploy that adds the permission back.

## 9. What `adopt` does and does not do

Does:

- Observes AWS read-only until two photos agree, and writes the result as the **new baseline** of generation `N+1`
  (`baselines/<service>/<stage>/<N+1>-<sha256>.json`, content-addressed, see section 11; it never overwrites an object).
- In one transaction: `STATE` becomes AVAILABLE at generation `N+1` with the new baseline and no reservation; the operation
  becomes `ADOPTED` with the actor and the reason; an `ADOPT` step is recorded. `STATE` keeps the exact key (`baselineRef`) and its hash
  (`baselineSha256`). All rows or none.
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
package prepared before the adoption carries the old generation and is stale (`reauthorize` is a stub in this tree and returns `ErrNotImplemented`). Do not "Re-run failed jobs" in CI with the old id and expect a deploy.

## 11. The baseline: content-addressed key, orphans and integrity errors (contract-13)

**Key.** A baseline is stored at `baselines/<service>/<stage>/<generation>-<sha256>.json`, where `<sha256>` is the lowercase hex SHA-256
of the document bytes. The same content is the same key; other content for the same generation is another key. Nothing is ever overwritten,
so there is no "baseline of the next generation already exists with other content" error any more, and **there is nothing to delete by hand**.

**Where the key comes from.** Every reader (deploy drift check, `resume`, `rollback`, `adopt`, `status`) takes the key from `STATE`:
`baselineRef` (the exact S3 URI) and `baselineSha256` (the hash the bytes must have). Nobody builds the key from a generation and nobody
lists `baselines/` to find "the latest". `status` does **not** print them in this tree (it shows the generation, not the baseline key); `adopt` prints the key it just wrote. Do not
try to find "the live baseline" by looking in S3: the only source is the `STATE` row.

**Orphans are harmless.** If a run wrote a baseline and died before closing, the object stays in the bucket and **nothing references it**.
It blocks nothing (the next close of that generation, with the same or other content, just works) and nothing needs to clean it. Do not
delete it as part of an incident. **Never delete a baseline object that `STATE` references: it is the live baseline** and `rollback` and
every later deploy read it. (This section used to describe a manual `aws s3api delete-object` of an orphan; that procedure is gone
and must not be run.)

**Integrity error.** A reader refuses a baseline whose bytes do not hash to `baselineSha256`, whose key is not the one `STATE` names or
of another service or stage, whose document generation is not `STATE.generation`, or when `STATE` has a generation of 1 or more and an empty
`baselineRef` or `baselineSha256`. The error is never skipped and no other baseline is read instead:

- `deploy` and `resume` leave the service **BLOCKED** with reason `CHECK_FAILED` (`status` shows it);
- `rollback` refuses before taking the lease, writes nothing and exits 1 (the message names the baseline);
- `adopt` reads the old baseline only to know which functions to observe (best effort): the observation of AWS, not the old baseline, becomes the new
  one. If `STATE` has no baseline hash or the old baseline cannot be read, it warns on stderr (`warning: ...`) and goes on.

A baseline integrity error is not something to fix by editing S3 or `STATE` by hand: escalate. The way out of a BLOCKED service whose baseline cannot
be trusted is `adopt` (section 7), because it does not depend on the old baseline.

**Services onboarded with the old key.** There is no reader of the old `<generation>.json` key: it is rejected with `legacy baseline key ...
not supported since contract-13`. Such a service (only test data in dev) is re-onboarded: delete its `STATE`/`OP` rows and its `baselines/<service>/<stage>/`
objects in dev and onboard again. This is a dev-only reset, not an incident procedure, and only for rows like these: a service that went back to Serverless is
not reset by hand, it is marked with `exit` and brought back with `deploy --reonboard` (section 17).

## 12. Errors and exit codes

`adopt` exits **0** (adopted), **3** (nothing taken: another process or run not confirmed; retry later) or **1** (anything
else). `deploy` (and `deploy --adopt-drift`) and `resume` use the exit codes of the recoverable deploy (`run/result.go`); `rollback` uses the
same set plus **6** (the table below; `rollback` never returns 3). `revert` uses the table of `rollback` (section 16):

| Exit | Meaning | What to do |
|---|---|---|
| 0 | Done (adopt: adopted; deploy: SUCCEEDED). | Section 7 check. |
| 1 | Failed or invalid input: missing `--reason` / actor / run id / token, unstable AWS, an alias that splits traffic, a FAILED or final operation (a `deploy` that was definitely rejected before any alias moved ends FAILED with exit 1 and the service free: section 12.1), a lost reservation. Nothing was written, except after a BLOCKED takeover (section 7): then the TAKEOVER step and the reservation in the name of your run id stay written. | Read the message and use sections 6 and 7. `adopt` with a lost reservation (`the reservation is not ours`): run `status` and start again. |
| 2 | BLOCKED. For `deploy --adopt-drift`: the service is blocked by a previous deploy. | `status`, then `adopt` (this runbook) or `rollback`. |
| 3 | `resume`: the interrupted onboarding was finished but the package was not deployed. `adopt`: another process holds the service, its lease has not expired, the blocked run is still running after the cancel, GitHub does not confirm its run ended (`run attempt not found`: wrong run id or repository), or the lease belongs to your own run id (use another completed run). `deploy`: the request ended without making this package live (ROLLED_BACK, ADOPTED, CANCELLED). | `adopt`: wait for `expired` and retry. `deploy`: use a new request id (section 10). |
| 4 | `deploy` and `resume`: an operation is still open and nobody runs it. `rollback`: the lease was lost before the block could be written; the operation is still open. `revert`: the same; run `revert` again. | `status`, then `takeover` and `resume`, or `rollback`. `resume` refuses without writing if `GITHUB_SHA` is not the operation's `releaseSha`: run it from the SHA its message names, or use `rollback` / `adopt` if that SHA cannot be reproduced (section 14). |
| 5 | `deploy` and `resume`: BUSY, another run holds the service (or the previous run is not confirmed ended). This includes the loser of two first deploys of a just-migrated service (`onboarding: the service is already being onboarded by another run`): same answer as a busy STATE, re-run it. `rollback` and `revert`: the service is busy, nothing changed. | Wait. Never move the alias meanwhile (section 2). |
| 6 | **`rollback` and `revert` only**: the rollback closed `ROLLED_BACK` (the revert `SUCCEEDED`; every alias is back on its previous or target version) but at least one restored function failed its informative healthcheck. Nothing was moved again; the report names the functions. No deploy or resume path returns 6. | The service is rolled back and free. Look at the functions named, they are unhealthy on the previous version too. `--skip-healthcheck` (section 14) turns the check off. |

### 12.1 A deploy that fails before any alias moved

The Annex rows CH-06.1 (healthcheck), CH-06.3 (no healthcheck), CH-06.4 (CloudWatch down while measuring) and CH-07.2 (missing
permission) say "Sola"/"Un clic": nothing to do but fix the cause and deploy again. The code matches that for the **definite**
failures below, when no `UPDATE_ALIAS` is CONFIRMED, INTENT or UNKNOWN in the ledger:

- the healthcheck of the new version failed (`PREFLIGHT`), or the service has low traffic and no healthcheck configured;
- CloudWatch could not be read while measuring the baseline, before anything was published;
- AWS rejected a call outright (`AccessDenied` or an invalid request) and the step is a single call.

The operation ends **FAILED** (`failReason` `VERIFIED_NOT_APPLIED`, exit **1**), the service is **AVAILABLE** and free, and the
generation and the baseline do not change. Fix the cause (permission, healthcheck, CloudWatch) and run a **plain new deploy**
(a new request id; the same request id answers with the stored FAILED result). Nothing to `adopt` or `rollback`. What an earlier
step of that run already applied is **not reverted**: the code and configuration of `$LATEST` and a published version may stay
changed, and the next deploy proceeds from what AWS holds.

What still **BLOCKS** (section 2 onwards): any uncertain result of a mutating step (UNKNOWN, lost answer, timeout, 5xx, throttling
that ran out), a multi-call step (`SYNC_TRIGGERS`, `RECONCILE_HTTP_API`, `ENSURE_IAM`) that failed, a function created and left broken,
an event source delivering to `$LATEST`, and any failure while an `UPDATE_ALIAS` is pending.

The outcome follows the **final state**, not the path that found it out. If no alias moved (every `UPDATE_ALIAS` was verified not applied by a
read of AWS, or AWS rejected it outright, for example `AccessDenied`, or it was never attempted) the operation ends **FAILED** (exit 1, generation
unchanged), whether the verifying read worked during the step or failed and was resolved afterwards. If at least one alias moved and was restored, it ends
`ROLLED_BACK` (exit 3, generation + 1). With several functions, one that moved and was restored plus one whose move was not applied is `ROLLED_BACK`.

### 12.2 Re-running after a deploy that ended ROLLED_BACK

A deploy that ends `ROLLED_BACK` (exit 3) closes the service at generation `N+1` with the previous versions live and a baseline
that records what was observed in AWS after the rollback (normally generation `N`'s content; after `rollback --accept-irreversible` with deleted
functions it can differ). The package of that deploy was prepared against generation `N`. Running **the same package again with a new
request id** (for example after the transient cause, such as S3 or CloudWatch, is fixed) is accepted: it is not rejected as stale,
it does not need `reauthorize`, and it does not need a new `prepare`. The new operation is based on generation `N+1`, the plan is
computed against the current baseline and the live state (the drift check applies), and a successful run closes generation `N+2`.

The exception is narrow. A package is accepted behind the current generation only when the operation that closed the current generation
is an operation of that same package: `ROLLED_BACK` with the service exactly one generation ahead (`N+1`), or `SUCCEEDED` at any distance (the
package is the last release). It is still rejected with `ErrStalePackage` when the generation was moved by another package (A, then B,
then A again: use `reauthorize` or `revert`), when the last close was `ADOPTED`, or when the service is two or more generations ahead after
rollbacks. Re-running with the **same request id** is unchanged: it answers with the stored `ROLLED_BACK` result (exit 3) and does not run.

**Redeploying the package that is already live (DEV-963).** The same package again, with a new request id, when it is the last release:
the plan is computed against the current baseline and AWS. If every function is NOOP the operation ends `NOOP` (the result file says
`SUCCEEDED` with `noChange: true`, exit 0): nothing is called in AWS, the generation and the baseline do not move, so `revert` still goes
to the last real release. If AWS differs from the package (a field changed by hand that is not drift), the difference is reconciled and
the deploy closes a new generation with a new baseline, as any deploy does.

**When a cut leaves the alias splitting traffic (a rollout stage).** If the run was cut while an alias still sends part of the traffic to
the new version, `adopt` is refused with `ErrAdoptIncomplete` (the observation cannot become a baseline, because the alias does not
serve one version). The only way out is `rollback`, which moves every alias back to 100% on the baseline version. Do not try to
`adopt` until the alias serves a single version.

**S3 fails while the closing baseline is written.** If S3 stops answering when the deploy writes the baseline of the generation it is
closing, the service ends **BLOCKED** with `AWS_ERROR`; it does not close by itself and no automatic retry follows. The way out is
`resume` (one click: re-run the failed job from the operation's commit once S3 answers). `resume` writes the same content-addressed
baseline (section 11) and closes. `rollback` and `adopt` also remain available.

### 12.3 Provisioned and reserved concurrency

The deploy is declarative, the same as the non-recoverable deploy: a provisioned or reserved concurrency that the service
configuration does not declare is REMOVED, and one declared with another value is set to the declared one. Autoscaling of these
values (Application Auto Scaling) is not compatible with draft-deploy, nor with the non-recoverable deploy.

A difference between the baseline and AWS in these two fields is not drift and does not block. The report warnings carry one line per
function and field, with the numbers (baseline and AWS): `warning: ... it will be removed because the service configuration does not
declare it`, `warning: ... it will be set to N`, or `info: ...` when the deploy takes no action on the field. Changing the
provisioned concurrency also moves the RevisionId of the published version; that is not drift either, as long as the alias serves
the same numbered version as the baseline.

**Known limitation: the "Alias with weights" resend depends on the wording of the AWS error.** When the provisioned concurrency
step is refused because the alias routes to two versions, the step resends the Put after waiting, but it recognizes that refusal
by the TEXT of the AWS error message ("Alias with weights"), exactly like the legacy deployer. If AWS changes that wording the
resend no longer triggers and the refusal is handled by the generic validation rule (read the config again; resend only if it is
IN_PROGRESS, otherwise it is a real error). What you see: the provisioned concurrency step FAILS with a 400
`InvalidParameterValueException` that mentions the alias and its weights. What to do: read the alias (`get-alias`) and its
provisioned concurrency config (`get-provisioned-concurrency-config`), wait until the config is READY (and the alias serves one
version), and then `resume` (or run the deploy again). Do not change the alias weights by hand unless section 5 applies.

### 12.4 What each command writes (`outcome.json`)

When `DRAFT_DEPLOY_OUTCOME_FILE` is set (or `DRAFT_DEPLOY_RESULT_FILE`, and then `draft-deploy-outcome.json` next to it), a command that ended well writes
the message the workflow shows in the annotation, the job summary and Slack. The exit code does not change. A command that was refused, blocked, found the
service busy or lost its reservation writes no file (and removes the one of an earlier command): read its exit code in the table above.

| Command | Exit | `outcome.json` id |
|---|---|---|
| `rollback` | 0 | `rolled_back.by_command` |
| `rollback`, `revert` | 6 | `rolled_back.unhealthy` |
| `revert` | 0 | `reverted` |
| `adopt` | 0 | `adopted` |
| `takeover` | 0 | `took_over` |
| `cancel` | 0 | `cancelled` |

## 13. Checklist for the person who follows this

1. `status`: not BUSY, reservation expired or none (section 3).
2. `get-alias` and `list-versions-by-function`: `GOOD_VERSION` chosen, "before" saved (section 4).
3. `update-alias` with weight 1 and `--revision-id`, then `get-alias` shows it (section 5).
4. `get-function-configuration`: `Active` and `Successful` for every function (section 6).
5. `adopt --reason`: output says `generation N+1` and exit 0 (section 7).
6. `status`: AVAILABLE, generation `N+1`, no reservation. The alias still points at `GOOD_VERSION`.
7. Next deploy: a new request id (section 10).

## 14. `resume`, `rollback` and `status`: what matters in an emergency

All three need `--state-table` and `--package-bucket` (or their environment variables). `resume` and `rollback` also need `GITHUB_TOKEN`
(`actions: write`) and `GITHUB_RUN_ID` / `GITHUB_RUN_ATTEMPT`, and take the turn through `takeover` (the lease must have expired and
GitHub must say the previous run ended). Check `draft-deploy <command> --help` for the flags.

**`GITHUB_SHA` is mandatory in recoverable mode.** `deploy` (including the first-deploy onboarding) refuses before reserving anything (no `STATE` or `OP` written) if
`GITHUB_SHA` is missing or is not a commit SHA of 40 lowercase hex characters (64 for a SHA-256 repository): `the recoverable mode runs in CI:
GITHUB_SHA is missing or not a commit SHA`. The SHA is written once into the operation as `releaseSha` and never modified.

**`resume` runs only from the commit that created the operation.** The policy it applies (IAM, HTTP API, healthchecks, rollout flags) comes from the
checkout, over the package the operation pinned. Before any lease, write, S3 read or AWS call, it compares `GITHUB_SHA` with the operation's
`releaseSha`:

- different (or `GITHUB_SHA` not set): refused, nothing written. The message names both commits and says to run `resume` from the operation's commit
  (the workflow must check it out); "Re-run failed jobs" in GitHub does;
- the operation has an empty `releaseSha` (created before the field existed): refused, it cannot be resumed from any checkout;
- in both cases the ways out are `rollback` (it does not compare the SHA) or `adopt` after checking AWS.

An interrupted onboarding has no operation to compare with; there `resume` instead needs a valid `GITHUB_SHA` (same rule as above) and records it in the
`OP#op-0` it creates.

**`status` shows the SHA.** For the active operation the text output has a `Release SHA:` line and `status --json` has `releaseSha` (omitted when the operation
has none). It only reads `STATE`/`OP` rows; it does not query AWS. Use it to know which commit to run `resume` from.

**`cancel`: close a deploy that never touched AWS.** `draft-deploy cancel --service-name S --stage T --reason "..."` (needs `--state-table` and `--package-bucket`; no `GITHUB_TOKEN`). It works on a service that is BUSY with an **expired** lease, BLOCKED, or AVAILABLE with an open operation, and only if the operation has no step other than `PREFLIGHT` (any other step, even one left `INTENT`, may have changed AWS). `--reason` is required: one plain line of at most 512 bytes (a line break, a control character or a longer text is refused before anything is written); write an operational reason, without names or emails. It then marks the operation CANCELLED, frees the service and leaves the generation as it was, and records the audit in the operation: `cancelReason` (your reason) and `cancelActor` (a hash of the GitHub login that ran it, or `role:operator` from a laptop; never the name or the email). It refuses (nothing changes, the lease is left as it was) when: another process holds a live lease (`busy`: wait for it to expire, 5 minutes), a step may have touched AWS (use `resume` or `rollback`), the operation is rolling back, or there is no open operation. A refusal writes neither field. It does not ask GitHub whether the previous run ended: it takes a new lease turn first, so the old process can no longer write, and only then reads the steps.

**`rollback`**:

- goes back to the baseline `STATE` references (section 11). The aliases go straight back at 100%, no gradual shift. Each restored function is then
  invoked once with its configured healthcheck; that check is informative: if it fails nothing is moved again, the operation still closes `ROLLED_BACK`
  and the exit code is **6** (section 12). `--skip-healthcheck` does not invoke the functions and does not read the service configuration
  (emergencies); without it, a service that cannot be read is reported as having no healthcheck.
- if the deploy deleted functions it refuses until `--accept-irreversible`. IAM permissions the deploy added, trigger filters/batch sizes and `$LATEST`
  are not reverted.
- **A pending `SYNC_TRIGGERS` step** (left `INTENT`/`UNKNOWN` by the cut) makes `rollback` **refuse before taking the lease**: nothing is written and
  the operation **stays in the forward direction**, so `resume` and `adopt` remain available. The error is not one of the mapped codes, so the exit
  code is **1**. Reason: that step may have added an event source that the previous code would receive and the ledger does not say which; a person decides.
- **A pending `UPDATE_PUBLISHED_CONFIG` or `ENSURE_IAM` step** is closed `FAILED` **without reading AWS**, marked `superseded by rollback; effect not
  verified`, and the report warns (`$LATEST` may keep the configuration it applied; the IAM permissions it may have added stay). A pending `PREFLIGHT` or
  `VALIDATE_*` step is also closed `FAILED` without reading AWS. Other pending kinds are resolved by reading AWS first.

**`resume` after a FAILED step.** `resume` may start with a step that has no effect (a validation) even if the previous step is FAILED
(`engine.AllowAfterFailed`, spent once, resume only); a plan that deletes functions cut at a step `resume` closes FAILED is blocked before running
anything (use `rollback` or `adopt`). `resume --help` lists the known limits.

**`resume` says "the ledger shows a restored alias".** The deploy failed after it moved an alias, and its own restore put the alias back on the
previous version and validated it, so the ledger holds a `VALIDATE_SERVICE` that passed although the rollout never finished (typical causes: a
permission denied in `RECONCILE_HTTP_API`, or the service validation failed after the HTTP API step). `resume` verifies, before it skips to the validation, that (1) for every function whose alias the plan moves, the ledger has a CONFIRMED
`PUBLISH_VERSION` and the alias in AWS has no traffic split and serves exactly that published version (not the previous one, and not a third version
set by hand or by another tool), and (2) no step before the validation ended FAILED without being run again. If any check fails it blocks
`MANUAL_INTERVENTION` (exit 2), writes nothing but the block and moves nothing in AWS. Do **not** deploy forward again from this ledger. The way out is `draft-deploy rollback` (it closes the operation `ROLLED_BACK`, the aliases and the
stage back on the previous version), or `draft-deploy adopt` after checking that AWS is in the state you want to record. A resume of a process
that was killed after a forward validation that passed (aliases on the new version) is not affected and finishes the deploy.

## 15. The operation row was deleted (`resume` says "row not found", `adopt` says "use resume")

Symptom: `status` shows the service `BLOCKED` (or `BUSY`) and names an operation (`activeOperationId` in the STATE row), but the
row `OP#<operation id>` of that operation is gone from the state table (somebody deleted it by hand). Then:

- `draft-deploy resume` fails with `store: row not found: ... OP#<id>`.
- `draft-deploy adopt` refuses: `operation <id> has no row (an interrupted onboarding?): use draft-deploy resume`.
- A plain `deploy` answers that the service is blocked.

So the three commands send you to each other and the service stays blocked. Lambda is intact and no traffic changed: nothing in
the tool touches AWS because of a missing row. The way out is to bring the OP row back, by one of the two ways below, and then use
`resume` or `rollback` as for any block (section 14). Do it only after the checks of section 3 (the reservation is expired or none,
and the run named in it is completed in GitHub).

**A. Restore the row from point-in-time recovery (PITR), preferred.** It only works if PITR was enabled on the state table
**before** the row was deleted (it keeps 35 days at most).

1. In the DynamoDB console (or with `aws dynamodb restore-table-to-point-in-time`), restore the state table to a point in time just
   before the deletion into a **new, temporary table**. PITR cannot restore over the live table, and the live table holds every
   service, so never point the pipeline at the restored table: that would discard what the other services wrote after that time.
2. In the temporary table read the items of this service partition (`PK = SERVICE#<account>#<region>#<service>#<stage>`) whose
   `SK` is `OP#<operation id>`, `OP#<operation id>#STEP#...` or `OP#<operation id>#FUNCTION#...` and that are missing in the live
   table. The `OP#<operation id>` item is the one that is needed.
3. Write each missing item into the live table with a conditional put (`attribute_not_exists(PK)`), so nothing that exists is
   overwritten. Copy the item as it is: attribute names and types included.
4. Delete the temporary table. Run `status`: it must show the operation again.

**B. Rewrite the OP row by hand**, when PITR was not enabled or no restore point has the row. Write one item into the live table
(console "Create item" in JSON view, or `aws dynamodb put-item` with `--condition-expression "attribute_not_exists(PK)"`). The
shape is `model.Op` as the store encodes it (attribute names are the `dynamodbav` tags; numbers are type `N`, strings type `S`;
an attribute with an empty value is left out, not written empty):

```json
{
  "PK": {"S": "SERVICE#<account>#<region>#<service>#<stage>"},
  "SK": {"S": "OP#<operation id>"},
  "kind": {"S": "DEPLOY"},
  "status": {"S": "BLOCKED"},
  "phase": {"S": "ROLLING_OUT"},
  "direction": {"S": "FORWARD"},
  "revision": {"N": "1"},
  "baseGeneration": {"N": "<STATE.generation>"},
  "packageRef": {"S": "s3://<package bucket>/packages/<service>/<stage>/<package hash>/manifest.json"},
  "releaseSha": {"S": "<40 lowercase hex characters: the commit of the original deploy>"},
  "blockReason": {"S": "MANUAL_INTERVENTION"},
  "blockedAt": {"N": "<epoch milliseconds, UTC>"}
}
```

Where each value comes from:

- `PK` and `<operation id>`: the STATE item of the service (`SK = STATE`): `PK` is its partition key and `activeOperationId` is the
  operation id (`op-...`).
- `baseGeneration`: the `generation` of the STATE item. A blocked deploy never closed, so STATE still has the generation the deploy
  started from.
- `packageRef`: the manifest of the package the deploy was running, `s3://<bucket>/packages/<service>/<stage>/<hash>/manifest.json`.
  The hash and the bucket are in the log of the original GitHub run (the `package` job). `resume` verifies the package from this
  reference; a wrong one is refused.
- `releaseSha`: the commit (`GITHUB_SHA`) of the original run, 40 lowercase hex characters (64 for a SHA-256 repository). `resume` runs
  only from that same commit and refuses an empty one.
- `status`, `phase`, `direction`: `BLOCKED` with `FORWARD` and any phase of the operation (`phase` may be left out). Use
  `ROLLBACK` only if you know the operation was already rolling back.
- `revision`: any positive number; the store compares it with itself, it does not need to match anything else.
- Optional: `blockedStep` (the step number the block names, if you know it), `traceParent`. Do not invent `failReason`,
  `closedGeneration`, `adoptActor` or `cancelActor`: they belong to other final states.

Then run `status`: it must show `Operation: op-<id> DEPLOY, BLOCKED`. Continue with `resume` (run it from the commit in `releaseSha`) or
`rollback`. If the STEP rows of the operation were deleted too, `resume` plans again from what AWS holds and finishes; if the
FUNCTION rows were deleted, `resume` refuses ("never completed its plan") and the way out is `adopt`, which starts again from what AWS
holds. A hand-written row is a record of what you believe the operation was, not of what the ledger saw: check the alias of every
function (section 4) before `resume`.

**If the STATE row was deleted instead** (not the OP row): `adopt` refuses (`no recorded state`: there is no baseline to adopt from),
and `resume` has nothing to resume. A plain `deploy` of a package for a service that was never deployed (a package with no base
generation) finds no STATE and re-onboards the service as a new one: it reads what AWS holds, records it as generation 1 (`OP#op-0`,
`ADOPTED`) and deploys over it. The history of the old operations is lost; Lambda is untouched.

## 16. `revert`: go back to an earlier generation after a release that finished

Use it when a deploy ended `SUCCEEDED` (it passed its checks) and the release turns out to be broken. `rollback` cannot help there: it needs an
open, blocked or stopped deploy and goes back to **its** baseline, which here is the broken one. `revert` moves the live alias of the service, or of
one function, back to the versions an earlier generation recorded. No build, no publish, no AWS console.

```bash
draft-deploy status --service-name "$SERVICE" --stage "$STAGE" --region "$REGION" --state-table "$STATE_TABLE" --package-bucket "$BUCKET"
draft-deploy revert --service-name "$SERVICE" --stage "$STAGE" --state-table "$STATE_TABLE" --package-bucket "$BUCKET"
draft-deploy revert --service-name "$SERVICE" --stage "$STAGE" --function "$FUNCTION" --state-table "$STATE_TABLE" --package-bucket "$BUCKET"
draft-deploy revert --service-name "$SERVICE" --stage "$STAGE" --to-generation 7 --state-table "$STATE_TABLE" --package-bucket "$BUCKET"
draft-deploy revert --service-name "$SERVICE" --stage "$STAGE" --to-sha "$COMMIT_SHA" --state-table "$STATE_TABLE" --package-bucket "$BUCKET"
```

The first command is `status` (READ): the service must be `AVAILABLE`. The next four are the same `revert` with a different scope or target (run ONE of
them, not all; `7` is an example generation, read the real ones from the ledger or from the CHANGELOG of the service). In CI it is the **Recover service** workflow with the action `revert` (DEV-841, DEV-842); from a laptop it needs `GITHUB_TOKEN`,
`GITHUB_REPOSITORY`, `GITHUB_RUN_ID` and `GITHUB_RUN_ATTEMPT` like `rollback`, and the S3 permissions of section 3. The baseline of a generation is found from the operation that closed it, which records its key and hash
(contract-16): generations closed by this version or later need **no** `s3:ListBucket`. Only generations closed by an older version have no record and are
found by listing `baselines/<service>/<stage>/<generation>-`, which needs `s3:ListBucket` on `baselines/*`; if that finds several objects it is an error that
names the keys (a leftover of a failed close, section 11).

Target: `--to-generation N`, or `--to-sha <commit>` (the full commit: the generation the closed, successful deploy of that commit left the service at; no
deploy of it, or several, is an error that names what was found), or, with neither, the generation before the current one. **A revert is itself a new
generation**, so when the current generation was closed by a `revert`, a `revert` with no target **refuses** (exit **1**, nothing written): the generation
before it is the broken release's and it would bring it back. The message says which generation was reverted from which and which one to pass:
`generation X was reverted from generation Y ... pass --to-generation Z to go to Z explicitly`.

What it does, in order:

1. It takes the lease as a **new operation** (kind `REVERT`) through the same lease, fence, takeover and ledger as any operation. The service must be free:
   BUSY is exit **5** and BLOCKED by another operation is exit **2** (then `rollback` or `adopt`, sections 1 and 7); nothing is written in either case.
2. **Preflight, which changes nothing.** Every target version of the selected functions must still exist in Lambda (the prune step keeps only the most
   recent ones) and its code hash must be the one the baseline recorded, and every alias must exist. If one is not, nothing is touched, the operation ends
   `FAILED` (`PREFLIGHT_REFUSED`, the service is free again) and the exit code is **1**; the message names each function and version. Then the way back is
   another generation (`--to-generation`), `rollback` if applicable, or section 5 by hand if a version has to be rebuilt.
3. Each alias goes **straight** to its target version at 100%: no gradual shift, no wait, no metrics window (that version served traffic before).
4. Each function is invoked once with its configured healthcheck. It is informative: if it fails nothing is moved again and the exit code is **6**.
   `--skip-healthcheck` turns it off (emergencies).
5. It closes `SUCCEEDED` as a **new generation** whose baseline is what AWS holds after the move, so the next deploy does not read the revert as drift. With
   `--function` only that function moves; the rest of the baseline is carried over untouched.

**What `revert` does NOT revert.** Read this before you rely on it; the command prints it after every success and in `--help`:

- the **IAM permissions** of the broken release (they stay; a later deploy removes them);
- its **triggers**: event source mappings, filters and batch sizes;
- its **HTTP API**: routes, integrations and stage;
- **configuration that lives outside the version**: reserved and provisioned concurrency, asynchronous invocation, tags (the version carries code, runtime,
  handler, memory, timeout, layers, environment variable values and the other version-level settings; it does not carry these);
- **data or schema changes** (a migration, events already processed, messages already published);
- **functions created after the target generation**: they are not touched and keep the new code.

The command compares what it can and prints a `Warning:` with each concrete difference (the exit code stays **0**): the reserved and provisioned
concurrency, asynchronous invocation and tags the target generation recorded against what AWS holds after the move, the functions that did not exist at
the target generation, and, from the ledger, whether the **desired** triggers, HTTP API routes or IAM permissions changed between the target generation and
the current one (it names the first generation that changed them). The baseline does not record those, so the ledger (the digest of each function's events, the
hash of the compiled API, the policy digests each deploy applied) is the evidence: a deploy that applied the same values again produces **no** warning, and
a `Note:` appears only when the ledger cannot answer (a generation whose operation cannot be read). If the release changed a trigger or a route that the old
code does not understand, fix it forward (a deploy of the old commit, or by hand) after the revert; `revert` has put the code back, not the wiring.

If the revert is **cut** (the process is killed, the runner is canceled, the lease expires), the operation stays open and holds the service. Run the same
`revert` command again from another run: it takes the lease over (the old lease must have expired and GitHub must say the old run ended: a live one is exit
**5**), continues the **target it recorded** (a different `--to-generation`, `--to-sha` or `--function` is refused, nothing written), resolves the alias step the
cut left pending by reading AWS, moves no alias twice and closes. `resume` is not used for it (it needs a package and a commit; a revert has neither) and says
so. If a version disappeared meanwhile: with no alias moved the operation ends `FAILED`; with some moved it blocks and `adopt` (section 7) records whatever AWS has.

`revert` writes the result file (`DRAFT_DEPLOY_RESULT_FILE`) like deploy: `result`, `operationId`, `closedGeneration`, plus `fromGeneration`, `toGeneration` and
`revertedFunctions` (CONTRACTS, "REVERT operation").

`revert` also writes `outcome.json` (`reverted`, or `rolled_back.unhealthy` with exit 6) when `DRAFT_DEPLOY_OUTCOME_FILE` or the result file is set. See
"What each command writes" in section 12.

Verify afterwards (READ): `status` shows the service `AVAILABLE` at the new generation, and section 4 shows each alias on the version you expected.

## 17. A service that went back to Serverless (`exit`, DEV-964)

After the way back to Serverless (level 3 of the exit plan) the ledger of the service still says AVAILABLE at its last generation, and `deploy` and the
other commands would work over a service that Serverless owns. `draft-deploy exit --service-name S --stage ST` closes that: it checks that the service is
AVAILABLE with no open operation and that the stack `S-ST` exists in `CREATE_COMPLETE`, `UPDATE_COMPLETE` or `IMPORT_COMPLETE` (a stack that cannot be read
refuses), then writes one `EXIT` operation and the markers `exited`, `exitedAt`, `exitedGeneration` in `STATE`, in one transaction. No row is deleted and
the generation and the baseline do not change. Run it after the first successful Serverless deploy.

From then on every command that reads `STATE` (`deploy`, `resume`, `takeover`, `rollback`, `adopt`, `cancel`, `reauthorize`) stops with exit 1 and
`service S/ST left draft-deploy on <date> (stack <id>): onboard it again to bring it back`. `status` shows `Availability: EXITED`.

To bring the service back, prepare a package and run `deploy --reonboard`. It is a re-onboarding: the same stack checks as the first onboarding (the stack
must be gone), a new photo of what AWS holds as the baseline at generation `exitedGeneration + 1`, an `ONBOARD` operation linked to the `EXIT` one, `exited`
cleared. The history stays and what Serverless changed is not drift, so no `adopt` is needed. If the process dies in the middle the service stays `BUSY` and
exited; once the reservation (5 minutes) is over the same command takes it again and finishes.

Before a deploy, CI can ask who owns the service: `draft-deploy check-owner --service-name S --stage ST --tool draft-deploy|serverless [--reonboard]` (DEV-972). It reads
`STATE` (one GetItem) and, only if there is no row, the stack `S-ST` (one DescribeStacks); it writes nothing and fails closed. `--tool serverless` fails while the
ledger is active; `--tool draft-deploy` fails when the service exited (unless `--reonboard`) and when there is no ledger but a Serverless stack exists. A new service
(no ledger, no stack) passes: its first deploy is the onboarding. Each failure says what to do.
