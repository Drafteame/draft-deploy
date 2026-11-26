//go:build faultinject

package recover

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// richDeploy is a deploy that touched everything a rollback undoes: two aliases, a reserved
// concurrency that the deploy LOWERED (the rollback raises it back), tags, a stage promotion
// and a function it created. The rollback then has about ten steps to cut.
func richDeploy(t *testing.T) *rbFx {
	t.Helper()
	f := newRBFxWith(t, func(f *rbFx) {
		f.setReserved("a", i32(100))
		if _, err := f.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(lambdaARN(rbName("a"))), Tags: map[string]string{"env": "dev"}}); err != nil {
			t.Fatal(err)
		}
	}, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeAndConfig, "b": model.ClassCodeOnly, "c": model.ClassCreate})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.recordBaseline("b", "1", model.TrafficWithTraffic)
	f.moveToGreen("a", model.StepConfirmed)
	f.moveToGreen("b", model.StepConfirmed)
	f.setReserved("a", i32(20))
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "reserved_concurrency", "function": rbName("a"), "value": 20})
	if _, err := f.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(lambdaARN(rbName("a"))), Tags: map[string]string{"env": "prod", "new": "1"}}); err != nil {
		t.Fatal(err)
	}
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "tags_set", "function": rbName("a"), "set": map[string]string{"env": "prod", "new": "1"}})
	f.createLate("c")
	f.api.stage = "dep-2"
	f.step(model.StepReconcileHTTPAPI, model.StepConfirmed, map[string]any{"action": "reconcile", "apiId": "api1", "stage": "$default", "previousDeployment": "dep-1"})
	f.block()
	return f
}

// runDying runs rollback in its own goroutine with a hook that kills THAT goroutine at the
// cut (runtime.Goexit): nothing after the cut runs, so no block is written and the lease is
// left to expire, as when a process dies. It reports whether it died.
func runDying(t *testing.T, f *rbFx, spec string) (died bool) {
	t.Helper()
	h, herr := faults.NewCutHook(spec, func(string, fault.Phase) error { runtime.Goexit(); return nil })
	if herr != nil {
		t.Fatal(herr)
	}
	restore := faults.Install(h)
	defer restore()
	var (
		err      error
		finished bool
	)
	done := make(chan struct{})
	go func() {
		defer close(done) // runs on Goexit too
		_, err = f.rollback("exec-2")
		finished = true
	}()
	<-done
	if finished && err != nil {
		t.Fatalf("rollback ended with an error before the cut: %v", err)
	}
	return !finished
}

// Cut at EVERY step and EVERY phase of the rollback (the four points of the engine): the next
// process takes the turn, resolves what the cut left and finishes, and AWS ends as if nothing
// had been cut.
func TestRollbackCutAtEveryStepAndPhaseIsResumedAndFinishes(t *testing.T) {
	first := richDeploy(t).seq + 2 // the TAKEOVER row is the next one; the engine's steps follow it
	exercised := 0
	for seq := first; seq < first+20; seq++ {
		cutAny := false
		for _, phase := range fault.Phases {
			spec := fmt.Sprintf("%d:%s", seq, phase)
			t.Run(spec, func(t *testing.T) {
				f := richDeploy(t)
				if runDying(t, f, spec) {
					cutAny = true
					exercised++
					res, err := f.rollbackAs(f.nextTurn(4900, 4901))
					if err != nil {
						t.Fatalf("the second process: %v", err)
					}
					f.requireClosed(t, res)
					if !res.Resumed {
						t.Fatal("the second process must say it finished a rollback that had been cut")
					}
				} else {
					f.requireClosed(t, RollbackResult{Status: model.OpRolledBack, ClosedGeneration: 2})
				}
				requireEverythingBack(t, f)
			})
		}
		if !cutAny {
			break // no step has this number: the rollback is shorter
		}
	}
	if exercised < 20 {
		t.Fatalf("only %d cuts were exercised, the rollback should have at least 5 steps x 4 phases", exercised)
	}
}

func requireEverythingBack(t *testing.T, f *rbFx) {
	t.Helper()
	for _, k := range []string{"a", "b"} {
		if v := f.aliasVersion(k); v != "1" {
			t.Fatalf("alias %s = %s, want 1", k, v)
		}
	}
	if f.exists("c") {
		t.Fatal("the created function is still there")
	}
	if got := f.api.served(); got != "dep-1" {
		t.Fatalf("stage = %q, want dep-1", got)
	}
	if got := f.reserved("a"); !eqPtr(got, i32(100)) {
		t.Fatalf("reserved = %v, want 100 (max of previous and new)", deref(got))
	}
	for _, s := range f.steps() {
		if s.Status == model.StepIntent || s.Status == model.StepUnknown {
			t.Fatalf("step %s (%s) was left %s after the rollback finished", s.SK, s.Kind, s.Status)
		}
	}
	// Every alias that was put back was validated AFTER its restore, whatever was cut.
	v := readLedger(f.steps())
	for _, name := range []string{rbName("a"), rbName("b")} {
		if lr := lastRestore(v.moves[name], "1"); lr == 0 || v.validations[name] <= lr {
			t.Fatalf("%s: restore at step %d, validation at step %d: it must be validated after it came back", name, lr, v.validations[name])
		}
	}
}
