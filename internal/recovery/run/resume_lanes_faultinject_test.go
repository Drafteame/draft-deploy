//go:build faultinject

package run

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	rcv "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Design 3.5 (cut point x function states) for resume and rollback. The executor of the base is serial, so the ledgers that a
// parallel deploy leaves are written here by a minimal parallel harness: the real steps of the real executor (x.step) are driven
// LANE BY LANE (one function at a time, each lane cut at its own point with a kill hook), which is the ledger the engine of the
// lanes allows: one open step per lane, several lanes open at once, the barrier B1 respected (no alias moves before every lane is
// BUILT). Then the real Resume / Rollback run against that ledger and the AWS fake.

// hookFn is a fault.Hook from a function.
type hookFn func(step string, p fault.Phase) error

func (f hookFn) Cut(step string, p fault.Phase) error { return f(step, p) }

// laneCut says where the process dies in the part of a lane it runs: n is the number of the engine step of the part (1 is the
// first), ph the point of that step. skip: nothing of the part runs; full: the part runs to its end.
type laneCut struct {
	n  int
	ph fault.Phase
}

var (
	skip = laneCut{n: 0}
	full = laneCut{n: -1}
)

func at(n int, ph fault.Phase) laneCut { return laneCut{n, ph} }

// lanesScenario: four functions, every one with a new version (a changes a field outside the version, b its configuration).
func lanesScenario(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	for _, k := range []string{"a", "b", "c", "d"} {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
	cfgA := baseConfig()
	cfgA["concurrency"] = set(5)
	cfgB := baseConfig()
	cfgB["memorySize"] = set(256)
	h := e.uploadPkg(i64(1),
		pkgFn{key: "a", code: "code-a2", config: cfgA},
		pkgFn{key: "b", code: "code-b2", config: cfgB},
		pkgFn{key: "c", code: "code-c2"},
		pkgFn{key: "d", code: "code-d2"},
	)
	return e, h
}

var laneKeys = []string{"a", "b", "c", "d"}

// laneParts splits the steps of a lane: the build (up to PREFLIGHT) and the rollout (UPDATE_ALIAS and what follows it).
func laneParts(x *executor, key string) (build, rollout []PlanStep) {
	var in []PlanStep
	for _, ps := range x.plan.Steps {
		if ps.Function == key {
			in = append(in, ps)
		}
	}
	for i, ps := range in {
		if ps.Kind == model.StepUpdateAlias {
			return in[:i], in[i:]
		}
	}
	return in, nil
}

// runPart runs fn (a part of one lane) and kills the process at c. It reports whether it was killed.
func runPart(t *testing.T, c laneCut, fn func() error) (died bool) {
	t.Helper()
	if c.n == 0 {
		return false
	}
	n := 0
	restore := faults.Install(hookFn(func(step string, p fault.Phase) error {
		if p == fault.BeforeIntent {
			n++
		}
		if c.n > 0 && n == c.n && p == c.ph {
			panic(cutPanic{step, string(p)})
		}
		return nil
	}))
	defer restore()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(cutPanic); !ok {
				panic(r)
			}
			died = true
		}
	}()
	if err := fn(); err != nil {
		t.Fatalf("lane part: %v", err)
	}
	return false
}

func (x *executor) runSteps(steps []PlanStep) func() error {
	return func() error {
		for _, ps := range steps {
			if err := x.step(ps); err != nil {
				return err
			}
		}
		return nil
	}
}

// validateLane is the VALIDATE_SERVICE of ONE function (the aggregate step of the plan runs them one after the other).
func (x *executor) validateLane(key string) func() error {
	return func() error {
		for _, kp := range x.validationSet() {
			if kp.key != key {
				continue
			}
			p, b := kp.p, x.baselines[kp.key]
			if v := x.versions[kp.key]; v != "" {
				p.Version = v
			}
			if err := x.kit.Alias.ValidateService(x.ctx, p, b); err != nil {
				return err
			}
		}
		return nil
	}
}

