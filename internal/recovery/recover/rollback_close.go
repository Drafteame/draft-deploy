package recover

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// stable tries and the wait between them: the same bounded wait G1 gives a
// function that is still Pending or updating before it refuses.
const (
	finalTries = 5
	finalWait  = 2 * time.Second
	// settleReads and settleWait bound the re-reads of an alias that does not match at the close (about 15 s).
	settleReads = 5
	settleWait  = 3 * time.Second

	// provisionedTries and provisionedWait bound the wait for provisioned concurrency
	// that is still IN_PROGRESS: restoring an alias that has it re-provisions it (about 3
	// minutes on AWS) and the RevisionIds of the alias and of both versions settle only
	// when it is READY. 90 reads 10 s apart are the 15 minutes of the deploy's own wait.
	provisionedTries = 90
	provisionedWait  = 10 * time.Second
)

// closeOp ends the operation ROLLED_BACK: a NEW observation of AWS, checked against
// the baseline the rollback went back to; the baseline of generation+1 written
// from that observation; and S5's Close, which also releases the lease in the same
// transaction. A rollback does not end with the last good state of before: it ends
// with what AWS has now, which is a new last good state (SPEC, "Revertir").
func (r *rollbacker) closeOp() error {
	final, err := r.observeFinal()
	if err != nil {
		return r.blockOrFail(0, fmt.Errorf("observing AWS after the rollback: %w", err))
	}
	if err := r.checkFinal(final); err != nil {
		return r.blockOrFail(0, err)
	}
	if r.full != nil { // a --function operation: the rest of the baseline is carried over
		final = final.CarryOver(*r.full, func(k string) bool { return r.inRows[k] })
	}
	op, err := r.d.Store.GetOp(r.work, r.pk, r.state.ActiveOperationID)
	if err != nil {
		return r.blockOrFail(0, fmt.Errorf("recover: read the operation before closing: %w", err))
	}
	next := op.BaseGeneration + 1
	ref, err := r.d.Baseline.Put(r.work, r.in.Service, r.in.Stage, next, final)
	if err != nil {
		return r.blockOrFail(0, fmt.Errorf("recover: write the baseline of generation %d: %w", next, err))
	}
	// The renewal ends before the close: the close releases the lease, and a renewal
	// that lands after it would be refused by the fence and report a lost lease.
	r.renewal.Stop()
	cin := store.CloseInput{
		PK: r.pk, OpID: r.state.ActiveOperationID, OpRevision: op.Revision, Fence: r.lease.Fence(), BaseGeneration: op.BaseGeneration,
		Baseline: ref, Direction: model.DirectionRollback, ClosedAt: time.Now(),
	}
	if actor := strings.TrimSpace(r.in.Actor); actor != "" {
		cin.OpChanges = append(cin.OpChanges, store.Set("rolledBackBy", actor))
	}
	for range maxResultUnknownRetries {
		if err = r.d.Store.Close(r.work, cin); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return r.blockOrFail(0, fmt.Errorf("recover: close the operation: %w", err))
	}
	telemetry.UpdateRun(r.work, telemetry.RunInfo{ClosedGeneration: next})
	r.finish(telemetry.RunResult{Outcome: telemetry.OutcomeRolledBack})
	r.res.Status, r.res.ClosedGeneration = model.OpRolledBack, next
	return nil
}

// finalTargets are the functions to observe: the ones of the baseline that still
// exist, plus the ones the deploy created (to prove they are gone).
func (r *rollbacker) finalTargets() []observe.Target {
	var out []observe.Target
	for _, key := range sortedKeys(r.doc.Snapshot.Functions) {
		fs := r.doc.Snapshot.Functions[key]
		if fs.Name == "" || !fs.Exists || slices.Contains(r.view.deleted, fs.Name) {
			continue
		}
		out = append(out, observe.Target{Key: key, Name: fs.Name})
	}
	for _, c := range r.view.created {
		if !r.liveInBaseline(c.Name) {
			out = append(out, observe.Target{Key: createdKey(c.Name), Name: c.Name})
		}
	}
	return out
}

// createdKey cannot collide with a function key of a baseline: a baseline key is a
// manifest key, and this prefix is not a valid one.
func createdKey(name string) string { return "created:" + name }

// observeFinal reads AWS after the rollback. A function that is still Pending or
// updating is waited for a bounded time; a Failed one refuses. Provisioned concurrency
// that is IN_PROGRESS (restoring an alias re-provisions it) is waited for too, and the
// observation is repeated once it is READY, so that the baseline carries the RevisionIds
// of after it.
func (r *rollbacker) observeFinal() (model.Snapshot, error) {
	return r.observeSettled(r.finalTargets())
}

