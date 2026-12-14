package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A provisioned concurrency that fails AFTER the alias flipped restores the previous
// version (the default deploy rolls the alias back too) and the operation closes
// ROLLED_BACK.
func TestExecuteProvisionedFailureAfterTheFlipRestoresTheAlias(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	e.lam.RejectNext("PutProvisionedConcurrencyConfig", &lambdatypes.InvalidParameterValueException{Message: ptr("no")})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("alias on %q, want 1", v)
	}
	rows := e.steps(t, res.OpID)
	if last := rows[len(rows)-1]; last.Kind != model.StepValidateService || last.Status != model.StepConfirmed {
		t.Fatalf("the restored service was not validated: %+v", last)
	}
}

// With two aliases moved and the second function failing its validation, BOTH
// are restored (reverse order of the movement, each validated) and, since the failed
// step is a validation (nothing applied), the operation closes ROLLED_BACK.
func TestExecuteTwoMovedAliasesAreBothRestoredAndCloseRolledBack(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["b"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack {
		t.Fatalf("err = %v result %+v", err, res)
	}
	for _, k := range []string{"a", "b"} {
		if v, w := aliasOf(t, e, k); v != "1" || len(w) != 0 {
			t.Fatalf("%s alias = %s %v, want the previous version", k, v, w)
		}
	}
}

// What the close checks against AWS: a function that is not Active, a provisioned
// concurrency that is not READY, a deleted function that still exists. None closes.
func TestExecuteRefusesToCloseOnAFinalStateThatIsNotGood(t *testing.T) {
	for name, edit := range map[string]func(*model.Snapshot){
		"function failed": func(s *model.Snapshot) { fs := s.Functions["a"]; fs.State = "Failed"; s.Functions["a"] = fs },
		"update failed":   func(s *model.Snapshot) { fs := s.Functions["a"]; fs.LastUpdateStatus = "Failed"; s.Functions["a"] = fs },
		"deleted function still there": func(s *model.Snapshot) {
			s.Functions["old"] = model.FunctionSnapshot{Name: rService + "-" + rStage + "-old", Exists: true, State: "Active"}
		},
		"provisioned not ready": func(s *model.Snapshot) {
			fs := s.Functions["a"]
			n := int32(2)
			fs.ProvisionedConcurrency, fs.ProvisionedStatus = &n, "IN_PROGRESS"
			s.Functions["a"] = fs
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.serverlessFn("old", "code-old")
			e.seedService()
			cfg := baseConfig()
			cfg["provisionedConcurrency"] = set(2)
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
			d := e.finalObserve(edit)(e.execDeps())
			s, err := Run(t.Context(), d, e.execInput(h, "x1"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			_, err = s.Execute()
			var be *BlockedError
			if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed {
				t.Fatalf("err = %v", err)
			}
			if st, _ := e.store.GetState(t.Context(), rPK); st.Generation != 1 {
				t.Fatalf("closed anyway: %+v", st)
			}
		})
	}
}

// ReadAliasBaseline: no class recorded for an alias that existed, and a class this
// build does not know, both read as LOW (X6 reads an empty one as "with traffic").
func TestReadAliasBaselineReadsMissingAndUnknownClassesAsLow(t *testing.T) {
	e := newEnv(t)
	for fn, row := range map[string]model.FunctionRow{
		"none":    {BlueVersion: "7"},
		"unknown": {BlueVersion: "7", TrafficClass: "bursty"},
		"traffic": {BlueVersion: "7", TrafficClass: model.TrafficWithTraffic},
		"new":     {},
	} {
		row.Key = model.Key{PK: rPK, SK: model.FunctionSK("op-1", fn)}
		row.Classification, row.Revision = model.ClassCodeOnly, 1
		if err := e.store.Do(t.Context(), store.Create(row)); err != nil {
			t.Fatal(err)
		}
	}
	for fn, want := range map[string]alias.Baseline{
		"none": {BlueVersion: "7", Traffic: "low"}, "unknown": {BlueVersion: "7", Traffic: "low"},
		"traffic": {BlueVersion: "7", Traffic: "with_traffic"}, "new": {},
	} {
		got, err := ReadAliasBaseline(t.Context(), e.store, rPK, "op-1", fn)
		if err != nil || got != want {
			t.Errorf("%s: %+v (%v), want %+v", fn, got, err, want)
		}
	}
}

// The gates of rollbackIfMoved: a function whose alias did not move is not reverted,
// and a new alias (no BlueVersion) has nothing to restore, even after a FAILED step.
func TestRollbackIfMovedGates(t *testing.T) {
	for name, tc := range map[string]struct {
		attempted bool
		blue      string
	}{"alias not moved": {false, "1"}, "new alias": {true, ""}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			s := mustRunExec(t, e, e.execInput(h, "x1"))
			x := newExecutor(s)
			cause := errors.New("cause")
			if _, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepValidateStage, Function: "f", Desired: "{}",
				Call: func(context.Context) (string, error) { return "", &lambdatypes.InvalidParameterValueException{} }}); err == nil {
				t.Fatal("the step must fail")
			}
			x.attempted["a"] = tc.attempted
			before := len(e.steps(t, s.Op.SK[len("OP#"):]))
			err := x.rollbackIfMoved("a", alias.Params{Function: e.names["a"], Alias: "live", Version: "2"}, alias.Baseline{BlueVersion: tc.blue}, cause)
			if err != cause || len(e.steps(t, s.Op.SK[len("OP#"):])) != before || e.lam.CallCount("UpdateAlias") != 0 {
				t.Fatalf("rolled back: err %v, steps %d -> %d, UpdateAlias %d", err, before, len(e.steps(t, s.Op.SK[len("OP#"):])), e.lam.CallCount("UpdateAlias"))
			}
		})
	}
}

