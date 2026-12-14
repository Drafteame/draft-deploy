package run

import (
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// SecretsDesired is the `secrets` block of the service: the EJSON file decrypted in memory and what it would change in
// the Secrets Manager secret, read BEFORE anything is written (the preflight of the caller). It makes the SYNC_SECRETS
// step of the plan and the deletion of the keys that left the file at the close.
//
// Values are the decrypted keys: memory only, never serialized, logged or put on a span (secretsync.Values prints as a
// redaction). Changes carry key NAMES.
type SecretsDesired struct {
	// Name is the Secrets Manager secret and File the EJSON file (relative to the service directory), for the record.
	Name, File string
	Values     secretsync.Values
	// Changes is the preflight diff (secrets.Check): Created, Added, Modified and Deleted names.
	Changes secrets.Changes
	// ForceStep puts SYNC_SECRETS in the plan even when the preflight finds nothing to change: a resumed operation whose
	// OP says it synced (secretsSyncName) may have applied the write and been cut before the step was confirmed, and
	// the pending step is resolved against the plan.
	ForceStep bool
}

// needsStep: the plan has a SYNC_SECRETS step. Keys that only left the file do not need one: the close removes them.
func (d *SecretsDesired) needsStep() bool {
	return d != nil && (d.ForceStep || d.Changes.Created || len(d.Changes.Added) > 0 || len(d.Changes.Modified) > 0)
}

func (d *SecretsDesired) syncInput() secretsync.SyncInput {
	return secretsync.SyncInput{
		Name: d.Name, File: d.File, Desired: d.Values,
		Added: d.Changes.Added, Modified: d.Changes.Modified, Deleted: d.Changes.Deleted, Created: d.Changes.Created,
	}
}

// secretsAudit is the secretsSyncName of the OP: only when the plan syncs the secret, and only once (a resumed
// operation already has it). It goes in the write that moves the OP to RUNNING, before the first step, so a resume
// (which reads no EJSON of its own) still plans the step.
func (x *executor) secretsAudit() []store.Change {
	sd := x.r.in.Secrets
	if !x.hasKind(model.StepSyncSecrets) || sd == nil || x.s.Op.SecretsSyncName != "" {
		return nil
	}
	return []store.Change{store.Set("secretsSyncName", sd.Name)}
}

// pruneSecrets deletes the keys the file no longer has, once every function deployed (the twin of prune: it runs before
// the close, with the lease held, and never fails the deploy). It is not a ledger step. The names of the keys it deleted
// go into the OP and the log; an error is a warning and the keys are deleted by the next deploy that gets here.
func (x *executor) pruneSecrets() {
	sd := x.r.in.Secrets
	if sd == nil || len(sd.Changes.Deleted) == 0 {
		return
	}
	client := x.r.d.Clients.Secrets
	if client == nil {
		x.warn(fmt.Sprintf("secrets: the keys removed from %s were not deleted from secret %s: no Secrets Manager client", sd.File, sd.Name))
		return
	}
	guarded := secretsync.GuardedStore(client, func() error { return x.s.Lease.GuardStrong(x.ctx) })
	changes, err := secrets.PruneChanges(x.ctx, guarded, sd.Name, sd.Values)
	if err != nil {
		x.warn(fmt.Sprintf("secrets: the keys removed from %s were not deleted from secret %s (the next deploy that completes deletes them): %v", sd.File, sd.Name, err))
		return
	}
	if len(changes.Deleted) == 0 {
		return
	}
	x.progress(fmt.Sprintf("secrets: deleted %d key(s) removed from %s from secret %s: %s", len(changes.Deleted), sd.File, sd.Name, strings.Join(changes.Deleted, ", ")))
	if err := x.recordSecretsPrune(changes); err != nil {
		x.warn(fmt.Sprintf("secrets: could not record in the operation that %s lost key(s) %s: %v", sd.Name, strings.Join(changes.Deleted, ", "), err))
	}
}

// recordSecretsPrune writes the names of the deleted keys and the secret versions around the deletion into the OP, which
// is what the warning of rollback and revert reads.
func (x *executor) recordSecretsPrune(c secrets.Changes) error {
	op, err := x.r.d.Store.GetOp(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return fmt.Errorf("read the operation: %w", err)
	}
	changes := []store.Change{
		store.Set("secretsDeletedFrom", x.r.in.Secrets.Name),
		store.Set("secretsDeletedKeys", secretsync.EncodeKeys(c.Deleted)),
		store.Set("secretsPrunePreviousVersion", c.PreviousVersion),
		store.Set("secretsPruneVersion", c.Version),
	}
	w := store.UpdateRow(model.Key{PK: x.s.PK, SK: model.OpSK(x.opID)}, op.Revision, changes)
	if _, err = retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return x.s.Lease.TransactInfo(x.ctx, w) }); err != nil {
		return err
	}
	x.opRev = op.Revision + 1
	return nil
}

// progress sends one line to the deploy log.
func (x *executor) progress(line string) {
	if x.r.d.Progress != nil {
		x.r.d.Progress(line)
	}
}

// warnSecretsStay says, once, that a secret this run synced stays as it is when the run fails or rolls back: the aliases
// go back, the secret does not. It carries the restore command (the versions of the step) and names only.
func (x *executor) warnSecretsStay() {
	x.mu.Lock()
	if x.secretsWarned || x.secretsResult == nil {
		x.mu.Unlock()
		return
	}
	x.secretsWarned = true
	res, name := *x.secretsResult, x.r.in.Secrets.Name
	x.mu.Unlock()
	x.warn(secretsync.StayWarning(name, res))
}
