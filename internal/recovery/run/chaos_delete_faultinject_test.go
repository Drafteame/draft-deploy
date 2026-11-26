//go:build faultinject

package run

// T1j (DEV-858), CH-10.1 across the whole plan: a deploy that deletes two functions is cut at
// every step and at each of the four points of a step (the faultinject hook kills the process),
// resumed from another process, and every service that ends BLOCKED is taken out of it by the two
// exits a person has, `rollback` and `adopt`, on a fresh copy of the same cut. The oracle is AWS
// (the fake Lambda), not the ledger: the set of functions that are gone is what `rollback` has
// to name as irreversible.

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	rcv "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// cdlCutPanic is the death of the process at a cut point of the hook.
type cdlCutPanic struct{ step, phase string }

// cdlCutAndResume runs the two-deletes scenario until the hook kills it at n:ph, expires the
// reservation and resumes from another process. It returns the environment, the operation, the
// functions AWS had already lost when the process died (before the resume ran) and the answer of
// the resume.
func cdlCutAndResume(t *testing.T, n int, ph fault.Phase) (*env, string, []string, Report, error) {
	t.Helper()
	e, h := cdlScenario(t, "old1", "old2")
	hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error { panic(cdlCutPanic{step, string(p)}) })
	if err != nil {
		t.Fatal(err)
	}
	restore := faults.Install(hook)
	t.Cleanup(restore)
	s, err := Run(t.Context(), e.cdlDeps(nil), e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	died := func() (died bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(cdlCutPanic); !ok {
					panic(r)
				}
				died = true
			}
		}()
		_, _ = s.Execute()
		return false
	}()
	restore()
	if !died {
		t.Fatalf("the cut at %d:%s never happened", n, ph)
	}
	opID := s.r.opID
	e.die(s)
	goneBeforeResume := e.cdlGone(t)
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.cdlDeps(nil), in)
	return e, opID, goneBeforeResume, rep, err
}

// cdlSplits reports whether the live alias of a function splits traffic between two versions.
func (e *env) cdlSplits(t *testing.T, key string) bool {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live")})
	if err != nil {
		t.Fatal(err)
	}
	return out.RoutingConfig != nil && len(out.RoutingConfig.AdditionalVersionWeights) > 0
}

// cdlGone lists the functions of the scenario that AWS no longer has.
func (e *env) cdlGone(t *testing.T) []string {
	t.Helper()
	var gone []string
	for _, k := range []string{"old1", "old2"} {
		if !e.cdlExists(t, k) {
			gone = append(gone, e.names[k])
		}
	}
	return gone
}

