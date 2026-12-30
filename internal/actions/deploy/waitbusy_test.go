package deploy

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// ledgerSim is the part of the ledger the waiters race on: A holds the service, then closes; whoever deploys next takes it.
type ledgerSim struct {
	mu       sync.Mutex
	gen      int64
	busy     bool
	live     string
	deployed []string
	now      time.Time
}

func (l *ledgerSim) GetState(context.Context, string) (model.State, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := model.State{Generation: l.gen, Availability: model.AvailabilityAvailable}
	if l.busy {
		st.Availability, st.ActiveOperationID, st.LeaseOwner, st.LeaseRunID = model.AvailabilityBusy, "op-a", "100/1/e1", "100/1"
		st.LeaseExpiresAt = l.now.Add(time.Hour).UnixMilli()
	}
	return st, nil
}

func (l *ledgerSim) ListOpsClosedAt(_ context.Context, _ string, g int64) ([]model.Op, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if g == l.gen && l.live != "" {
		return []model.Op{{Kind: model.OpKindDeploy, Status: model.OpSucceeded, ReleaseSHA: l.live}}, nil
	}
	return nil, nil
}

// deploy is run.Deploy against the ledger: a package prepared against an older generation is stale, otherwise it closes.
func (l *ledgerSim) deploy(_ context.Context, in run.Input) (run.Report, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy {
		err := &run.BusyError{OpID: "op-a", RunID: "100/1"}
		return run.ReportOfError(err, nil, ""), err
	}
	if in.PreparedBase != nil && *in.PreparedBase != l.gen {
		err := &planner.StalePackageError{Base: *in.PreparedBase, Current: l.gen}
		return run.Report{Result: "FAILED", ExitCode: run.ExitFailed}, err
	}
	l.gen++
	l.live = in.ReleaseSHA
	l.deployed = append(l.deployed, in.ReleaseSHA)
	return run.Report{Result: "SUCCEEDED", ExitCode: run.ExitOK, ClosedGeneration: l.gen}, nil
}

type chain map[string]string // child -> parent

func (c chain) IsAncestor(_ context.Context, a, d string) (bool, error) {
	if _, ok := c[a]; !ok && !c.isParent(a) {
		return false, errors.New("shallow")
	}
	if _, ok := c[d]; !ok && !c.isParent(d) {
		return false, errors.New("shallow")
	}
	for x := d; x != ""; x = c[x] {
		if x == a {
			return true, nil
		}
	}
	return false, nil
}

func (c chain) isParent(x string) bool {
	for _, p := range c {
		if p == x {
			return true
		}
	}
	return false
}

func newWaiter(t *testing.T, g run.Git, out *bytes.Buffer, l *ledgerSim) *Recovery {
	t.Helper()
	return &Recovery{
		Getenv: func(string) string { return "" }, Git: g, Out: out,
		WaitNow: func() time.Time { return l.now },
		WaitSleep: func(_ context.Context, d time.Duration) error {
			l.mu.Lock()
			l.now = l.now.Add(d)
			l.busy = false // A closes while the waiters sleep
			l.gen++
			l.live = "A"
			l.mu.Unlock()
			return nil
		},
	}
}

// Three actors: A holds the service; B (an older commit) and C (a newer one) wait for it. Both read the same generation once A
// closes. Whichever takes the lease first, the newest commit ends live.
func TestWaitersEndWithTheNewestCommitLiveInBothOrders(t *testing.T) {
	history := chain{"C": "B", "B": "A", "A": ""}
	for _, tc := range []struct {
		name      string
		order     []string
		wantDeps  []string
		wantFirst string // report of the loser
	}{
		{"C wins the lease: B is superseded", []string{"C", "B"}, []string{"A", "C"}, "superseded"},
		{"B wins the lease: C deploys after it", []string{"B", "C"}, []string{"A", "B", "C"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &ledgerSim{gen: 7, busy: true, now: time.Unix(1_000_000, 0), live: "A"}
			var out bytes.Buffer
			r := newWaiter(t, history, &out, l)
			// Both waiters wait, then read the generation 8 that A closed into: that is the base of their packages.
			reps := map[string]run.Report{}
			errs := map[string]error{}
			var bases = map[string]int64{}
			for _, who := range []string{"B", "C"} {
				in := run.Input{Service: "svc", Stage: "dev", ReleaseSHA: who}
				if rep, early, _ := r.beforePackage(t.Context(), l, "pk", in, 15*time.Minute, false); early != nil {
					t.Fatalf("%s ended before the package: %+v", who, rep)
				}
				bases[who] = l.gen
			}
			l.deployed = nil
			l.live, l.gen = "A", 8
			l.deployed = append(l.deployed, "A")
			for _, who := range tc.order {
				base := bases[who]
				in := run.Input{Service: "svc", Stage: "dev", ReleaseSHA: who, PreparedBase: &base}
				rep, err := l.deploy(t.Context(), in)
				rep, _, err = r.orderedDeploy(t.Context(), l, "pk", in, 15*time.Minute, false, rep, err, l.deploy)
				reps[who], errs[who] = rep, err
			}
			if l.live != "C" {
				t.Fatalf("live = %s, want the newest commit C (deployed %v)", l.live, l.deployed)
			}
			if got := strings.Join(l.deployed, ","); got != strings.Join(tc.wantDeps, ",") {
				t.Fatalf("deployed %s, want %s", got, strings.Join(tc.wantDeps, ","))
			}
			for who, err := range errs {
				if err != nil || reps[who].ExitCode != run.ExitOK {
					t.Fatalf("%s: err %v report %+v: every waiter ends with exit 0", who, err, reps[who])
				}
			}
			if tc.wantFirst == "superseded" && reps["B"].SupersededBy != "C" {
				t.Fatalf("B = %+v, want superseded by C", reps["B"])
			}
		})
	}
}

