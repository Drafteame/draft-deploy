package run

// The outcome of a run that failed at the alias follows the FINAL STATE, not the path that found it out:
// no alias moved (every UPDATE_ALIAS was verified not applied, rejected outright or never attempted) ->
// FAILED (service AVAILABLE, generation and baseline unchanged, exit 1); at least one alias moved and was
// restored -> ROLLED_BACK (exit 3, generation + 1).

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// aliasRejecter refuses the nth UpdateAlias of one function (1-based; the call does not reach AWS), with
// err. An empty function means any function.
type aliasRejecter struct {
	shaLambda
	function string
	nth      int
	err      error
	mu       sync.Mutex
	seen     int
}

func (l *aliasRejecter) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if l.function == "" || ptrVal(in.FunctionName) == l.function {
		l.mu.Lock()
		l.seen++
		hit := l.seen == l.nth
		l.mu.Unlock()
		if hit {
			return nil, l.err
		}
	}
	return l.shaLambda.UpdateAlias(ctx, in, o...)
}

func twoFunctionService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
}

// The same fact (the alias was not moved) found out by the two paths ends the same way: the verify read
// that works inside the step (a timeout that did not apply, read and not repeated) and the one that fails
// and is resolved afterwards (pendingMove). Both: FAILED, exit 1, service AVAILABLE, generation and baseline
// unchanged, and the next deploy proceeds.
func TestAliasNotAppliedEndsFailedWhicheverPathFoundItOut(t *testing.T) {
	timeout := errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)")
	for name, setup := range map[string]func(e *env, d *Deps){
		"verify read works inside the step": func(e *env, d *Deps) { e.lam.RejectNext("UpdateAlias", timeout) },
		"verify read fails and is resolved later": func(e *env, d *Deps) {
			pl := &pendingMoveLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
			d.Clients.Lambda, d.Clients.Reader = pl, pl
			e.lam.RejectNext("UpdateAlias", errors.New("connection reset by peer"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, h := cbvService(t)
			before := e.cbvState(t)
			d := e.cbvDeps(cbvTraffic(0))
			setup(e, &d)

			rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

			e.requireFailedFreeWithoutChange(t, before, rep, err)
			if v := e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("the alias serves %q, want 1", v)
			}
			for _, r := range e.steps(t, rep.OperationID) {
				if r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed {
					t.Fatal("a CONFIRMED UPDATE_ALIAS (a restore row) was written for an alias that never moved")
				}
			}
			rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
			if err != nil || rep.ExitCode != ExitOK {
				t.Fatalf("the deploy right after: %v, report %+v", err, rep)
			}
			if v := e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("the alias serves %q after the second deploy, want 2", v)
			}
		})
	}
}

// Two functions: the alias of "a" moved (and is restored) and the UPDATE_ALIAS of "b" is not applied (verified
// by a read, or rejected outright): an alias moved, so ROLLED_BACK, exit 3, generation + 1, both on the
// previous version.
func TestAliasMovedAndRestoredPlusOtherNotAppliedClosesRolledBack(t *testing.T) {
	timeout := errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)")
	for name, rejection := range map[string]error{
		"b verified not applied": timeout,
		"b rejected outright":    deniedErr("UpdateAlias"),
	} {
		t.Run(name, func(t *testing.T) {
			e, h := twoFunctionService(t)
			before := e.cbvState(t)
			d := e.cbvDeps(cbvTraffic(0))
			d.Clients.Lambda = &aliasRejecter{shaLambda: d.Clients.Lambda.(shaLambda), function: e.names["b"], nth: 1, err: rejection}

			rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

			if !errors.As(err, new(*RolledBackError)) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
				t.Fatalf("err = %v, report %+v, want ROLLED_BACK with exit code 3", err, rep)
			}
			requireFree(t, e.cbvState(t), before.generation+1)
			for _, k := range []string{"a", "b"} {
				if v := e.aliasVersion(t, k); v != "1" {
					t.Fatalf("alias of %s serves %q, want 1", k, v)
				}
			}
		})
	}
}

