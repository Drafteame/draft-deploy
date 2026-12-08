package run

import (
	"errors"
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
	if _, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1")); err == nil {
		t.Fatal("the first deploy did not stop at the drift")
	}
	if st := e.state(t); st.Availability != model.AvailabilityBlocked {
		t.Fatalf("availability = %s, want the service BLOCKED", st.Availability)
	}

	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x2"))
	if !errors.Is(err, ErrServiceBlocked) || rep.ExitCode != ExitBlocked {
		t.Fatalf("deploy of the blocked service = %+v, %v, want ErrServiceBlocked with exit code %d", rep, err, ExitBlocked)
	}
	o := BuildOutcome(err, rep, rService, rStage, outcome.Env{})
	if o.ID != outcome.BlockedOther || o.Severity != outcome.SeverityError || o.ImpactKind != "paused" || o.Action == "" {
		t.Fatalf("outcome = %s (%s, impact %q), action %q; want blocked.other, an error that pauses deploys, with an action", o.ID, o.Severity, o.ImpactKind, o.Action)
	}
}
