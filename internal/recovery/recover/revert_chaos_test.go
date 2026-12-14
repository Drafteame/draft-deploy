package recover

// DEV-943, chaos of `revert`: the process is killed in the middle of the revert (the goroutine ends by
// runtime.Goexit, nothing after the cut runs, no block is written and the lease is left to expire) and the
// next process runs `revert` again. It must take the lease over, finish THE SAME operation, move no alias twice
// and close one new generation, whatever the cut was: right after the reservation, with an UPDATE_ALIAS left
// INTENT, with it applied but not closed, with some aliases moved, or with everything moved and the close
// still to write. Named TestChaos so CI runs them in the chaos job (and the unit job skips them).

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// threeFunctions is a service of a, b and c at generation 2 (version 2 is the broken release).
func threeFunctions(t *testing.T) *rbFx {
	t.Helper()
	f := newRBFx(t, "a", "b", "c")
	f.release(rvRelease{op: "op-B", sha: rvSHA1})
	return f
}

// cut is where the first process dies.
type rvCut struct {
	name string
	// deps changes the deps of the first process so that it dies at the cut.
	deps func(f *rbFx, d *RevertDeps)
	// moved is how many aliases are on version 1 when the process is dead.
	moved int
	// open is the status of the UPDATE_ALIAS the cut leaves unclosed ("" = none).
	open model.StepStatus
}

func rvCuts() []rvCut {
	kill := func(n int, after bool) func(*rbFx, *RevertDeps) {
		return func(f *rbFx, d *RevertDeps) { d.Clients.Lambda = &rvKillLambda{Lambda: f.lam, n: n, after: after} }
	}
	return []rvCut{
		{"after the reservation, before any step", func(f *rbFx, d *RevertDeps) {
			d.Clients.Reader = &rbHookLambda{Lambda: f.lam, before: func() { runtime.Goexit() }}
		}, 0, ""},
		{"after the INTENT of the first alias", kill(1, false), 0, model.StepIntent},
		{"after the first alias moved, its step not closed", kill(1, true), 1, model.StepIntent},
		{"after some aliases moved, before the next INTENT lands", kill(2, false), 1, model.StepIntent},
		{"after the last alias moved, its step not closed", kill(3, true), 3, model.StepIntent},
		{"after every alias moved, before the close", func(f *rbFx, d *RevertDeps) { d.Baseline = rvKillBaseline{f.bl} }, 3, ""},
	}
}

