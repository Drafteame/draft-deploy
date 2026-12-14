package run

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func fastDevInput(t *testing.T, stage string, in Input, f strategy.Flags) Input {
	t.Helper()
	r, err := strategy.Resolve(stage, nil, f)
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyDirect, r.Policy()
	return in
}

// Dev and feature: a direct release with no watch waits only for the final pings, 1 s apart, whatever the traffic of the
// functions (a function with traffic included: the watch is off, not skipped).
func TestFastDevDirectReleaseHasNoWatch(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		t.Run(stage, func(t *testing.T) {
			e, in, _, d := parService(t, 3, 3)
			d.Clients.Metrics = &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
			rep, err := Deploy(t.Context(), d, fastDevInput(t, stage, in, strategy.Flags{}))
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("Deploy: %v %+v", err, rep)
			}
			if n := countSleeps(e, 20*time.Second); n != 0 {
				t.Fatalf("%d sleeps of 20 s: no watch in %s", n, stage)
			}
			if n := countSleeps(e, 1*time.Second); n != strategy.FinalPings-1 {
				t.Fatalf("%d gaps of 1 s, want %d", n, strategy.FinalPings-1)
			}
		})
	}
}

// Only the wait changed: a ping that fails with no watch still rolls the release back, as it always did.
func TestFastDevFailedPingStillRollsBack(t *testing.T) {
	e, in, _, d := parService(t, 3, 3)
	var mu sync.Mutex
	pings := 0
	e.lam.SetInvokeHandler(e.names["f01"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		mu.Lock()
		defer mu.Unlock()
		pings++
		if pings >= 2 { // the second of the three final pings fails
			return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
		}
		return fakes.InvokeResult{StatusCode: 200, Payload: []byte(`{}`)}, nil
	})
	rep, err := Deploy(t.Context(), d, fastDevInput(t, "dev", in, strategy.Flags{}))
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v, want ROLLED_BACK", err, rep)
	}
	e.requireAliasesOn(t, 3, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
}

// Safe deploy: the 60 s watch is back in dev and feature (three pings 20 s apart) even when no function has traffic.
func TestSafeDeployWatchesSixtySeconds(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		t.Run(stage, func(t *testing.T) {
			e, in, _, d := parService(t, 2, 2)
			cw := &cwBatch{traffic: func(string) bool { return false }, green: func(string) float64 { return 0 }}
			d.Clients.Metrics = cw
			rep, err := Deploy(t.Context(), d, fastDevInput(t, stage, in, strategy.Flags{SafeDeploy: true}))
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("Deploy: %v %+v", err, rep)
			}
			if n := countSleeps(e, 20*time.Second); n != 3 {
				t.Fatalf("%d sleeps of 20 s, want 3 (a 60 s watch)", n)
			}
			if cw.dataCalls == 0 {
				t.Fatal("the watch never read CloudWatch")
			}
		})
	}
}

// Safe deploy: an error of the new version during the watch rolls the release back, on a function with no traffic of its
// own (the errors come from the tests a developer runs against dev).
func TestSafeDeployErrorDuringTheWatchRollsBack(t *testing.T) {
	e, in, _, d := parService(t, 2, 2)
	d.Clients.Metrics = &cwBatch{
		traffic: func(string) bool { return false },
		green:   func(fn string) float64 { return map[bool]float64{true: 3, false: 0}[strings.Contains(fn, "f01")] },
	}
	rep, err := Deploy(t.Context(), d, fastDevInput(t, "dev", in, strategy.Flags{SafeDeploy: true}))
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v, want ROLLED_BACK", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
	// The same errors without safe deploy do not stop a dev release: they show up in Datadog afterwards.
	e2, in2, _, d2 := parService(t, 2, 2)
	d2.Clients.Metrics = &cwBatch{traffic: func(string) bool { return false }, green: func(string) float64 { return 3 }}
	if rep, err := Deploy(t.Context(), d2, fastDevInput(t, "dev", in2, strategy.Flags{})); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("plain dev: %v %+v, want SUCCEEDED", err, rep)
	}
	e2.requireAliasesOn(t, 2, "2")
}

// The warning of a function whose traffic could not be measured says what its plan does, not that a watch exists.
func TestUnmeasuredConsequenceFollowsThePlan(t *testing.T) {
	direct := func(watch time.Duration) *strategy.Rollout {
		return &strategy.Rollout{Strategy: config.StrategyDirect, Watch: watch}
	}
	for _, tc := range []struct {
		name string
		r    *strategy.Rollout
		want string
	}{
		{"dev default: no watch", direct(0), "no watch"},
		{"safe deploy: watch", direct(60 * time.Second), "keeps its 1m0s watch"},
		{"gradual", &strategy.Rollout{Strategy: config.StrategyGradual}, "healthcheck and the errors of each stage"},
		{"no resolved rollout", nil, "goes on"},
	} {
		if got := unmeasuredConsequence(tc.r); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q lacks %q", tc.name, got, tc.want)
		}
	}
}
