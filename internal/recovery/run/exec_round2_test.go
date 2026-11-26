package run

import (
	"context"
	"errors"
	"slices"
	"testing"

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

// With more than one alias moved in the run, a late failure is not a clean rollback:
// the failing function is restored, the operation BLOCKS for R4.
func TestExecuteFailureWithTwoAliasesMovedBlocksInsteadOfClosingRolledBack(t *testing.T) {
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
	var be *BlockedError
	if !errors.As(err, &be) || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v := e.aliasVersion(t, "b"); v != "1" {
		t.Fatalf("b is on %q: the failing function must be restored", v)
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
			s := mustRun(t, e, e.execInput(h, "x1"))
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
	s := mustRun(t, e, e.execInput(h, "x1"))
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

// The alias baseline is written once: a row that already has one is not
// overwritten, and a process that lost the lease cannot write it.
func TestPersistBaselinesNeverOverwritesAndIsFenced(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.execInput(h, "x1"))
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
	stealLease(t, e, s)
	x.baselines["a"] = alias.Baseline{BlueVersion: "5"}
	if err := x.persistBaselines(); err == nil {
		t.Fatal("a process without the lease wrote the baseline")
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
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !slices.Contains(stepKinds(e.steps(t, res.OpID)), model.StepUpdateUnpublishedField) {
		t.Fatal("no runtime field step ran: the check would be vacuous")
	}
}