// The operation phase write is conditional on the direction: an OP that turned to
// ROLLBACK is not written as a forward one.
func TestWriteOpRefusesAnOperationThatIsNoLongerForward(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	if err := x.writeOpDir(model.OpRollingBack, model.PhaseRestoring, model.DirectionRollback); err != nil {
		t.Fatal(err)
	}
	x2 := newExecutor(s)
	x2.opRev = x.opRev
	if err := x2.writeOp(model.OpRunning, model.PhaseRollingOut); err == nil {
		t.Fatal("a ROLLBACK operation was written as forward")
	}
}

// The alias baseline is written once: a row that already has one is not overwritten.
func TestPersistBaselinesNeverOverwrites(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	opID := s.Op.SK[len("OP#"):]
	x := newExecutor(s)
	x.baselines["a"] = alias.Baseline{BlueVersion: "1", Traffic: "low"}
	if err := x.persistBaselines(); err != nil {
		t.Fatal(err)
	}
	x.baselines["a"] = alias.Baseline{BlueVersion: "9", Traffic: "with_traffic"}
	if err := x.persistBaselines(); err == nil {
		t.Fatal("a second write was accepted")
	}
	if row, _ := e.store.GetFunction(t.Context(), rPK, opID, "a"); row.BlueVersion != "1" || row.TrafficClass != model.TrafficLow {
		t.Fatalf("overwritten: %+v", row)
	}
}

// A process that lost the lease cannot persist the baseline: the write is refused by
// the fence and nothing reaches the row.
func TestPersistBaselinesIsFencedByTheLease(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	x.baselines["a"] = alias.Baseline{BlueVersion: "5", Traffic: "low"}
	stealLease(t, e, s)
	if err := x.persistBaselines(); err == nil {
		t.Fatal("a process without the lease wrote the baseline")
	}
	if row, _ := e.store.GetFunction(t.Context(), rPK, s.Op.SK[len("OP#"):], "a"); row.BlueVersion != "" || row.TrafficClass != "" {
		t.Fatalf("the row was written without the lease: %+v", row)
	}
}

// The block is written with a context of its own: the work context is canceled (the
// renewer does it) and the block must still reach DynamoDB.
func TestBlockIsWrittenEvenWhenTheWorkContextIsCanceled(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.flaky.DynamoDB = honorCtx{e.ddb} // before any goroutine uses it
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		s.cancel(ErrRenewalFailed)
		return fakes.InvokeResult{}, nil
	})
	_, err = s.Execute()
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v", err)
	}
	if st, _ := e.store.GetState(t.Context(), rPK); st.Availability != model.AvailabilityBlocked {
		t.Fatalf("the block never reached the table: %+v", st)
	}
}

// honorCtx refuses every write with a canceled context, as the real client does.
type honorCtx struct{ awsapi.DynamoDB }

func (h honorCtx) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.DynamoDB.TransactWriteItems(ctx, in, o...)
}

func (h honorCtx) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.DynamoDB.UpdateItem(ctx, in, o...)
}

// A runtime field (reserved concurrency) between the code update and the publish
// may move the RevisionId of the function; the Kit re-reads it, so the publish does
// not fail with a 412 of our own making (M23).
func TestExecuteRereadsTheRevisionAfterARuntimeField(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["concurrency"] = set(5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	d := e.execDeps()
	ml := &moveRevisionLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
	d.Clients.Lambda = ml
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if ml.n == 0 {
		t.Fatal("the concurrency call never moved the revision: the check is vacuous")
	}
	if !slices.Contains(stepKinds(e.steps(t, res.OpID)), model.StepUpdateUnpublishedField) {
		t.Fatal("no runtime field step ran: the check would be vacuous")
	}
}

// moveRevisionLambda moves the RevisionId of the function on every concurrency call,
// as a Lambda that bumps it would (the fake of B1 does not, and T0 has not measured
// it): the test double that makes the re-read after a runtime field matter.
type moveRevisionLambda struct {
	shaLambda
	n int
}

func (l *moveRevisionLambda) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	out, err := l.shaLambda.PutFunctionConcurrency(ctx, in, o...)
	if err == nil {
		l.n++
		_, err = l.shaLambda.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: in.FunctionName, Description: ptr(fmt.Sprintf("bump-%d", l.n))})
	}
	return out, err
}