func TestChaosRevertCutAnywhereIsFinishedByTheNextProcess(t *testing.T) {
	for _, cut := range rvCuts() {
		t.Run(cut.name, func(t *testing.T) {
			f := threeFunctions(t)
			d := f.revertDeps()
			d.Clients.Invoker = f.lam
			cut.deps(f, &d)
			// One worker, so "the first call" and "the second call" mean the same function every time.
			in := f.revertIn(f.ownerRun(4900, "exec-1"))
			in.Concurrency = 1
			died, _, err := rvDie(t, d, in)
			if !died {
				t.Fatalf("the first process was not cut (err = %v)", err)
			}
			opID := f.state().ActiveOperationID
			if opID == "" || f.state().Availability != model.AvailabilityBusy {
				t.Fatalf("STATE = %+v, want BUSY with the revert open", f.state())
			}
			moved := 0
			for _, k := range []string{"a", "b", "c"} {
				if f.alias(k) == "1" {
					moved++
				}
			}
			if moved != cut.moved {
				t.Fatalf("%d aliases on version 1 after the cut, want %d", moved, cut.moved)
			}
			callsAtCut := f.lam.CallCount("UpdateAlias")

			// A process that comes too early finds the lease alive: busy, and it changes nothing.
			if _, err := f.revert(nil); !errors.Is(err, ErrRevertBusy) {
				t.Fatalf("a revert while the old process still holds the lease: %v, want ErrRevertBusy", err)
			}

			// The next process, from another run, once GitHub says the first one ended.
			second := f.nextTurn(4900, 4901)
			res, err := Revert(t.Context(), f.revertDeps(), f.revertIn(second))
			if err != nil {
				t.Fatalf("the second process: %v", err)
			}
			if res.OpID != opID || !res.Resumed {
				t.Fatalf("result = %+v, want the same operation %s, resumed", res, opID)
			}
			f.requireReverted(t, res, opID, 2, 1)
			for _, k := range []string{"a", "b", "c"} {
				if v := f.alias(k); v != "1" {
					t.Fatalf("alias of %s = %s, want 1", k, v)
				}
			}
			// Nothing moved twice: every alias was changed ONCE in Lambda over both processes
			// (the one that was already there is read, not moved again).
			if got, want := f.lam.CallCount("UpdateAlias")-callsAtCut, 3-cut.moved; got != want {
				t.Fatalf("the second process called UpdateAlias %d times, want %d: an alias was moved twice or one was skipped", got, want)
			}
			confirmed := 0
			for _, k := range []string{"a", "b", "c"} {
				n := countMoves(f.stepsOf(opID), rbName(k))
				if n != 1 {
					t.Fatalf("%s has %d CONFIRMED moves in the ledger, want exactly 1", rbName(k), n)
				}
				confirmed += n
			}
			if confirmed != 3 {
				t.Fatal("ledger")
			}
			// The ledger says who took it over, and no step is left open.
			var takeover bool
			for _, s := range f.stepsOf(opID) {
				if s.Kind == model.StepTakeover {
					takeover = true
				} else if !s.Status.IsClosed() {
					t.Fatalf("step %s is left %s", s.SK, s.Status)
				}
			}
			if !takeover {
				t.Fatal("no TAKEOVER step: the second process did not take the lease over")
			}
			if doc := f.currentBaseline(); doc.Generation != 3 || doc.Snapshot.Functions["c"].AliasRouting["1"] != 1 {
				t.Fatalf("baseline of generation 3 = %+v", doc.Snapshot.Functions["c"])
			}
		})
	}
}

func TestChaosRevertCutRunAgainWithAnotherTargetIsRefused(t *testing.T) {
	f := threeFunctions(t)
	f.release(rvRelease{op: "op-C", sha: rvSHA2}) // generation 3, so there are two targets to confuse
	d := f.revertDeps()
	d.Clients.Lambda = &rvKillLambda{Lambda: f.lam, n: 2, after: true}
	in := f.revertIn(f.ownerRun(4900, "exec-1"))
	in.Concurrency = 1
	in.ToGeneration = 1
	if died, _, err := rvDie(t, d, in); !died {
		t.Fatalf("not cut: %v", err)
	}
	opID := f.state().ActiveOperationID
	second := f.nextTurn(4900, 4901)
	calls := f.lam.CallCount("UpdateAlias")
	for name, mod := range map[string]func(*RevertInput){
		"another generation": func(in *RevertInput) { in.ToGeneration = 2 },
		"another commit":     func(in *RevertInput) { in.ToSHA = rvSHA1 },
		"another function":   func(in *RevertInput) { in.Function = "a" },
	} {
		in := f.revertIn(second)
		mod(&in)
		_, err := Revert(t.Context(), f.revertDeps(), in)
		if !errors.Is(err, ErrRevertInput) || !strings.Contains(err.Error(), "interrupted revert") || !strings.Contains(err.Error(), "generation 1") {
			t.Fatalf("%s: err = %v, want a refusal that names the target it would continue", name, err)
		}
	}
	if f.lam.CallCount("UpdateAlias") != calls {
		t.Fatal("a refused continuation moved an alias")
	}
	// The same target, spelled again, continues it.
	in2 := f.revertIn(second)
	in2.ToGeneration = 1
	res, err := Revert(t.Context(), f.revertDeps(), in2)
	if err != nil || res.OpID != opID {
		t.Fatalf("same target: res = %+v, err = %v", res, err)
	}
	f.requireReverted(t, res, opID, 3, 1)
}

