# Secrets

A service keeps its secrets in an EJSON file committed next to its code, one
per stage. When `service.pkl` declares a `secrets` block, `draft-deploy deploy`
decrypts that file and syncs its keys to an AWS Secrets Manager secret before
the functions deploy, so new code finds its secrets already in place. It is the
counterpart of the Serverless sync-secrets plugin.

```pkl
secrets {
  privateKey = "ssm:/service/ejson/\(module.stage)/PRIVATE_KEY"
}
```

| Field | When not set | Notes |
| --- | --- | --- |
| `file` | `secrets/<stage>.ejson` | Relative to the service directory; it cannot leave it |
| `name` | the service name | Secrets Manager secret the file is synced to |
| `privateKey` | the `EJSON_KEY` environment variable | Only `ssm:<parameter>` references are accepted |

`EJSON_KEY`, when set, takes precedence over `privateKey`. Surrounding spaces
and newlines are trimmed from either.

The secret name has no stage suffix: each stage runs in its own AWS account,
and the functions read the secret by the service name (`APP_NAME`), as they did
with the plugin.

## What a deploy does

This is the default (classic) deploy. The recoverable deploy (`--state-table`
and `--package-bucket`) does the same as a recorded step: see
[the recoverable deploy](#the-recoverable-deploy).

1. After the app config build, the file is decrypted in memory with the
   `Shopify/ejson` Go package; no `ejson` binary is needed.
2. Keys added to the file and values modified in it are written to the secret,
   in a single new version. A secret that does not exist is created with every
   key in the file.
3. The functions deploy.
4. Once every function deployed (and the HTTP API, if any, was promoted), the
   keys removed from the file are deleted from the secret.

Keys removed from the file stay in the secret until a deploy completes, because
the functions that did not deploy, or that rolled back, may still read them.
When a deploy fails, the log lists them, and the next deploy that completes
deletes them.

Other rules:

- **Keys starting with `_` are never synced**, such as the file's
  `_public_key`. Those already in the secret are kept, so a key set by hand as
  `_NAME` survives every deploy.
- **Values that are not strings** are stored as their JSON text: `5432` becomes
  `"5432"` and `{"beta":true}` becomes `"{\"beta\":true}"`. Numbers keep their
  exact text, and `null` is stored as `"null"`.
- **A secret is written only on changes.** A deploy where nothing was added or
  modified does not create a new version.
- **A file without keys never empties a secret.** If the file has no keys and
  the secret has some, the deploy fails before touching the secret or any
  function.
- **The secret is never deleted.** Removing the `secrets` block stops the sync
  and leaves the secret in AWS as it is. Delete it by hand once no function
  version reads it.

## The recoverable deploy

With the recoverable mode on, the `secrets` block is synced too:

1. **Before anything is reserved**, the file is decrypted in memory and compared
   with the secret. It only reads. A file that cannot be decrypted, a secret that
   cannot be read, or an empty file against a secret that has keys stops the
   deploy with nothing written (no STATE, no operation, no package).
   `draft-deploy plan` runs the same checks and lists the key names the deploy
   would add, modify and delete, never a value.
2. When there are keys to add or modify, or the secret does not exist, the plan
   has a `SYNC_SECRETS` step, after `ENSURE_IAM` and before the first function
   step. If the process dies around it, `resume` reads the secret, confirms the
   step when the keys are already there and never writes them twice.
3. Once every function deployed, the keys removed from the file are deleted from
   the secret. This is not a step: it runs with the lease held, a failure is a
   warning (the next deploy that completes deletes them) and it never runs when
   the deploy does not complete. The operation records the names of the keys
   deleted, never their values.

The operation, its steps, the log, the report and the traces carry the names of
the keys and the versions of the secret, never a value.

`rollback` and `revert` do not change the secret. They warn that the deploy
created or updated it, with the command that moves `AWSCURRENT` back to the
previous version, and name the keys the deploy deleted with the command that
restores them. The lease keeps two recoverable deploys of one service from
overlapping; it does not protect against a classic deploy running at the same
time.

## Single function deploys

`deploy --function` does not sync secrets: the other functions of the service
may still read keys the file no longer has, and deploys of different functions
of one service can run at the same time. It reads the secret, compares it with
the file and warns when they differ. Deploy the whole service to sync it.

## Failed deploys

Nothing is rolled back (in the recoverable deploy `rollback` says so too, see above). The functions that deployed already run with the new
values, so restoring the previous secret would break them. When the deploy
fails after updating the secret, the log shows how to restore the previous
version if needed:

```sh
aws secretsmanager update-secret-version-stage --secret-id <name> \
  --version-stage AWSCURRENT --move-to-version-id <previous> --remove-from-version-id <new>
```

A function that rolled back runs its previous code with the new values. That is
safe for added keys and for values that keep their meaning, such as a rotated
password. To change the format or meaning of a value, add a new key (for
example `CONFIG_V2`) instead of rewriting the existing one, and remove the old
key once every function reads the new one.

## When functions see new values

Functions read the secret when an execution environment starts and keep the
values for its lifetime. A deploy publishes new versions, so they start with
the values synced before them. Updating the secret without a deploy only
reaches new execution environments.

## Concurrency

The sync reads the secret, computes the changes and writes the result. Two
deploys of the same service and stage running at the same time can overwrite
each other's changes, as they do with the functions themselves. Do not run them
concurrently.

## Dry run

`--dry-run` prints the file and the secret the deploy would sync. It does not
decrypt or validate the file.

## Permissions

The deploy identity needs, on the service's secret:

- `secretsmanager:GetSecretValue`
- `secretsmanager:CreateSecret`
- `secretsmanager:PutSecretValue`

and `ssm:GetParameters` on the `privateKey` parameter when `EJSON_KEY` is not
set (plus `kms:Decrypt` on its key, for a `SecureString`).
