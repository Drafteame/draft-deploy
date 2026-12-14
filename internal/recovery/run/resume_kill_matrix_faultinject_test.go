//go:build faultinject

package run

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	rcv "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// The kill matrix: a service of four functions in mixed states (a: code change, b: code and configuration change, c: unchanged,
// d: new function) deployed in parallel (concurrency 4), the process killed at EVERY ledger step (whatever its kind) and at five
// points of it (before the INTENT, after it, after the AWS call, before the CONFIRM, right after the CONFIRM), for direct,
// a one-step gradual (dev) and the 5-stage progressive plan (prod defaults). A kill writes nothing more: the table refuses every write and the hook stops the steps that have not started. Then the
// operation is finished with `resume` (through the same split-alias check the command makes) or taken back with `rollback`.

const phaseAfterConfirm = "after_confirm"

var matrixPhases = []string{string(fault.BeforeIntent), string(fault.AfterIntent), string(fault.AfterCall), string(fault.BeforeConfirm), phaseAfterConfirm}

var matrixKeys = []string{"a", "b", "c", "d"}

type matrix struct {
	e     *env
	in    Input
	d     Deps
	hash  string
	cw    *cwTimed
	sleep func(context.Context, time.Duration) error
}

func matrixService(t *testing.T, strat string) *matrix {
	t.Helper()
	e := newEnv(t)
	for _, k := range []string{"a", "b", "c"} {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
	cfgB := baseConfig()
	cfgB["memorySize"] = set(256)
	h := e.uploadPkg(i64(1),
		pkgFn{key: "a", code: "code-a2"},
		pkgFn{key: "b", code: "code-b2", config: cfgB},
		pkgFn{key: "c", code: "code-c"},
		pkgFn{key: "d", code: "code-d"},
	)
	cw := &cwTimed{clk: e.clk}
	cw.traffic = func(string) bool { return true }
	cw.green = func(string) float64 { return 0 }
	cw.series = func(string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000} }
	d := e.cbvDeps(cw)
	pl := &pLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	sleep := d.Sleep
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		cw.sleeping(dur)
		return sleep(ctx, dur)
	}
	pl.hook = func(m, _ string) error {
		if m == "UpdateAlias" {
			cw.moved()
		}
		return nil
	}
	// "progressive" is the prod plan: gradual with the stage defaults of a strict stage (5, 20, 50, 75, 100 and a 45 s hold per
	// stage); its blue traffic is above the threshold of the classification so every function enters the plan.
	// "one-step" is a gradual with a single stage (10 percent) on dev.
	stage, name, flags := "dev", strat, strategy.Flags{}
	switch strat {
	case "progressive":
		stage, name = "prod", "gradual"
		cw.baseline = 6000
	case "one-step":
		name, flags.Steps = "gradual", []int{10}
	}
	flags.Strategy = name
	r, err := strategy.Resolve(stage, nil, flags)
	if err != nil {
		t.Fatal(err)
	}
	if strat == "progressive" && (len(r.Steps) != 4 || r.Step != 45*time.Second) {
		t.Fatalf("the progressive plan is %v with %s holds", r.Steps, r.Step)
	}
	in := e.execInput(h, "x1")
	in.Resolved, in.Strategy, in.Rollout, in.Concurrency = &r, deployer.RolloutStrategy(name), r.Policy(), 4
	return &matrix{e: e, in: in, d: d, hash: h, cw: cw, sleep: d.Sleep}
}

func (m *matrix) names() map[string]string {
	n := map[string]string{"d": rService + "-" + rStage + "-d"}
	for k, v := range m.e.names {
		n[k] = v
	}
	return n
}

func (m *matrix) outcome(t *testing.T, opID string) cutOutcome {
	t.Helper()
	var targets []observe.Target
	for k, n := range m.names() {
		targets = append(targets, observe.Target{Key: k, Name: n})
	}
	snap, err := observe.Observe(t.Context(), m.e.lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	st := m.e.state(t)
	out := cutOutcome{Functions: map[string]fnOutcome{}, Baseline: map[string]fnOutcome{}, Generation: st.Generation, Status: m.e.op(t, opID).Status}
	for k, fs := range snap.Functions {
		out.Functions[k] = fnOf(fs)
	}
	doc, err := m.e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatal(err)
	}
	for k, fs := range doc.Snapshot.Functions {
		out.Baseline[k] = fnOf(fs)
	}
	return out
}