// A version that is pruned between the cut and the second process: with no alias moved the operation ends
// FAILED (nothing changed, the service is free); with some moved it BLOCKS, because a person decides.
func TestChaosRevertCutThenVersionPrunedEndsFailedOrBlocks(t *testing.T) {
	prune := func(f *rbFx, key string) {
		if _, err := f.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(rbName(key)), Qualifier: aws.String("1")}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("nothing moved: FAILED, the service is free", func(t *testing.T) {
		f := threeFunctions(t)
		d := f.revertDeps()
		d.Clients.Reader = &rbHookLambda{Lambda: f.lam, before: runtime.Goexit}
		if died, _, err := rvDie(t, d, f.revertIn(f.ownerRun(4900, "exec-1"))); !died {
			t.Fatalf("not cut: %v", err)
		}
		opID := f.state().ActiveOperationID
		prune(f, "c")
		writes := f.lambdaWrites()
		res, err := Revert(t.Context(), f.revertDeps(), f.revertIn(f.nextTurn(4900, 4901)))
		if !errors.Is(err, ErrRevertRefused) || !strings.Contains(err.Error(), rbName("c")) || res.OpID != opID {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		if op := f.revertOp(opID); op.Status != model.OpFailed || op.FailReason != model.FailPreflightRefused {
			t.Fatalf("OP = %s/%s", op.Status, op.FailReason)
		}
		if st := f.state(); st.Availability != model.AvailabilityAvailable || st.Generation != 2 || f.lambdaWrites() != writes {
			t.Fatalf("STATE = %+v, lambda writes %d -> %d", st, writes, f.lambdaWrites())
		}
	})
	t.Run("some moved: BLOCKED, a person decides", func(t *testing.T) {
		f := threeFunctions(t)
		d := f.revertDeps()
		d.Clients.Lambda = &rvKillLambda{Lambda: f.lam, n: 2, after: false}
		in := f.revertIn(f.ownerRun(4900, "exec-1"))
		in.Concurrency = 1
		if died, _, err := rvDie(t, d, in); !died {
			t.Fatalf("not cut: %v", err)
		}
		opID := f.state().ActiveOperationID
		prune(f, "c")
		_, err := Revert(t.Context(), f.revertDeps(), f.revertIn(f.nextTurn(4900, 4901)))
		var be *RevertBlockedError
		if !errors.Is(err, ErrRevertBlocked) || !errors.As(err, &be) {
			t.Fatalf("err = %v, want ErrRevertBlocked", err)
		}
		if op := f.revertOp(opID); op.Status != model.OpBlocked || f.state().Availability != model.AvailabilityBlocked {
			t.Fatalf("OP = %s, STATE = %s, want BLOCKED", op.Status, f.state().Availability)
		}
		// The same revert, run again once the version is back, continues; here it is not, so it blocks again
		// instead of closing: `adopt` records whatever AWS has.
		if _, err := Revert(t.Context(), f.revertDeps(), f.revertIn(f.nextTurn(4901, 4902))); !errors.Is(err, ErrRevertBlocked) {
			t.Fatalf("second attempt: %v", err)
		}
	})
}

func TestChaosRevertWritesAreFencedByTheLease(t *testing.T) {
	f := threeFunctions(t)
	// Another process takes the turn right before the first move of this one: the next write is refused by
	// the fence and no alias is changed any more.
	rival := f.ownerRun(4999, "exec-rival")
	d := f.revertDeps()
	hooked := &rbHookLambda{Lambda: f.lam}
	hooked.before = func() {
		if f.state().LeaseOwner != f.ownerRun(4900, "exec-1").Name {
			return
		}
		f.clk.Advance(store.LeaseDuration + time.Second)
		if _, err := f.st.TakeOver(t.Context(), rbPK, rival); err != nil {
			t.Error(err)
		}
		hooked.before = nil
	}
	d.Clients.Lambda = hooked
	moves := f.lam.CallCount("UpdateAlias")
	in := f.revertIn(f.ownerRun(4900, "exec-1"))
	in.Concurrency = 1
	if _, err := Revert(t.Context(), d, in); err == nil {
		t.Fatal("the revert went on after another process took the turn")
	}
	if n := f.lam.CallCount("UpdateAlias") - moves; n != 0 {
		t.Fatalf("UpdateAlias called %d times after the lease was lost", n)
	}
	if s := f.state(); s.LeaseOwner != rival.Name {
		t.Fatalf("lease owner = %q, want the rival %q", s.LeaseOwner, rival.Name)
	}
}
