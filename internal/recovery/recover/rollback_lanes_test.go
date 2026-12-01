package recover

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// laneState is what the ledger and AWS hold of ONE function when a deploy of several functions in parallel is cut
// (design 3.5). The functions are written in the order of the table, interleaved the way the lanes interleave.
type laneState string

const (
	lsBlue          laneState = "blue"               // never moved, no row
	lsConfirmed     laneState = "moved-confirmed"    // UPDATE_ALIAS CONFIRMED, alias on green
	lsIntentApplied laneState = "intent-applied"     // UPDATE_ALIAS INTENT, AWS already has it
	lsIntentNot     laneState = "intent-not-applied" // UPDATE_ALIAS INTENT, the call never landed
	lsUnknownApp    laneState = "unknown-applied"    // UPDATE_ALIAS UNKNOWN, AWS has it
	lsStageIntent   laneState = "stage-intent"       // moved, VALIDATE_STAGE INTENT
	lsStageDone     laneState = "stage-confirmed"    // moved, VALIDATE_STAGE CONFIRMED
	lsServiceIntent laneState = "service-intent"     // moved, VALIDATE_SERVICE INTENT
	lsCfgIntent     laneState = "config-intent"      // UPDATE_PUBLISHED_CONFIG INTENT (build phase), blue
	lsPreflightInt  laneState = "preflight-intent"   // PREFLIGHT INTENT (build phase), blue
	lsServiceDone   laneState = "service-confirmed"  // moved, VALIDATE_SERVICE CONFIRMED
)

func (s laneState) servesGreen() bool {
	switch s {
	case lsBlue, lsIntentNot, lsCfgIntent, lsPreflightInt:
		return false
	}
	return true
}

func (s laneState) pending() bool {
	switch s {
	case lsIntentApplied, lsIntentNot, lsUnknownApp, lsStageIntent, lsServiceIntent, lsCfgIntent, lsPreflightInt:
		return true
	}
	return false
}

// writeLane writes the rows of one function in the given state.
func (f *rbFx) writeLane(key string, s laneState) {
	f.t.Helper()
	name := rbName(key)
	val := func(kind model.StepKind, st model.StepStatus) {
		f.step(kind, st, map[string]any{"alias": "live", "function": name, "kind": "stage", "version": "2"})
	}
	switch s {
	case lsBlue:
	case lsConfirmed:
		f.moveToGreen(key, model.StepConfirmed)
	case lsIntentApplied:
		f.green(key, model.StepIntent, true)
	case lsIntentNot:
		f.green(key, model.StepIntent, false)
	case lsUnknownApp:
		f.green(key, model.StepUnknown, true)
	case lsStageIntent:
		f.moveToGreen(key, model.StepConfirmed)
		val(model.StepValidateStage, model.StepIntent)
	case lsStageDone:
		f.moveToGreen(key, model.StepConfirmed)
		val(model.StepValidateStage, model.StepConfirmed)
	case lsServiceIntent:
		f.moveToGreen(key, model.StepConfirmed)
		val(model.StepValidateService, model.StepIntent)
	case lsServiceDone:
		f.moveToGreen(key, model.StepConfirmed)
		val(model.StepValidateService, model.StepConfirmed)
	case lsCfgIntent:
		f.stepFn(model.StepUpdatePublishedConfig, model.StepIntent, map[string]any{"function": name}, name)
	case lsPreflightInt:
		val(model.StepPreflight, model.StepIntent)
	default:
		f.t.Fatalf("unknown lane state %q", s)
	}
}

// cutDeploy is a deploy of the functions a, b, c, d cut with each function in the given state.
func cutDeploy(t *testing.T, states []laneState) *rbFx {
	t.Helper()
	keys := []string{"a", "b", "c", "d"}[:len(states)]
	f := newRBFx(t, keys...)
	classes := map[string]model.Classification{}
	for _, k := range keys {
		classes[k] = model.ClassCodeOnly
	}
	f.startDeploy(classes)
	for i, k := range keys {
		cls := model.TrafficLow
		if i%2 == 1 {
			cls = model.TrafficWithTraffic
		}
		f.recordBaseline(k, "1", cls)
	}
	// Interleave: the lanes move one row at a time in the real run; here each lane is written whole, which is the
	// same ledger for the gate (one open row per lane at most).
	for i, k := range keys {
		f.writeLane(k, states[i])
	}
	f.block()
	return f
}