// The first function in the plan is the one whose UPDATE_ALIAS is not applied: the run stops there, the second
// is never attempted, nothing moved: FAILED. (The run stops at the first failing step, so "the second function
// not applied after the first moved" is the only mixed order the plan can produce.)
func TestFirstFunctionAliasNotAppliedWithTheSecondNeverAttemptedEndsFailed(t *testing.T) {
	e, h := twoFunctionService(t)
	before := e.cbvState(t)
	d := e.cbvDeps(cbvTraffic(0))
	d.Clients.Lambda = &aliasRejecter{shaLambda: d.Clients.Lambda.(shaLambda), function: e.names["a"], nth: 1, err: deniedErr("UpdateAlias")}

	rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

	e.requireFailedFreeWithoutChange(t, before, rep, err)
	for _, k := range []string{"a", "b"} {
		if v := e.aliasVersion(t, k); v != "1" {
			t.Fatalf("alias of %s serves %q, want 1", k, v)
		}
	}
}

// One function: a stage moved and was CONFIRMED, then a later move is rejected. The alias DID move, so the
// restore runs and the operation closes ROLLED_BACK (an applied and restored move is never read as "not moved").
func TestLaterStageRejectedAfterAnEarlierOneMovedClosesRolledBack(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	d := e.cbvDeps(cbvTraffic(0))
	d.Clients.Lambda = &aliasRejecter{shaLambda: d.Clients.Lambda.(shaLambda), nth: 2, err: deniedErr("UpdateAlias")}

	rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

	if !errors.As(err, new(*RolledBackError)) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
	requireFree(t, e.cbvState(t), before.generation+1)
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want 1", v)
	}
}

// failStep with an alias asked to move but every alias seen unmoved (restoreAll restores nothing) closes
// FAILED only when the failing step is a DEFINITE rejection of a call that cannot have applied part of itself
// and the ledger holds no applied or pending alias move. Each guard has its own test; without it the
// operation would be released over an effect nobody checked.

// A multi-call step (SYNC_TRIGGERS) rejected without a verify may have applied part of its calls: BLOCKED even
// though the rejection is definite and every alias reads unmoved.
func TestFailStepWithAliasesUnmovedBlocksAMultiCallRejection(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepSyncTriggers, &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}, nil)
	_, err := x.failStep(serr) // x.moveOrder = ["a"]: the alias was asked to move
	assertBlocked(t, err)
}

// A CONFIRMED UPDATE_ALIAS in the ledger while AWS reads the alias unmoved (someone put it back) is not "no alias
// touched": a definite rejection of a single-call step does not release the operation, it BLOCKS.
func TestFailStepWithAliasesUnmovedBlocksWhenTheLedgerHoldsAConfirmedMove(t *testing.T) {
	_, s, x := notMoved(t)
	if _, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepUpdateAlias, Function: "x", Desired: "{}",
		Call: func(context.Context) (string, error) { return "", nil }}); err != nil {
		t.Fatal(err)
	}
	serr := inject(t, s, model.StepPublishVersion, &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}, nil)
	_, err := x.failStep(serr)
	assertBlocked(t, err)
}

// rollbackIfMoved restores the alias in the step when an earlier UPDATE_ALIAS of the SAME function is CONFIRMED
// (a stage that moved), even though the failing move is a definite rejection; it skips the restore only for a
// function whose ledger holds no applied move. Observed on the executor: x.restored and the alias on AWS.
func TestRollbackIfMovedRestoresAFunctionWhoseEarlierStageMoved(t *testing.T) {
	e, s, x := movedA(t) // a's UPDATE_ALIAS is CONFIRMED and the alias serves the new version
	serr := inject(t, s, model.StepUpdateAlias, deniedErr("UpdateAlias"), nil)
	var aps PlanStep
	for _, ps := range s.Plan.Steps {
		if ps.Kind == model.StepUpdateAlias {
			aps = ps
		}
	}
	p, b, err := x.params(aps)
	if err != nil {
		t.Fatal(err)
	}
	if x.moveNeverApplied(aps.Function, serr) {
		t.Fatal("an alias with a CONFIRMED move in the ledger was read as never moved")
	}
	_ = x.rollbackIfMoved(aps.Function, p, b, serr)
	if !x.restored[aps.Function] {
		t.Fatal("the moved alias was not restored in the step")
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v, want back on 1", v, w)
	}
}