// Before the lease: a waiter whose commit is already covered by a newer live one does not even prepare.
func TestWaiterWhoseCommitIsAlreadySupersededStopsBeforePreparing(t *testing.T) {
	l := &ledgerSim{gen: 9, live: "C", now: time.Unix(1_000_000, 0)}
	var out bytes.Buffer
	r := newWaiter(t, chain{"C": "B", "B": "A", "A": ""}, &out, l)
	rep, early, _ := r.beforePackage(t.Context(), l, "pk", run.Input{Service: "svc", Stage: "dev", ReleaseSHA: "B"}, 15*time.Minute, false)
	if early == nil || rep.SupersededBy != "C" || rep.ExitCode != run.ExitOK || !rep.NoChange {
		t.Fatalf("early = %v report = %+v, want superseded by C with exit 0", early, rep)
	}
}

// A shallow checkout cannot say which commit is newer: the deploy behaves as it does today (the stale error stands) and the report
// carries a warning that says why.
func TestShallowCheckoutKeepsTheStaleErrorAndWarns(t *testing.T) {
	l := &ledgerSim{gen: 9, live: "C", now: time.Unix(1_000_000, 0)}
	var out bytes.Buffer
	r := newWaiter(t, chain{"B": "A", "A": ""}, &out, l) // C is not in the clone
	base := int64(8)
	in := run.Input{Service: "svc", Stage: "dev", ReleaseSHA: "B", PreparedBase: &base}
	rep, err := l.deploy(t.Context(), in)
	rep, notes, err := r.orderedDeploy(t.Context(), l, "pk", in, 15*time.Minute, false, rep, err, l.deploy)
	if !errors.Is(err, planner.ErrStalePackage) || rep.ExitCode == run.ExitOK {
		t.Fatalf("err = %v report = %+v, want the stale error as today", err, rep)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "shallow") {
		t.Fatalf("notes = %v, want one warning that mentions the shallow checkout", notes)
	}
}

// While it waits the deploy prints a GitHub notice that names the operation, the run and the lease.
func TestWaitPrintsANoticeAnnotation(t *testing.T) {
	l := &ledgerSim{gen: 7, busy: true, now: time.Unix(1_000_000, 0), live: "A"}
	var out bytes.Buffer
	r := newWaiter(t, nil, &out, l)
	r.Getenv = func(k string) string {
		return map[string]string{"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "Drafteame/api"}[k]
	}
	if _, err := r.waitIdle(t.Context(), l, "pk", run.Input{Service: "svc", Stage: "dev"}, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"::notice title=", "Waiting for operation op-a in run https://github.com/Drafteame/api/actions/runs/100", "lease expires at"} {
		if !strings.Contains(got, want) {
			t.Fatalf("annotation %q lacks %q", got, want)
		}
	}
}

// The older commit B, with C live and no allow-older: superseded on every path that can reach a deploy (before the package,
// after a stale package, and after waiting out a BUSY lease in the retry loop); allow-older turns it off in all of them.
func TestOlderCommitIsSupersededOnEveryPath(t *testing.T) {
	history := chain{"C": "B", "B": "A", "A": ""}
	newL := func() *ledgerSim { return &ledgerSim{gen: 9, live: "C", now: time.Unix(1_000_000, 0)} }
	in := run.Input{Service: "svc", Stage: "dev", ReleaseSHA: "B"}
	for _, allowOlder := range []bool{false, true} {
		wantSuperseded := !allowOlder
		check := func(path string, rep run.Report, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if got := rep.SupersededBy == "C"; got != wantSuperseded {
				t.Fatalf("%s allowOlder=%v: report %+v, superseded = %v, want %v", path, allowOlder, rep, got, wantSuperseded)
			}
		}
		{ // before the package
			l := newL()
			rep, early, _ := newWaiter(t, history, &bytes.Buffer{}, l).beforePackage(t.Context(), l, "pk", in, 15*time.Minute, allowOlder)
			if (early != nil) != wantSuperseded {
				t.Fatalf("before the package allowOlder=%v: early = %v", allowOlder, early)
			}
			if early != nil {
				check("before the package", rep, nil)
			}
		}
		{ // after a stale package
			l := newL()
			base := int64(8)
			sin := in
			sin.PreparedBase = &base
			rep, err := l.deploy(t.Context(), sin)
			rep, _, err = newWaiter(t, history, &bytes.Buffer{}, l).orderedDeploy(t.Context(), l, "pk", sin, 15*time.Minute, allowOlder, rep, err, l.deploy)
			if wantSuperseded {
				check("after a stale package", rep, err)
			} else if rep.SupersededBy != "" {
				t.Fatalf("after a stale package: superseded although allowOlder")
			}
		}
		{ // after waiting out a BUSY lease: the holder put C live
			l := newL()
			l.busy = true
			r := newWaiter(t, history, &bytes.Buffer{}, l)
			r.WaitSleep = func(context.Context, time.Duration) error {
				l.mu.Lock()
				l.busy, l.gen, l.live = false, l.gen+1, "C"
				l.mu.Unlock()
				return nil
			}
			rep, err := l.deploy(t.Context(), in)
			rep, _, err = r.orderedDeploy(t.Context(), l, "pk", in, 15*time.Minute, allowOlder, rep, err, l.deploy)
			if wantSuperseded {
				check("after a busy wait", rep, err)
				if len(l.deployed) != 0 {
					t.Fatalf("after a busy wait: deployed %v, want nothing", l.deployed)
				}
			} else if l.live != "B" {
				t.Fatalf("after a busy wait with allowOlder: live = %s, want B deployed", l.live)
			}
		}
	}
}