// rollbackCuts is design 3.5, rollback column, as states of 4 functions.
var rollbackCuts = []struct {
	name   string
	states []laneState
}{
	{"1 build: A config INTENT, B preflight INTENT, C and D blue", []laneState{lsCfgIntent, lsPreflightInt, lsBlue, lsBlue}},
	{"2 B1 reached, nobody moved", []laneState{lsBlue, lsBlue, lsBlue, lsBlue}},
	{"3 release moves: A, B INTENT (A applied), C moved, D blue", []laneState{lsIntentApplied, lsIntentNot, lsConfirmed, lsBlue}},
	{"3b release moves: A UNKNOWN applied, B INTENT applied, C moved, D moved", []laneState{lsUnknownApp, lsIntentApplied, lsConfirmed, lsConfirmed}},
	{"4 hold: all moved, nothing open", []laneState{lsConfirmed, lsConfirmed, lsConfirmed, lsConfirmed}},
	{"5 stage validation: A, B INTENT, C, D CONFIRMED", []laneState{lsStageIntent, lsStageIntent, lsStageDone, lsStageDone}},
	{"6 between stages: all moved and validated", []laneState{lsStageDone, lsStageDone, lsStageDone, lsStageDone}},
	{"7 100% moves: A INTENT, rest moved", []laneState{lsIntentApplied, lsConfirmed, lsConfirmed, lsConfirmed}},
	{"9 service validation: some INTENT, some CONFIRMED", []laneState{lsServiceIntent, lsServiceDone, lsServiceIntent, lsServiceDone}},
	{"10 kill with N INTENT open (every lane)", []laneState{lsIntentApplied, lsIntentApplied, lsIntentApplied, lsIntentApplied}},
	{"10b kill with N INTENT open, mixed with not applied", []laneState{lsIntentNot, lsIntentApplied, lsIntentNot, lsUnknownApp}},
	{"two functions", []laneState{lsIntentApplied, lsConfirmed}},
}

// Every cut of the table: rollback closes ROLLED_BACK, every alias is back on its previous version, nothing is
// left pending, an alias that never moved is not touched, and the result does not depend on the pool size.
func TestRollbackOfAParallelDeployCutAnywhereClosesRolledBack(t *testing.T) {
	for _, c := range rollbackCuts {
		for _, conc := range []int{1, 2, 10} {
			t.Run(fmt.Sprintf("%s/C=%d", c.name, conc), func(t *testing.T) {
				f := cutDeploy(t, c.states)
				before := f.lam.CallCount("UpdateAlias")
				in := f.input("exec-2")
				in.Concurrency = conc
				res, err := Rollback(t.Context(), f.deps(), in)
				if err != nil {
					t.Fatalf("rollback: %v (%+v)", err, res)
				}
				f.requireClosed(t, res)
				wantRestored, wantReported := 0, 0
				for i, s := range c.states {
					k := string(rune('a' + i))
					if v := f.aliasVersion(k); v != "1" {
						t.Fatalf("alias of %s serves %s, want its previous version 1", k, v)
					}
					if s.servesGreen() {
						wantRestored++
					}
					if s.servesGreen() || s == lsIntentNot {
						wantReported++ // a function found back on its previous version is reported too
					}
				}
				if got := f.lam.CallCount("UpdateAlias") - before; got != wantRestored {
					t.Fatalf("rollback moved %d aliases, want %d (only the ones that serve green)", got, wantRestored)
				}
				if len(res.Restored) != wantReported {
					t.Fatalf("Restored = %v, want %d functions", res.Restored, wantReported)
				}
				// Report order: the reverse of the first movement (a, b, c, d move in this order).
				if !slices.IsSorted(res.Restored) && !slices.IsSortedFunc(res.Restored, func(a, b string) int { return strings.Compare(b, a) }) {
					t.Fatalf("Restored = %v, want the reverse order of the movement", res.Restored)
				}
				for _, s := range f.steps() {
					if !s.Status.IsClosed() {
						t.Fatalf("step %s (%s) is still %s", s.SK, s.Kind, s.Status)
					}
				}
			})
		}
	}
}

