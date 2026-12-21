package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

// A deploy against a service that an earlier deploy left BLOCKED ends with exit code 2 and the blocked outcome: an error that says
// new deploys are paused and names the next step, which the CI renders as the blocked message with its recovery button.
func TestDeployAgainstABlockedServiceEndsWithTheBlockedOutcome(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	name := e.names["a"]
	// A change in the console: the first deploy finds the drift and blocks the service.
	e.lam.UpdateFunctionConfiguration(t.Context(), &lambdaUpdate{FunctionName: ptr(name), MemorySize: ptr(int32(256))})
	pub, _ := e.lam.PublishVersion(t.Context(), &lambdaPublish{FunctionName: ptr(name)})
	e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(name), Name: ptr("live"), FunctionVersion: pub.Version})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	first, err1 := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err1 == nil {
		t.Fatal("the first deploy did not stop at the drift")
	}
	// The run that finds the drift names the function, the field and both values.
	o1 := BuildOutcome(err1, first, rService, rStage, outcome.Env{})
	if o1.ID != outcome.BlockedDrift || !strings.Contains(o1.What, "changed outside draft-deploy:** a ") || !strings.Contains(o1.What, "→") {
		t.Fatalf("first outcome = %s, what %q; want blocked.drift naming function a and old → new", o1.ID, o1.What)
	}
	if st := e.state(t); st.Availability != model.AvailabilityBlocked {
		t.Fatalf("availability = %s, want the service BLOCKED", st.Availability)
	}

	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x2"))
	if !errors.Is(err, ErrServiceBlocked) || rep.ExitCode != ExitBlocked {
		t.Fatalf("deploy of the blocked service = %+v, %v, want ErrServiceBlocked with exit code %d", rep, err, ExitBlocked)
	}
	// The next deploy says the same thing (a drift, with what changed and how to continue), not "resume or roll back".
	o := BuildOutcome(err, rep, rService, rStage, outcome.Env{})
	if o.ID != outcome.BlockedDrift || o.Severity != outcome.SeverityError || o.ImpactKind != "paused" || o.Action == "" {
		t.Fatalf("outcome = %s (%s, impact %q), action %q; want blocked.drift, an error that pauses deploys, with an action", o.ID, o.Severity, o.ImpactKind, o.Action)
	}
	if o.What != o1.What {
		t.Fatalf("what of the second run = %q, want the one of the run that found the drift: %q", o.What, o1.What)
	}
	if !strings.Contains(o.Action, "`adopt` with a reason") || strings.Contains(o.Action, "finish it with") {
		t.Fatalf("action = %q, want adopt and no resume", o.Action)
	}
	if !strings.Contains(err.Error(), "blocked by a drift") || !strings.Contains(err.Error(), "run adopt with a --reason") {
		t.Fatalf("error = %q, want it to say it is a drift and how to continue", err)
	}
}

// An operation blocked by something other than a drift keeps the open-operation outcome.
func TestBlockedServiceWithoutADriftKeepsTheOpenOperationOutcome(t *testing.T) {
	err := &ServiceBlockedError{OpID: "op-1", Reason: model.BlockAWSError}
	o := BuildOutcome(err, Report{ExitCode: ExitBlocked}, rService, rStage, outcome.Env{})
	if o.ID != outcome.BlockedOther {
		t.Fatalf("outcome = %s, want blocked.other", o.ID)
	}
}