// confirms says whether the transaction closes step n as CONFIRMED.
func confirms(in *dynamodb.TransactWriteItemsInput, n int) bool {
	sk := fmt.Sprintf("#STEP#%012d", n)
	for _, it := range in.TransactItems {
		if it.Update == nil {
			continue
		}
		if k, ok := it.Update.Key["SK"].(*ddbtypes.AttributeValueMemberS); !ok || !strings.HasSuffix(k.Value, sk) {
			continue
		}
		for _, v := range it.Update.ExpressionAttributeValues {
			if s, ok := v.(*ddbtypes.AttributeValueMemberS); ok && s.Value == string(model.StepConfirmed) {
				return true
			}
		}
	}
	return false
}

// kill runs the deploy and kills the process at step n, point ph. It reports the operation, and false if the run has no such point.
func (m *matrix) kill(t *testing.T, n int, ph string) (opID string, fired bool) {
	t.Helper()
	var hit atomic.Bool
	dead := &m.e.flaky.dead
	if ph == phaseAfterConfirm {
		m.e.flaky.afterWrite = func(in *dynamodb.TransactWriteItemsInput) {
			if !dead.Load() && confirms(in, n) {
				hit.Store(true)
				dead.Store(true)
			}
		}
	}
	restore := faults.Install(hookFn(func(step string, p fault.Phase) error {
		if dead.Load() {
			return errKilled
		}
		if step == strconv.Itoa(n) && string(p) == ph {
			hit.Store(true)
			dead.Store(true)
			return errKilled
		}
		return nil
	}))
	defer restore()
	rep, _ := Deploy(t.Context(), m.d, m.in)
	restore()
	m.e.flaky.afterWrite = nil
	dead.Store(false)
	m.e.clk.Advance(store.LeaseDuration + time.Minute) // the reservation of the dead process expires
	return rep.OperationID, hit.Load()
}

// splitErrs are the split-alias refusals the preflight of `resume` would defer: one per function whose alias splits traffic now.
func (m *matrix) splitErrs(t *testing.T) []deployer.RoleCompatibilityError {
	var out []deployer.RoleCompatibilityError
	for _, name := range m.names() {
		a, err := m.e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String("live")})
		if err != nil {
			continue
		}
		if a.RoutingConfig != nil && len(a.RoutingConfig.AdditionalVersionWeights) > 0 {
			out = append(out, deployer.RoleCompatibilityError{FunctionName: name, Alias: "live", SplitAlias: true})
		}
	}
	return out
}

func (m *matrix) requireQuietLedger(t *testing.T, opID string) {
	t.Helper()
	requireQuiet(t, m.e.steps(t, opID))
}