// A pending step is closed by what AWS has, lane by lane: applied is CONFIRMED, not applied is FAILED; a validation
// is superseded (FAILED without reading AWS).
func TestRollbackResolvesEveryPendingLaneByItsOwnFunction(t *testing.T) {
	states := []laneState{lsIntentApplied, lsIntentNot, lsUnknownApp, lsStageIntent}
	f := cutDeploy(t, states)
	var open []model.Step
	for _, s := range f.steps() {
		if !s.Status.IsClosed() {
			open = append(open, s)
		}
	}
	if len(open) != 4 {
		t.Fatalf("fixture has %d open steps, want 4 (one per lane)", len(open))
	}
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	want := map[string]model.StepStatus{
		rbName("a"): model.StepConfirmed, rbName("b"): model.StepFailed, rbName("c"): model.StepConfirmed, rbName("d"): model.StepFailed,
	}
	for _, o := range open {
		if got := f.stepStatus(stepNumber(o)); got != want[o.Function] {
			t.Fatalf("%s (%s) closed %s, want %s", o.Function, o.Kind, got, want[o.Function])
		}
	}
}

// Pending steps in the same lane, or a pending step that is not the last row of its lane, are refused before the turn.
func TestRollbackRefusesAPendingStepThatIsNotTheLastOfItsLane(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.recordBaseline("b", "1", model.TrafficLow)
	f.green("a", model.StepIntent, true)
	f.moveToGreen("b", model.StepConfirmed)
	f.step(model.StepValidateStage, model.StepConfirmed, map[string]any{"alias": "live", "function": rbName("a"), "kind": "stage", "version": "2"})
	f.block()
	writes := f.db.writes.Load()
	_, err := f.rollback("exec-2")
	if !errors.Is(err, ErrRollbackPending) || !strings.Contains(err.Error(), "not the last step of its lane") {
		t.Fatalf("err = %v, want ErrRollbackPending (not the last of its lane)", err)
	}
	f.requireUntouched(t, writes)
}

// A restore that fails for one function does not stop the others, blocks the operation with the failing step, and
// running rollback again (table 12) reads AWS per function, skips what is back and finishes.
func TestRollbackCutOnOneRestoreFinishesOnTheNextRun(t *testing.T) {
	f := cutDeploy(t, []laneState{lsConfirmed, lsConfirmed, lsConfirmed, lsConfirmed})
	f.lam.RejectNext("UpdateAlias", errors.New("boom"))
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("first rollback: err = %v, want a block", err)
	}
	back := 0
	for _, k := range []string{"a", "b", "c", "d"} {
		if f.aliasVersion(k) == "1" {
			back++
		}
	}
	if back != 3 {
		t.Fatalf("%d aliases are back after the cut, want 3: one restore failing does not stop the others", back)
	}
	res, err := Rollback(t.Context(), f.deps(), RollbackInput{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", Repo: rbRepo, Owner: f.nextTurn(4900, 4901)})
	if err != nil {
		t.Fatalf("second rollback: %v", err)
	}
	f.requireClosed(t, res)
	if !res.Resumed || len(res.Restored) != 4 {
		t.Fatalf("result = %+v, want a resumed rollback that reports the 4 aliases back", res)
	}
	for _, k := range []string{"a", "b", "c", "d"} {
		if v := f.aliasVersion(k); v != "1" {
			t.Fatalf("alias of %s serves %s after the second run", k, v)
		}
	}
}

// Lenient validation (design 5.3): the restored OLD version answering non-2xx is "unverifiable" and does not fail
// the rollback; a crash (FunctionError) still does.
func TestRollbackLenientValidationOfTheRestoredVersion(t *testing.T) {
	f := cutDeploy(t, []laneState{lsConfirmed, lsConfirmed, lsConfirmed})
	f.lam.SetInvokeHandler(rbName("a"), "1", func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{Payload: []byte(`{"statusCode":404}`)}, nil
	})
	f.lam.SetInvokeHandler(rbName("b"), "1", func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"` + rbSecret + `"}`)}, nil
	})
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a", "b", "c")
	for k, h := range in.FunctionHealth {
		h.RequireHTTPStatus = true
		in.FunctionHealth[k] = h
	}
	res, err := Rollback(t.Context(), f.deps(), in)
	if !errors.Is(err, ErrRollbackUnhealthy) {
		t.Fatalf("err = %v, want ErrRollbackUnhealthy for the crash of b only", err)
	}
	f.requireClosed(t, res) // ROLLED_BACK: the aliases are back
	if len(res.Unhealthy) != 1 || !strings.HasPrefix(res.Unhealthy[0], rbName("b")+": function error") {
		t.Fatalf("Unhealthy = %v, want exactly b", res.Unhealthy)
	}
	if !containsAny(res.Warnings, "could not be verified") || !containsAny(res.Warnings, rbName("a")) {
		t.Fatalf("warnings = %v, want a to be reported as unverifiable", res.Warnings)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, rbSecret) {
			t.Fatalf("warning %q leaks the answer", w)
		}
	}
}
