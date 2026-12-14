package run

// DEV-964: a service that left draft-deploy (`exit`) is refused by every command and is onboarded again by
// `deploy --reonboard`: same checks as the first onboarding, a new photo as baseline, generation exitedGeneration+1,
// the history intact.

import (
	"context"
	"errors"
	"testing"
	"time"

	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// reonbService onboards "a" (generation 1), leaves it (EXIT at generation 1) and lets "Serverless" change the code.
func reonbService(t *testing.T) *onbEnv {
	t.Helper()
	e := newOnbEnv(t, "a")
	if res, err := Onboard(t.Context(), e.deps(), e.input("first")); err != nil || !res.Onboarded {
		t.Fatalf("first onboarding: %+v, %v", res, err)
	}
	st, err := e.store.GetState(t.Context(), onbPK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Exit(t.Context(), store.ExitInput{State: st, OpID: "op-exit-1", Actor: "role:operator", StackID: "arn:stack/tracehttp-dev/1"}); err != nil {
		t.Fatalf("exit: %v", err)
	}
	// What Serverless changed while it owned the service: a new version of the code, live.
	e.deploy(t, "a", "v2-from-serverless")
	return e
}

func (e *onbEnv) snapshotOf(t *testing.T, st model.State) model.Snapshot {
	t.Helper()
	doc, err := e.bl.Get(t.Context(), onbService, onbStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	return doc.Snapshot
}

func TestReonboardAfterAnExit(t *testing.T) {
	e := reonbService(t)
	old, _ := e.store.GetStateRaw(t.Context(), onbPK)

	res, err := Onboard(t.Context(), e.deps(), e.input("again"))
	if err != nil || !res.Onboarded || res.Generation != 2 {
		t.Fatalf("re-onboarding: %+v, %v, want generation 2", res, err)
	}
	st, err := e.store.GetState(t.Context(), onbPK) // not refused any more
	if err != nil {
		t.Fatalf("GetState after the re-onboarding: %v", err)
	}
	if st.Exited || st.Generation != 2 || st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v, want free at generation 2 and not exited", st)
	}
	if st.ExitedGeneration != 1 || st.ExitOpID != "op-exit-1" {
		t.Fatalf("the exit audit was lost: %+v", st)
	}
	// The baseline is a photo of the present: nothing Serverless changed is drift, and the old one would be.
	observed := e.observe(t)
	if d := planner.DetectDrift(ptr(e.snapshotOf(t, st)), observed); d.Drifted() {
		t.Fatalf("drift against the new baseline: %+v", d.Drifts)
	}
	if d := planner.DetectDrift(ptr(e.snapshotOf(t, old)), observed); !d.Drifted() {
		t.Fatal("control: the baseline of before the exit should show what Serverless changed as drift")
	}
	// History intact, and the ONBOARD op links the EXIT op.
	for _, id := range []string{store.OnboardOpID, "op-exit-1"} {
		if _, err := e.store.GetOp(t.Context(), onbPK, id); err != nil {
			t.Fatalf("op %s is gone: %v", id, err)
		}
	}
	op, err := e.store.GetOp(t.Context(), onbPK, store.ReonboardOpID(2))
	if err != nil || op.Kind != model.OpKindOnboard || op.Status != model.OpAdopted || op.LinkedOp != "op-exit-1" || op.ClosedGeneration != 2 {
		t.Fatalf("re-onboarding op = %+v, %v", op, err)
	}
}

// The same refusals as the first onboarding: a stack that exists stops it, nothing is written, the service stays exited.
func TestReonboardRefusesWhenTheStackExists(t *testing.T) {
	e := reonbService(t)
	e.cfn.(*fakes.CloudFormation).AddStack(StackName(onbService, onbStage), cfntypes.StackStatusUpdateComplete)
	writes := e.lambdaWrites()
	if _, err := Onboard(t.Context(), e.deps(), e.input("again")); !errors.Is(err, ErrStackExists) {
		t.Fatalf("err = %v, want ErrStackExists", err)
	}
	st, _ := e.store.GetStateRaw(t.Context(), onbPK)
	if !st.Exited || st.Generation != 1 || st.Availability != model.AvailabilityAvailable || e.lambdaWrites() != writes {
		t.Fatalf("state = %+v, lambda writes %d -> %d, want nothing changed", st, writes, e.lambdaWrites())
	}
}

// failOncePut makes the first baseline Put fail: the process dies after it reserved the service.
type failOncePut struct {
	baseline.Baseline
	failed bool
}

func (f *failOncePut) Put(ctx context.Context, service, stage string, gen int64, snap model.Snapshot) (baseline.Ref, error) {
	if !f.failed {
		f.failed = true
		return baseline.Ref{}, errors.New("cut here")
	}
	return f.Baseline.Put(ctx, service, stage, gen, snap)
}

// A cut in the middle of the re-onboarding leaves the service BUSY and exited; while the reservation lives another
// process is told it is busy, and once it is over the same command takes it again and finishes.
func TestReonboardCutInTheMiddleResumes(t *testing.T) {
	e := reonbService(t)
	deps := e.deps()
	deps.Baseline = &failOncePut{Baseline: e.bl}
	if _, err := Onboard(t.Context(), deps, e.input("dies")); err == nil {
		t.Fatal("the cut did not fail the onboarding")
	}
	st, _ := e.store.GetStateRaw(t.Context(), onbPK)
	if !st.Exited || st.Availability != model.AvailabilityBusy || st.Generation != 1 {
		t.Fatalf("state after the cut = %+v, want BUSY, exited, generation 1", st)
	}
	var busy *OnboardBusyError
	if _, err := Onboard(t.Context(), e.deps(), e.input("again")); !errors.As(err, &busy) {
		t.Fatalf("while the reservation lives: %v, want OnboardBusyError", err)
	}
	// Later: the reservation (5 minutes) is over.
	later, err := store.New(e.ddb, onbTable, store.WithClock(func() time.Time { return onbNow.Add(10 * time.Minute) }))
	if err != nil {
		t.Fatal(err)
	}
	d := e.deps()
	d.Store = later
	res, err := Onboard(t.Context(), d, e.input("again"))
	if err != nil || !res.Onboarded || res.Generation != 2 {
		t.Fatalf("second try: %+v, %v", res, err)
	}
	st, err = later.GetState(t.Context(), onbPK)
	if err != nil || st.Exited || st.Generation != 2 || st.Availability != model.AvailabilityAvailable {
		t.Fatalf("state = %+v, %v, want free at generation 2", st, err)
	}
}

// deploy: refused without --reonboard (before anything is written), accepted with it.
func TestDeployOfAnExitedService(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	st, _ := e.store.GetState(t.Context(), rPK)
	if _, err := e.store.Exit(t.Context(), store.ExitInput{State: st, OpID: "op-exit-1", Actor: "role:operator", StackID: "arn:stack/svc-dev/1"}); err != nil {
		t.Fatal(err)
	}
	h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a2"})
	before := e.mutations()

	rep, err := Deploy(t.Context(), e.deps(), e.input(h, "x1"))
	if !errors.Is(err, store.ErrServiceExited) || rep.ExitCode != ExitFailed {
		t.Fatalf("deploy: %v, %+v, want the exited refusal and exit 1", err, rep)
	}
	if e.mutations() != before {
		t.Fatal("a refused deploy changed AWS")
	}
	raw, _ := e.store.GetStateRaw(t.Context(), rPK)
	if !raw.Exited || raw.Generation != 1 {
		t.Fatalf("state = %+v, want untouched", raw)
	}

	in := e.input(h, "x2")
	in.Reonboard = true
	s, err := Run(t.Context(), e.deps(), in)
	if err != nil {
		t.Fatalf("deploy --reonboard: %v", err)
	}
	defer s.Finish(nil)
	if s.State.Exited || s.State.Generation != 2 || s.Disposition != DispositionProceed {
		t.Fatalf("session state = %+v, disposition %v, want a deploy on top of generation 2", s.State, s.Disposition)
	}
}

// resume refuses an exited service too.
func TestResumeOfAnExitedService(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	st, _ := e.store.GetState(t.Context(), rPK)
	if _, err := e.store.Exit(t.Context(), store.ExitInput{State: st, OpID: "op-exit-1", Actor: "role:operator", StackID: "arn:stack/svc-dev/1"}); err != nil {
		t.Fatal(err)
	}
	_, err := Resume(t.Context(), e.deps(), ResumeInput{Input: e.input("", "x1"), Repo: "o/r", GitHub: fakes.NewGitHub(), CheckoutSHA: rSHA})
	if !errors.Is(err, store.ErrServiceExited) {
		t.Fatalf("resume: %v, want the exited refusal", err)
	}
}