// validatedPassed (what lets stale triggers be removed) is set only by a validation
// that ran a REAL healthcheck: with the healthcheck on it is true, with it off it is not.
func TestValidatedPassedFollowsTheHealthcheck(t *testing.T) {
	for name, enabled := range map[string]bool{"healthcheck on": true, "healthcheck off": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			in := e.execInput(h, "x1")
			in.Health.Enabled = enabled
			in.Strategy = "direct"
			s := mustRunExec(t, e, in)
			x := newExecutor(s)
			if _, err := x.execute(); err != nil {
				t.Fatal(err)
			}
			if x.validatedPassed != enabled {
				t.Fatalf("validatedPassed = %v, want %v", x.validatedPassed, enabled)
			}
		})
	}
}

// What the close checks about reserved concurrency, tags and a function that is still
// Pending (waited for, not refused).
func TestExecuteFinalCheckReservedTagsAndPending(t *testing.T) {
	cfgOf := func() map[string]model.ManifestField {
		cfg := baseConfig()
		cfg["concurrency"] = set(5)
		cfg["tags"] = set(map[string]string{"team": "x"})
		return cfg
	}
	run := func(t *testing.T, edit func(*model.Snapshot)) (*Result, error, *env) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfgOf()})
		s, err := Run(t.Context(), e.finalObserve(edit)(e.execDeps()), e.execInput(h, "x1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Finish(nil) })
		res, err := s.Execute()
		return res, err, e
	}
	t.Run("reserved concurrency differs", func(t *testing.T) {
		_, err, _ := run(t, func(s *model.Snapshot) {
			fs := s.Functions["a"]
			n := int32(9)
			fs.ReservedConcurrency = &n
			s.Functions["a"] = fs
		})
		var be *BlockedError
		if !errors.As(err, &be) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("tag missing", func(t *testing.T) {
		_, err, _ := run(t, func(s *model.Snapshot) { fs := s.Functions["a"]; fs.Tags = map[string]string{}; s.Functions["a"] = fs })
		var be *BlockedError
		if !errors.As(err, &be) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("pending is waited for", func(t *testing.T) {
		calls := 0
		res, err, _ := run(t, func(s *model.Snapshot) {
			calls++
			if calls == 1 {
				fs := s.Functions["a"]
				fs.State = "Pending"
				s.Functions["a"] = fs
			}
		})
		if err != nil || res.Status != model.OpSucceeded || calls < 2 {
			t.Fatalf("err %v result %+v observations %d: Pending must be waited for and observed again", err, res, calls)
		}
	})
}

// A restored function does not close ROLLED_BACK if the work context was canceled
// (the lease may be going): it blocks instead.
func TestFailStepDoesNotCloseRolledBackWithACanceledContext(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	x.attempted["a"], x.justRestored = true, "a"
	s.cancel(ErrRenewalFailed)
	_, err := x.failStep(errors.New("validation failed"))
	var be *BlockedError
	var rb *RolledBackError
	if errors.As(err, &rb) || !errors.As(err, &be) {
		t.Fatalf("err = %v", err)
	}
	if op, _ := e.store.GetOp(t.Context(), rPK, s.Op.SK[len("OP#"):]); op.Direction != model.DirectionForward {
		t.Fatalf("the operation was turned to %s with a canceled context", op.Direction)
	}
}

// A closed UPDATE_ALIAS (CONFIRMED or FAILED) is not a pending move: nothing is
// resolved and the ledger does not change.
func TestResolvePendingMoveIgnoresClosedMoves(t *testing.T) {
	for name, fail := range map[string]bool{"confirmed": false, "failed": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			s := mustRunExec(t, e, e.execInput(h, "x1"))
			x := newExecutor(s)
			if err := x.start(); err != nil {
				t.Fatal(err)
			}
			for _, ps := range s.Plan.Steps {
				if ps.Kind == model.StepPreflight {
					break
				}
				if err := x.step(ps); err != nil {
					t.Fatal(err)
				}
			}
			p, _, _ := x.params(s.Plan.Steps[2])
			mv := alias.Move{Function: p.Function, Alias: "live", Version: p.Version, GreenPercent: 50, Blue: "1", From: "1", NoHealthcheck: true}
			x.lastMove["a"] = mv
			if fail {
				e.lam.RejectNext("UpdateAlias", &lambdatypes.InvalidParameterValueException{Message: ptr("no")})
			}
			_, merr := s.Kit.Alias.MoveAlias(t.Context(), mv)
			if (merr != nil) != fail {
				t.Fatalf("move err = %v", merr)
			}
			before := len(e.steps(t, s.Op.SK[len("OP#"):]))
			if out, err := x.resolvePendingMove("a"); out != moveNothingPending || err != nil || len(e.steps(t, s.Op.SK[len("OP#"):])) != before {
				t.Fatalf("outcome %v err %v", out, err)
			}
		})
	}
}
