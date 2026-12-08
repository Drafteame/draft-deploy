package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Git answers the one question the ordering rule asks of the history of the CI checkout.
type Git interface {
	// IsAncestor is `git merge-base --is-ancestor ancestor descendant`: true when ancestor is descendant or one of its
	// ancestors. The error means "cannot tell" (no git, a commit missing from a shallow clone).
	IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error)
}

// LedgerReader is what Supersede reads of the ledger.
type LedgerReader interface {
	StateReader
	ListOpsClosedAt(ctx context.Context, pk string, gen int64) ([]model.Op, error)
}

// Verdict of the ordering rule: the newest commit is always the one that ends live.
type Verdict int

// Verdicts.
const (
	// VerdictProceed: deploy as usual (also when the history cannot decide, see Decision.Warning).
	VerdictProceed Verdict = iota
	// VerdictSuperseded: the live release is this commit or one built on top of it: there is nothing to deploy.
	VerdictSuperseded
	// VerdictNewer: this commit is newer than the live release.
	VerdictNewer
)

// Decision is the result of Supersede.
type Decision struct {
	Verdict Verdict
	// LiveSHA is the commit that is live ("" when it could not be told); Current is the generation of the service.
	LiveSHA string
	Current int64
	// Warning says why the rule could not decide (no git, shallow history, diverged histories, no live release recorded).
	Warning string
}

// liveLookback bounds how many generations back the live release is searched (a rolled back close does not make its commit live).
const liveLookback = 10

// LiveRelease is the commit that is live: the release SHA of the newest generation closed by a SUCCEEDED deploy. A close that
// ended ROLLED_BACK is skipped, because its commit is not what runs. ok is false when the newest closer is not a deploy (an
// adoption, an onboarding) or nothing is recorded: the rule then cannot decide.
func LiveRelease(ctx context.Context, st LedgerReader, pk string, current int64) (sha string, ok bool, err error) {
	for g := current; g >= 1 && g > current-liveLookback; g-- {
		ops, err := st.ListOpsClosedAt(ctx, pk, g)
		if err != nil {
			return "", false, err
		}
		if len(ops) != 1 {
			return "", false, nil
		}
		switch op := ops[0]; {
		case op.Kind == model.OpKindDeploy && op.Status == model.OpSucceeded && op.ReleaseSHA != "":
			return op.ReleaseSHA, true, nil
		case op.Status == model.OpRolledBack:
			continue
		default:
			return "", false, nil
		}
	}
	return "", false, nil
}

// Supersede applies the ordering rule for the commit `mine`. strict is true on the way out of a stale package (the same commit
// being live then also means there is nothing to do); before taking the lease only a commit built ON TOP of mine supersedes it,
// so redeploying the same commit still runs (the planner finds nothing to do when nothing changed, and a redeploy refreshes
// what is not in git). allowOlder turns the rule off (a deliberate deploy of an older commit).
func Supersede(ctx context.Context, st LedgerReader, g Git, pk, mine string, strict, allowOlder bool) (Decision, error) {
	if allowOlder || g == nil || mine == "" {
		return Decision{}, nil
	}
	state, err := st.GetState(ctx, pk)
	if err != nil {
		if isNotFound(err) {
			return Decision{}, nil
		}
		return Decision{}, err
	}
	d := Decision{Current: state.Generation}
	live, ok, err := LiveRelease(ctx, st, pk, state.Generation)
	if err != nil {
		return d, err
	}
	if !ok {
		d.Warning = "the live release has no recorded commit: the ordering of commits was not checked"
		return d, nil
	}
	d.LiveSHA = live
	if live == mine {
		if strict {
			d.Verdict = VerdictSuperseded
		}
		return d, nil
	}
	mineIsOlder, err := g.IsAncestor(ctx, mine, live)
	if err != nil {
		d.Warning = fmt.Sprintf("the ordering of commits could not be checked (%v): is the checkout shallow?", err)
		return d, nil
	}
	if mineIsOlder {
		d.Verdict = VerdictSuperseded
		return d, nil
	}
	liveIsOlder, err := g.IsAncestor(ctx, live, mine)
	if err != nil {
		d.Warning = fmt.Sprintf("the ordering of commits could not be checked (%v): is the checkout shallow?", err)
		return d, nil
	}
	if liveIsOlder {
		d.Verdict = VerdictNewer
		return d, nil
	}
	d.Warning = "this commit and the live one are on different lines of history: the ordering of commits was not checked"
	return d, nil
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