// DIVERGES from Annex A CH-10.1: the Annex expects the block only "near the delete". The accepted H3
// behavior is wider: ANY cut at a re-executable step before the validation, in a plan that deletes,
// leaves a FAILED step behind the ledger when the close is FAILED, X5 refuses the delete behind it
// and the service stays BLOCKED. The exit is `rollback --accept-irreversible` (when a function was
// already deleted) or `adopt`. That is why this matrix expects SUCCEEDED or BLOCKED for every cut.
//
// Cut a plan that deletes two functions at every step: resume either finishes it as the uncut deploy or
// blocks it (the accepted H3 decision). A function is never deleted by a resume that blocks, and every
// blocked service can leave by rollback (irreversible only for functions AWS really lost, and only
// with the flag) or by adopt (what AWS holds is the baseline).
func TestChaos_CH10_1_EveryCutOfADeletePlanEndsOrExitsByRollbackAndAdopt(t *testing.T) {
	ref, h := cdlScenario(t, "old1", "old2")
	s, err := Run(t.Context(), ref.cdlDeps(nil), ref.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("uncut deploy: %v (%+v)", err, res)
	}
	want := ref.cdlOutcome(t, res.OpID, "a", "old1", "old2")
	total := len(ref.steps(t, res.OpID))
	succeeded, blocked, irreversible, adopted, adoptRefused := 0, 0, 0, 0, 0

	for n := 1; n <= total; n++ {
		for _, ph := range fault.Phases {
			t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) {
				e, opID, goneBeforeResume, rep, err := cdlCutAndResume(t, n, ph)
				switch rep.Result {
				case "SUCCEEDED":
					succeeded++
					if err != nil {
						t.Fatalf("Resume: %v", err)
					}
					if got := e.cdlOutcome(t, opID, "a", "old1", "old2"); !reflect.DeepEqual(got, want) {
						t.Fatalf("after the cut and the resume\n got %+v\nwant %+v", got, want)
					}
					return
				case "BLOCKED":
					blocked++
				default:
					t.Fatalf("Resume: %v (%+v), want SUCCEEDED or BLOCKED", err, rep)
				}
				var nc *LedgerNotCleanError
				if !errors.As(err, &nc) {
					t.Fatalf("Resume blocked with %v, want the ledger that is not clean", err)
				}

				// Resume that blocks sends nothing: whatever is gone was deleted by the process that died.
				// The set of deleted functions is compared before and after the resume, so the irreversible
				// branch below cannot be reached by a resume that deleted something itself.
				goneAfterResume := e.cdlGone(t)
				if !slices.Equal(goneBeforeResume, goneAfterResume) {
					t.Fatalf("the resume that blocked changed which functions exist: gone %v before it, %v after", goneBeforeResume, goneAfterResume)
				}
				if len(goneAfterResume) == 2 {
					t.Fatal("both functions are gone yet the resume blocked")
				}

				// Exit 1: rollback.
				wantIrreversible := len(goneAfterResume) > 0
				if wantIrreversible {
					irreversible++
					before, mut := e.state(t), e.mutations()
					_, err := rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false))
					var ie *rcv.IrreversibleError
					if !errors.As(err, &ie) || !slices.Equal(ie.Functions, goneAfterResume) {
						t.Fatalf("rollback without the flag: %v, want the irreversible refusal naming exactly %v", err, goneAfterResume)
					}
					e.requireNoWrite(t, mut, "a refused rollback")
					if after := e.state(t); after != before {
						t.Fatalf("a refused rollback changed STATE: %+v -> %+v", before, after)
					}
				}
				rb, err := rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(wantIrreversible))
				if err != nil || rb.Status != model.OpRolledBack {
					t.Fatalf("rollback: %v (%+v)", err, rb)
				}
				got := e.cdlOutcome(t, opID, "a", "old1", "old2")
				if got.AliasVersion != "1" || got.Status != model.OpRolledBack || got.Generation != 2 ||
					got.Availability != model.AvailabilityAvailable || got.ActiveOp != "" {
					t.Fatalf("after the rollback: %+v", got)
				}
				if e.cdlSplits(t, "a") {
					t.Fatal("the rolled back alias still splits traffic")
				}
				if !slices.Equal(e.cdlGone(t), goneAfterResume) {
					t.Fatalf("rollback changed which functions exist: gone %v, was %v", e.cdlGone(t), goneAfterResume)
				}
				if e.lam.CallCount("DeleteFunction") > 2 || e.lam.CallCount("CreateFunction") != 3 {
					t.Fatalf("rollback deleted or recreated a function (DeleteFunction %d, CreateFunction %d)", e.lam.CallCount("DeleteFunction"), e.lam.CallCount("CreateFunction"))
				}
				for k, v := range got.Baseline {
					if k != "a" && !got.Exists[k] {
						t.Fatalf("the new baseline lists %s (version %s), which AWS no longer has", k, v)
					}
				}
				if got.Baseline["a"] != "1" || len(got.Baseline) != 3-len(goneAfterResume) {
					t.Fatalf("baseline after the rollback = %v", got.Baseline)
				}

				// Exit 2: adopt, on an identical copy of the same cut.
				e2, opID2, _, rep2, _ := cdlCutAndResume(t, n, ph)
				if rep2.Result != "BLOCKED" || opID2 == "" {
					t.Fatalf("the second copy of the cut ended %+v", rep2)
				}
				mut2, before2 := e2.mutations(), e2.state(t)
				split := e2.cdlSplits(t, "a")
				served := e2.aliasVersion(t, "a")
				ad, err := e2.cdlAdopt(t)
				e2.requireNoWrite(t, mut2, "adopt")
				if split {
					// DIVERGES from Annex A CH-10.1: the Annex lets a person adopt what AWS holds after a cut.
					// Here adopt refuses with ErrAdoptIncomplete when the cut left a split alias (a rollback
					// would restore the split), so the ONLY exit of that service is `rollback`, which the first
					// half of this test proved. Nothing changes.
					adoptRefused++
					if !errors.Is(err, rcv.ErrAdoptIncomplete) {
						t.Fatalf("adopt over a split alias: %v, want ErrAdoptIncomplete", err)
					}
					if after := e2.state(t); after != before2 || e2.op(t, opID2).Status != model.OpBlocked {
						t.Fatalf("a refused adopt changed the service: %+v -> %+v", before2, after)
					}
					return
				}
				adopted++
				if err != nil || ad.Free || ad.Generation != 2 {
					t.Fatalf("adopt: %v (%+v)", err, ad)
				}
				got2 := e2.cdlOutcome(t, opID2, "a", "old1", "old2")
				if got2.AliasVersion != served || got2.Status != model.OpAdopted || got2.Generation != 2 ||
					got2.Availability != model.AvailabilityAvailable || got2.ActiveOp != "" || got2.Baseline["a"] != served {
					t.Fatalf("after adopt: %+v (the survivor served %s)", got2, served)
				}
				for k := range got2.Baseline {
					if k != "a" && !got2.Exists[k] {
						t.Fatalf("the adopted baseline lists %s, which AWS does not have", k)
					}
				}
				if len(got2.Baseline) != 3-len(e2.cdlGone(t)) {
					t.Fatalf("the adopted baseline = %v, want exactly what AWS holds", got2.Baseline)
				}
			})
		}
	}
	t.Logf("%d cuts: %d finished, %d blocked (%d with a function already gone), adopt %d adopted / %d refused (split alias)", total*len(fault.Phases), succeeded, blocked, irreversible, adopted, adoptRefused)
	if succeeded == 0 || blocked == 0 || irreversible == 0 || adopted == 0 || adoptRefused == 0 {
		t.Fatalf("the scenario must cover every outcome: %d succeeded, %d blocked, %d irreversible, %d adopted, %d adopt refused", succeeded, blocked, irreversible, adopted, adoptRefused)
	}
}
