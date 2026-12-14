package run

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// onboardingDiedAfter leaves the service as an onboarding that died leaves it: STATE reserved (BUSY, op-0,
// generation 0, epoch 1) by the process 4821/1 and NO OP#op-0. How far it got is the argument: 0 = just reserved,
// 1 = the live alias exists, 2 = baseline 1 was also stored. The reservation is expired when it returns.
func (e *env) onboardingDiedAfter(t *testing.T, progress int) {
	t.Helper()
	dead := e.owner("dead")
	if _, _, err := e.store.ReserveOnboard(t.Context(), rPK, dead.Name, dead.RunID); err != nil {
		t.Fatal(err)
	}
	if progress >= 1 {
		for _, name := range e.names {
			if err := ensureLive(t.Context(), e.lam, name, "live", func() error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	if progress >= 2 {
		snap, err := observe.Observe(t.Context(), e.lam, "live", e.targets())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.bl.Put(t.Context(), rService, rStage, model.OnboardGeneration, snap); err != nil {
			t.Fatal(err)
		}
	}
	e.clk.Advance(store.LeaseDuration + time.Minute)
}

func (e *env) baselineWrites(key string) int { return len(e.s3.Versions(rBucket, key)) }

// TestResumeInterruptedOnboarding is row CH-04.10 of the plan: STATE BUSY with activeOperationId=op-0, generation=0
// and no OP#op-0 (the first deploy died after reserving). Nobody else enters; status says the onboarding was interrupted;
// resume takes the turn (the lease expired and GitHub says the run ended), re-runs what the onboarding re-runs
// idempotently, Puts the baseline 1 again (same content, same key: idempotent) and closes with the
// new fence: OP#op-0 ONBOARD/ADOPTED and STATE released at generation 1.
func TestResumeInterruptedOnboarding(t *testing.T) {
	for name, progress := range map[string]int{"died after reserving": 0, "died after the alias": 1, "died after the baseline": 2} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.serverlessFn("b", "code-b")
			h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
			e.onboardingDiedAfter(t, progress)

			// Nobody else can start: the service reads as busy, not as an integrity error.
			if _, err := Run(t.Context(), e.execDeps(), e.input(h, "other")); !errors.Is(err, ErrBusy) {
				t.Fatalf("a deploy over an interrupted onboarding: %v", err)
			}
			// status shows it as an interrupted onboarding, not as a generic BUSY.
			status := func() string {
				st, err := recover.NewStatusReader(e.store, nil, rTable, e.clk.Now).Service(t.Context(), recover.StatusRequest{Account: rAccount, Region: rRegion, Service: rService, Stage: rStage})
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := st.WriteText(&out, e.clk.Now()); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			if got := status(); !strings.Contains(got, "Onboarding:   interrupted") || !strings.Contains(got, "draft-deploy resume") {
				t.Fatalf("status before resume:\n%s", got)
			}
			versionsBefore := map[string]int{}
			for k, n := range e.names {
				out, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: ptr(n)})
				if err != nil {
					t.Fatal(err)
				}
				versionsBefore[k] = len(out.Versions)
			}

			in, _ := e.resumeInput(t, h)
			rep, err := Resume(t.Context(), e.execDeps(), in)
			if err != nil {
				t.Fatalf("Resume: %v (%+v)", err, rep)
			}
			if rep.Result != "ADOPTED" || rep.OperationID != store.OnboardOpID || rep.ClosedGeneration != 1 || rep.ExitCode != ExitNotDeployed {
				t.Fatalf("report = %+v", rep)
			}
			st := e.state(t)
			if st.Availability != model.AvailabilityAvailable || st.Generation != 1 || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.LeaseRunID != "" ||
				st.BaselineRef == "" || st.BaselineSHA256 == "" {
				t.Fatalf("state = %+v", st)
			}
			if st.LeaseEpoch != 2 { // the reservation was epoch 1: the takeover is epoch 2, the fence of the closing write
				t.Fatalf("leaseEpoch = %d, want 2", st.LeaseEpoch)
			}
			op := e.op(t, store.OnboardOpID)
			if op.Kind != model.OpKindOnboard || op.Status != model.OpAdopted || op.ClosedGeneration != 1 || op.BaseGeneration != 1 || op.ObservedRef != st.BaselineRef {
				t.Fatalf("OP#op-0 = %+v", op)
			}
			doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
			if err != nil {
				t.Fatalf("the baseline STATE points at: %v", err)
			}
			for _, k := range []string{"a", "b"} {
				fs := doc.Snapshot.Functions[k]
				if !fs.Exists || fs.AliasName != "live" || len(fs.AliasRouting) != 1 {
					t.Fatalf("baseline 1 of %s = %+v", k, fs)
				}
			}
			// The key is content-addressed: a baseline 1 that was already stored has the same content, so the Put of
			// the resume is the same key and the object exists exactly once, however far the dead process got.
			baselineKey := baseline.Key(rService, rStage, model.OnboardGeneration, st.BaselineSHA256)
			if got := e.baselineWrites(baselineKey); got != 1 {
				t.Fatalf("baseline 1 was written %d time(s), want 1", got)
			}
			// Version and alias are made where they are missing and never twice.
			for k, n := range e.names {
				out, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: ptr(n)})
				if err != nil {
					t.Fatal(err)
				}
				want := versionsBefore[k]
				if progress == 0 {
					want = 2 // $LATEST and the one version it publishes
				}
				if len(out.Versions) != want {
					t.Fatalf("%s has %d versions, want %d", k, len(out.Versions), want)
				}
			}
			if got := status(); strings.Contains(got, "interrupted") {
				t.Fatalf("status after resume still says interrupted:\n%s", got)
			}
			// The service is free again: a deploy is no longer told it is busy.
			next, err := Run(t.Context(), e.execDeps(), e.input(h, "next"))
			if next != nil {
				next.Finish(nil)
			}
			if errors.Is(err, ErrBusy) {
				t.Fatalf("the service is still busy after the resume: %v", err)
			}
		})
	}
}

// Finishing an interrupted onboarding ALWAYS needs the package hash: STATE has no baselineRef at generation 0, so the functions to
// register come from the package, never from a baseline. Without it the resume asks for it (the message names the flag) instead of guessing,
// and writes nothing, even when a baseline 1 was already stored by the dead process.
func TestResumeInterruptedOnboardingWithoutPackageHashWritesNothing(t *testing.T) {
	for progress, name := range []string{"died after reserving", "died after the alias", "died after the baseline"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.onboardingDiedAfter(t, progress)
			before := e.state(t)
			e.markObjects()
			in, _ := e.resumeInput(t, "")
			in.PackageHash = ""
			_, err := Resume(t.Context(), e.execDeps(), in)
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "--package-hash") {
				t.Fatalf("err = %v", err)
			}
			if after := e.state(t); after != before {
				t.Fatalf("STATE changed: %+v -> %+v", before, after)
			}
			e.requireNoNewObjects(t, "a refused onboarding resume")
		})
	}
}

// The takeover of an onboarding has the same proof as any other: the lease expired and GitHub says the run ended.
func TestResumeInterruptedOnboardingNeedsTheProofOfTheTakeover(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"})
	e.onboardingDiedAfter(t, 0)
	e.clk.Advance(-store.LeaseDuration) // the reservation has not expired
	before := e.state(t)
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if !errors.Is(err, recover.ErrLeaseNotExpired) || rep.ExitCode != ExitBusy {
		t.Fatalf("err = %v, report = %+v", err, rep)
	}
	if after := e.state(t); after != before {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
}
