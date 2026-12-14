package run

import (
	"errors"
	"testing"
	"time"

	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func TestKitIsWiredWithTheLeaseGuardAndSeededRevisions(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	if s.Kit == nil || s.Kit.Engine == nil || s.Kit.Lambda == nil || s.Kit.Lifecycle == nil || s.Kit.Runtime == nil {
		t.Fatalf("kit = %+v", s.Kit)
	}
	name := e.names["a"]
	if want := s.Observed.Functions["a"].RevisionID; want == "" || s.Kit.Revisions.Current(name) != want {
		t.Fatalf("revision not seeded: %q want %q", s.Kit.Revisions.Current(name), want)
	}
	var code *lambdasteps.Code
	for _, st := range s.Plan.Steps {
		if st.Spec.Code != nil {
			code = st.Spec.Code
		}
	}
	if code == nil {
		t.Fatal("no UPDATE_CODE in the plan")
	}
	s.renewer.Stop() // nobody renews from here on
	// With less than 30 s of lease left the guard refuses before any AWS call.
	e.clk.Advance(time.Duration(s.Lease.ExpiresAt()-e.clk.Now().UnixMilli())*time.Millisecond - 29*time.Second)
	before := e.lam.CallCount("UpdateFunctionCode")
	_, err := s.Kit.Revisions.UpdateCode(t.Context(), *code)
	if !errors.Is(err, store.ErrLeaseTooShort) && !errors.Is(err, store.ErrLeaseExpired) {
		t.Fatalf("err = %v, want a lease guard error", err)
	}
	if e.lam.CallCount("UpdateFunctionCode") != before {
		t.Fatal("Lambda was called with the lease about to expire")
	}
}