// Resume after a kill at every step: SUCCEEDED, with the AWS state, generation and baseline of the uncut deploy.
func TestKillMatrixResume(t *testing.T) {
	for _, strat := range []string{"direct", "one-step", "progressive"} {
		t.Run(strat, func(t *testing.T) {
			ref := matrixService(t, strat)
			rep, err := Deploy(t.Context(), ref.d, ref.in)
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("uncut deploy: %v %+v", err, rep)
			}
			want := ref.outcome(t, rep.OperationID)
			total := len(ref.e.steps(t, rep.OperationID))
			if strat == "progressive" {
				// The plan really has 5 stages: a and b (c is unchanged) move at 5, 20, 50, 75 and 100 percent, the new d once.
				// Every move is validated: the strict default bake (120 s, DEV-1019) adds the validation after the 100%, for a, b and d.
				moves, stages := 0, 0
				for _, r := range ref.e.steps(t, rep.OperationID) {
					switch r.Kind {
					case model.StepUpdateAlias:
						moves++
					case model.StepValidateStage:
						stages++
					}
				}
				if moves != 2*5+1 || stages != 2*5+1 {
					t.Fatalf("the progressive plan made %d alias moves and %d stage validations, want 11 and 11", moves, stages)
				}
			}
			covered := map[string]bool{}
			runCase := func(t *testing.T, n int, ph string) {
				m := matrixService(t, strat)
				opID, fired := m.kill(t, n, ph)
				if !fired {
					t.Skipf("the run has no step %d", n)
				}
				kind := model.StepKind("(none)")
				for _, r := range m.e.steps(t, opID) {
					if strings.HasSuffix(r.SK, fmt.Sprintf("#STEP#%012d", n)) {
						kind = r.Kind
					}
				}
				covered[string(kind)+"/"+ph] = true
				// The command path: the preflight defers the splits, the ledger decides they are its own.
				if err := CheckSplitAliases(t.Context(), m.d, m.in, m.splitErrs(t)); err != nil {
					t.Fatalf("a split of the operation was refused after a kill at %s of %s: %v", ph, kind, err)
				}
				rin, _ := m.e.resumeInput(t, m.hash)
				rin.Input.Strategy, rin.Input.Rollout, rin.Input.Resolved, rin.Input.Concurrency = m.in.Strategy, m.in.Rollout, m.in.Resolved, m.in.Concurrency
				m.cw.moved()
				rep, err := Resume(t.Context(), m.d, rin)
				if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.OperationID != opID {
					t.Fatalf("Resume after a kill at %s of %s: %v (%+v)", ph, kind, err, rep)
				}
				if got := m.outcome(t, opID); !reflect.DeepEqual(got, want) {
					t.Fatalf("after the kill and the resume\n got %+v\nwant %+v", got, want)
				}
				m.requireQuietLedger(t, opID)
				if st := m.e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
					t.Fatalf("state = %+v", st)
				}
			}
			for n := 1; n <= total; n++ {
				for _, ph := range matrixPhases {
					t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) { runCase(t, n, ph) })
				}
			}
			// The parallel lanes interleave differently in each run, so which kind sits at a sequence number varies: the kinds that
			// only one lane has are looked for until every (kind, point) was killed.
			kinds := map[string]bool{}
			for _, r := range ref.e.steps(t, rep.OperationID) {
				kinds[string(r.Kind)] = true
			}
			for k := range kinds {
				for _, ph := range matrixPhases[1:] {
					for try := 0; try < 40 && !covered[k+"/"+ph]; try++ {
						for n := 1; n <= total && !covered[k+"/"+ph]; n++ {
							t.Run(fmt.Sprintf("seek_%s_%s_%d_%d", k, ph, try, n), func(t *testing.T) { runCase(t, n, ph) })
						}
					}
				}
			}
			// Every kind of step of the deploy was killed at every point that has a row.
			for k := range kinds {
				for _, ph := range matrixPhases[1:] {
					if !covered[k+"/"+ph] {
						t.Errorf("no kill at %s of a %s step", ph, k)
					}
				}
			}
		})
	}
}

// Rollback after the same kills: ROLLED_BACK, every function that existed back on its previous version, nothing pending.
func TestKillMatrixRollback(t *testing.T) {
	for _, strat := range []string{"direct", "one-step", "progressive"} {
		t.Run(strat, func(t *testing.T) {
			ref := matrixService(t, strat)
			rep, err := Deploy(t.Context(), ref.d, ref.in)
			if err != nil {
				t.Fatalf("uncut deploy: %v", err)
			}
			total := len(ref.e.steps(t, rep.OperationID))
			for n := 1; n <= total; n++ {
				for _, ph := range matrixPhases {
					t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) {
						m := matrixService(t, strat)
						opID, fired := m.kill(t, n, ph)
						if !fired {
							t.Skipf("the run has no step %d", n)
						}
						gh := fakes.NewGitHub()
						gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
						res, err := rcv.Rollback(t.Context(), rcv.RollbackDeps{
							Store: m.e.store, Baseline: m.e.bl, GitHub: gh, Clock: m.e.clk, Sleep: m.e.clk.Sleep,
							Clients: rcv.RollbackClients{Lambda: m.d.Clients.Lambda, Reader: m.d.Clients.Lambda, Invoker: m.e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
						}, rcv.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t), SkipHealthcheck: true})
						if err != nil || res.Status != model.OpRolledBack || res.OpID != opID {
							t.Fatalf("rollback after a kill at %s of step %d: %v (%+v)", ph, n, err, res)
						}
						for _, k := range []string{"a", "b", "c"} {
							v, w := m.e.aliasShape(t, k)
							if v != "1" || len(w) != 0 {
								t.Fatalf("after the rollback %s serves %s %v, want 1", k, v, w)
							}
						}
						m.requireQuietLedger(t, opID)
						if st := m.e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" {
							t.Fatalf("STATE = %+v", st)
						}
					})
				}
			}
		})
	}
}

var _ = errors.New