// observeSettled is observeFinal for the targets given (`revert` observes the functions it moved).
func (r *rollbacker) observeSettled(targets []observe.Target) (model.Snapshot, error) {
	pendingTries, provisionedReads := 0, 0
	reobserve := false // the observation that first saw READY read the versions before it: read again
	for {
		snap, err := r.d.observeFn()(r.work, r.in.aliasName(), targets)
		if err != nil {
			return snap, err
		}
		pending, settling := false, false
		for _, fs := range snap.Functions {
			switch {
			case !fs.Exists:
			case fs.State == string(lambdatypes.StateFailed) || fs.LastUpdateStatus == string(lambdatypes.LastUpdateStatusFailed):
				return snap, fmt.Errorf("%w: function %s is Failed", errManual, fs.Name)
			case (fs.State != "" && fs.State != string(lambdatypes.StateActive)) || fs.LastUpdateStatus == string(lambdatypes.LastUpdateStatusInProgress):
				pending = true
			case fs.ProvisionedConcurrency != nil && fs.ProvisionedStatus == string(lambdatypes.ProvisionedConcurrencyStatusEnumInProgress):
				settling = true
			}
		}
		wait := finalWait
		switch {
		case pending:
			if pendingTries++; pendingTries >= finalTries {
				return snap, fmt.Errorf("%w: a function is still updating after the rollback", errManual)
			}
		case settling:
			if provisionedReads++; provisionedReads >= provisionedTries {
				return snap, fmt.Errorf("%w: the provisioned concurrency is still IN_PROGRESS after the rollback", errManual)
			}
			wait, reobserve = provisionedWait, true
		case reobserve:
			reobserve = false
			continue
		default:
			return snap, nil
		}
		if err := r.d.clock().Sleep(r.work, wait); err != nil {
			return snap, err
		}
	}
}

// checkFinal compares the observation with what the rollback did, before it
// becomes the baseline: every function that remains exists, has an alias and the
// RevisionId of its published configuration (a baseline without it would read as
// "no drift" for ever), a function whose alias moved serves ONLY its previous
// version, and no function the deploy created is left (an orphan outside the
// baseline blocks: a person decides).
func (r *rollbacker) checkFinal(final model.Snapshot) error {
	for _, c := range r.view.created {
		if r.liveInBaseline(c.Name) {
			continue // a function the baseline had: it is observed as a baseline function
		}
		if fs, ok := final.Functions[createdKey(c.Name)]; ok && fs.Exists {
			return fmt.Errorf("%w: the function %s created by the deploy still exists (its create was not confirmed, or it could not be deleted)", errManual, c.Name)
		}
		delete(final.Functions, createdKey(c.Name))
	}
	for _, key := range sortedKeys(final.Functions) {
		fs := final.Functions[key]
		switch {
		case !fs.Exists:
			return fmt.Errorf("%w: function %q does not exist after the rollback", errManual, key)
		case fs.Published.RevisionID == "":
			return fmt.Errorf("%w: function %q: no RevisionId of the published configuration (the baseline would not be comparable)", errManual, key)
		case fs.AliasName == "":
			return fmt.Errorf("%w: function %q: no alias after the rollback", errManual, key)
		}
		name := fs.Name
		moves := r.view.moves[name]
		if len(moves) == 0 {
			continue
		}
		b, err := r.aliasBaseline(key)
		if err != nil {
			return err
		}
		if b.BlueVersion == "" {
			continue
		}
		if w, only := fs.AliasRouting[b.BlueVersion]; len(fs.AliasRouting) != 1 || !only || w != 1 {
			// The versions the alias may show while AWS settles: the target, and the version it served
			// before this rollback move. A move that records no previous version accepts only the target,
			// so a read of any other version is refused at once.
			accept := []string{b.BlueVersion}
			for _, m := range moves {
				if m.From != "" && !slices.Contains(accept, m.From) {
					accept = append(accept, m.From)
				}
			}
			clk := r.d.clock()
			settled, st, err := observe.SettleAlias(r.work, r.d.Clients.reader(), fs.AliasName, observe.Target{Key: key, Name: name},
				observe.AliasWant{Want: b.BlueVersion, Accept: accept, First: fs.AliasRouting}, clk.Sleep, clk.Now, settleReads, settleWait)
			if err != nil {
				return err
			}
			if st.Outcome != observe.SettleMatched {
				return fmt.Errorf("%w: the alias of %q does not serve only the version it had before the deploy: %s",
					errManual, key, st.Describe(name, fs.AliasName, b.BlueVersion, fs.AliasRouting))
			}
			final.Functions[key] = settled
		}
	}
	return nil
}

// liveInBaseline: the baseline has the function AND it existed then. A function the baseline
// lists with Exists=false did not exist before the deploy, so a create of it is a create.
func (r *rollbacker) liveInBaseline(name string) bool {
	key, ok := r.keys[name]
	return ok && r.doc.Snapshot.Functions[key].Exists
}