// cutPlan is a cut of the whole deploy: where each of the four lanes dies in its build, its rollout and its validation.
type cutPlan struct {
	name              string
	build, move, vald [4]laneCut
	minOpen           int // open steps the ledger must have (several lanes at once)
}

// forgeCut runs the lanes of the scenario cut as the plan says and returns the env with the process dead.
func forgeCut(t *testing.T, c cutPlan) (e *env, h, opID string, open int) {
	t.Helper()
	e, h = lanesScenario(t)
	s, err := Run(t.Context(), e.shaDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	x := newExecutor(s)
	if err := x.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	for i, k := range laneKeys {
		build, _ := laneParts(x, k)
		runPart(t, c.build[i], x.runSteps(build))
	}
	for i, k := range laneKeys {
		_, move := laneParts(x, k)
		runPart(t, c.move[i], x.runSteps(move))
	}
	for i, k := range laneKeys {
		runPart(t, c.vald[i], x.validateLane(k))
	}
	opID = s.r.opID
	for _, row := range e.steps(t, opID) {
		if row.Status == model.StepIntent || row.Status == model.StepUnknown {
			open++
		}
	}
	if open < c.minOpen {
		t.Fatalf("the forged ledger has %d open steps, want at least %d", open, c.minOpen)
	}
	e.die(s)
	return e, h, opID, open
}

func (e *env) lanesOutcome(t *testing.T, opID string) cutOutcome {
	t.Helper()
	snap, err := observe.Observe(t.Context(), e.lam, "live", e.targets())
	if err != nil {
		t.Fatal(err)
	}
	st := e.state(t)
	out := cutOutcome{Functions: map[string]fnOutcome{}, Baseline: map[string]fnOutcome{}, Generation: st.Generation, Status: e.op(t, opID).Status}
	for k, fs := range snap.Functions {
		out.Functions[k] = fnOf(fs)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatal(err)
	}
	for k, fs := range doc.Snapshot.Functions {
		out.Baseline[k] = fnOf(fs)
	}
	return out
}

// The table of design 3.5 as cut plans of four functions (A, B, C, D = a, b, c, d). The numbers are the rows of the table.
var cutPlans = []cutPlan{
	{name: "1 build: a code INTENT applied, b publish INTENT, c built, d not started",
		build: [4]laneCut{at(1, fault.AfterCall), at(3, fault.AfterIntent), full, skip}, minOpen: 2},
	{name: "1b build: every lane at a different step",
		build: [4]laneCut{at(2, fault.AfterIntent), at(4, fault.AfterIntent), at(1, fault.AfterIntent), at(3, fault.AfterIntent)}, minOpen: 4},
	{name: "2 B1 reached, nobody moved", build: [4]laneCut{full, full, full, full}},
	{name: "3 release: a, b INTENT move, c moved, d not",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(1, fault.AfterIntent), at(1, fault.AfterCall), full, skip}, minOpen: 2},
	{name: "3b release: a INTENT, b INTENT, c INTENT, d moved",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(1, fault.AfterCall), at(1, fault.AfterIntent), at(1, fault.BeforeConfirm), full}, minOpen: 3},
	{name: "4 hold: all moved, nothing open",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{full, full, full, full}},
	{name: "5 stage validation: a, b INTENT, c, d done",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(2, fault.AfterIntent), at(2, fault.AfterIntent), full, full}, minOpen: 2},
	{name: "6 between stages",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(2, fault.BeforeConfirm), full, at(3, fault.BeforeIntent), full}, minOpen: 1},
	{name: "7 100% moves: a INTENT, rest moved",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(3, fault.AfterCall), full, full, full}, minOpen: 1},
	{name: "9 service validation: a INTENT, c INTENT, b done, d not run",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{full, full, full, full},
		vald: [4]laneCut{at(1, fault.AfterIntent), full, at(1, fault.AfterCall), skip}, minOpen: 2},
	{name: "10 kill with N INTENT open (build)",
		build: [4]laneCut{at(2, fault.AfterIntent), at(2, fault.AfterCall), at(2, fault.AfterIntent), at(2, fault.AfterCall)}, minOpen: 4},
	{name: "10b kill with N INTENT open (rollout)",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{at(1, fault.AfterIntent), at(1, fault.AfterIntent), at(1, fault.AfterCall), at(1, fault.AfterCall)}, minOpen: 4},
	{name: "10c kill with N INTENT open (validation)",
		build: [4]laneCut{full, full, full, full}, move: [4]laneCut{full, full, full, full},
		vald: [4]laneCut{at(1, fault.AfterIntent), at(1, fault.AfterIntent), at(1, fault.AfterCall), at(1, fault.AfterIntent)}, minOpen: 4},
}

