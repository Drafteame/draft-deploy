package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// model cannot import telemetry, so it has its own TrafficClass: the values must be
// the same, because the row stores one and X6 reads the other.
func TestModelTrafficClassMatchesTelemetry(t *testing.T) {
	for _, p := range []struct {
		m model.TrafficClass
		t telemetry.TrafficClass
	}{{model.TrafficLow, telemetry.TrafficLow}, {model.TrafficWithTraffic, telemetry.TrafficWithTraffic}} {
		if string(p.m) != string(p.t) {
			t.Errorf("model %q != telemetry %q", p.m, p.t)
		}
	}
}

// beforeAlias runs hook just before every UpdateAlias reaches AWS.
type beforeAlias struct {
	shaLambda
	hook func()
}

func (b beforeAlias) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	b.hook()
	return b.shaLambda.UpdateAlias(ctx, in, o...)
}

// The Baseline of X6 is in the FUNCTION row BEFORE the alias moves, written once
// with the class that was measured.
func TestExecutePersistsTheAliasBaselineBeforeTheFirstMove(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.execDeps()
	var opID string
	checked := 0
	d.Clients.Lambda = beforeAlias{shaLambda: d.Clients.Lambda.(shaLambda), hook: func() {
		if checked++; checked != 1 {
			return
		}
		row, err := e.store.GetFunction(t.Context(), rPK, opID, "a")
		if err != nil || row.BlueVersion != "1" || row.TrafficClass != model.TrafficLow {
			t.Errorf("at the first alias move the row is %+v (%v)", row, err)
		}
	}}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	opID = s.Op.SK[len("OP#"):]
	if _, err := s.Execute(); err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("the alias never moved: the check was vacuous")
	}
	row, _ := e.store.GetFunction(t.Context(), rPK, opID, "a")
	if row.Revision != 2 {
		t.Fatalf("revision = %d: the baseline must be written exactly once", row.Revision)
	}
}

// A reader with no memory of the process (R3, R4) rebuilds the Baseline from the
// rows the deploy wrote and restores the alias after a crash that came after the
// move: the stage validation was running (INTENT), the alias was split.
func TestReaderRebuildsTheBaselineAndRollsBackAfterACrashPastTheMove(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	opID := s.Op.SK[len("OP#"):]
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["a"], "live", func(string, []byte) (fakes.InvokeResult, error) {
		panic("process killed")
	})
	func() {
		defer func() { _ = recover() }()
		_, _ = s.Execute()
	}()
	s.Finish(nil)
	if _, w := aliasOf(t, e, "a"); len(w) == 0 {
		t.Fatal("the alias is not split: the crash did not come after the move")
	}
	e.lam.SetInvokeHandler(e.names["a"], "live", nil)

	// A new process: takes the turn, knows nothing but the store.
	e.clk.Advance(store.LeaseDuration + time.Minute)
	other, _ := store.NewOwner(9999, 1, "r3")
	lease, err := e.store.TakeOver(t.Context(), rPK, other)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadAliasBaseline(t.Context(), e.store, rPK, opID, "a")
	if err != nil || b.BlueVersion != "1" || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("rebuilt baseline = %+v (%v)", b, err)
	}
	k, err := newKit(t.Context(), kitInput{pk: rPK, opID: opID, execID: other.Name, lease: lease, store: e.store, clients: e.execDeps().Clients, clock: e.clk, observed: s.Observed})
	if err != nil {
		t.Fatal(err)
	}
	// The INTENT of the validation is closed FAILED (R3 never confirms a validation).
	if _, err := k.Engine.Resolve(t.Context(), engine.ResolveSpec{Verify: func(context.Context) (bool, string, error) { return false, "", nil }}); err == nil {
		t.Fatal("the pending validation must close FAILED")
	}
	p := alias.Params{Function: e.names["a"], Alias: "live", Version: "2", Health: alias.Health{Enabled: true}}
	if _, err := k.Alias.RollbackAlias(t.Context(), p, b); err != nil {
		t.Fatalf("RollbackAlias with the rebuilt baseline: %v", err)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
}

func aliasOf(t *testing.T, e *env, key string) (string, map[string]float64) {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: ptr(e.names[key]), Name: ptr("live")})
	if err != nil {
		t.Fatal(err)
	}
	var w map[string]float64
	if out.RoutingConfig != nil {
		w = out.RoutingConfig.AdditionalVersionWeights
	}
	return ptrVal(out.FunctionVersion), w
}

// A bake that fails AFTER the alias reached 100% still rolls back to the version
// of the Baseline taken before: recomputing it then would say BlueVersion = green
// and the rollback would have nowhere to go.
func TestFailedBakeRollsBackToTheBaselineTakenBeforeTheMove(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if _, w := aliasOf(t, e, "a"); len(w) == 0 && version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) {
		t.Fatalf("err = %v", err)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%% (blocked at step %d)", v, w, res.BlockStep)
	}
}