// resume of a ledger with several lanes open ends SUCCEEDED, with the AWS state, the generation and the baseline of the uncut
// deploy, and nothing pending.
func TestResumeOfSeveralLanesCutAtOnceEndsLikeAnUncutDeploy(t *testing.T) {
	ref, h := lanesScenario(t)
	_, res, err := executeSha(t, ref, ref.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("uncut deploy: %v", err)
	}
	want := ref.lanesOutcome(t, res.OpID)
	for _, c := range cutPlans {
		t.Run(c.name, func(t *testing.T) {
			e, h, opID, open := forgeCut(t, c)
			in, _ := e.resumeInput(t, h)
			rep, err := Resume(t.Context(), e.shaDeps(), in)
			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID {
				t.Fatalf("Resume (%d open): %v (%+v)", open, err, rep)
			}
			if got := e.lanesOutcome(t, opID); !reflect.DeepEqual(got, want) {
				t.Fatalf("after the cut and the resume\n got %+v\nwant %+v", got, want)
			}
			passed := map[string]bool{}
			for _, row := range e.steps(t, opID) {
				if row.Status == model.StepIntent || row.Status == model.StepUnknown {
					t.Fatalf("step %s (%s) is still %s", row.SK, row.Kind, row.Status)
				}
				if row.Kind == model.StepValidateService && row.Status == model.StepConfirmed && row.Result == `{"healthcheck":"passed"}` {
					passed[row.Function] = true
				}
			}
			if len(passed) != 4 {
				t.Fatalf("functions with a passed VALIDATE_SERVICE = %v", passed)
			}
			if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
				t.Fatalf("state = %+v", st)
			}
		})
	}
}

// rollback of the same ledgers ends ROLLED_BACK with every alias on its previous version and nothing pending.
func TestRollbackOfSeveralLanesCutAtOnceRestoresEveryAlias(t *testing.T) {
	for _, c := range cutPlans {
		t.Run(c.name, func(t *testing.T) {
			e, _, opID, _ := forgeCut(t, c)
			gh := fakes.NewGitHub()
			gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
			res, err := rcv.Rollback(t.Context(), rcv.RollbackDeps{
				Store: e.store, Baseline: e.bl, GitHub: gh, Clock: e.clk, Sleep: e.clk.Sleep,
				Clients: rcv.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
			}, rcv.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t), SkipHealthcheck: true})
			if err != nil || res.Status != model.OpRolledBack || res.OpID != opID {
				t.Fatalf("rollback: %v (%+v)", err, res)
			}
			for _, k := range laneKeys {
				if v := e.aliasVersion(t, k); v != "1" {
					t.Fatalf("after the rollback %s serves %q, want the previous version 1", k, v)
				}
			}
			for _, row := range e.steps(t, opID) {
				if row.Status == model.StepIntent || row.Status == model.StepUnknown {
					t.Fatalf("step %s (%s) is still %s", row.SK, row.Kind, row.Status)
				}
			}
			if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.Generation != 2 {
				t.Fatalf("STATE = %+v", st)
			}
		})
	}
}

var _ = fmt.Sprint
